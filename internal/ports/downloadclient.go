package ports

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrAdmissionRejected marks an explicit client response that confirms a
// download request was refused. Transport errors and ambiguous acknowledgments
// must not use this sentinel because callers may need to reconcile/retry them.
var ErrAdmissionRejected = errors.New("download client rejected admission")

// RetryDeadline exposes a provider-requested retry boundary without coupling
// orchestration code to an adapter's concrete error type.
type RetryDeadline interface{ RetryDeadline() time.Time }

// PathMapping rewrites a completed-download path prefix the client reports
// into the path Monarr sees the same files at (client on another host or
// container). Sonarr calls this a "remote path mapping".
type PathMapping struct {
	Remote string `json:"remote"`
	Local  string `json:"local"`
}

// MapRemotePath applies the first matching mapping (whole path components
// only — "/data" must not match "/database"). No match returns p unchanged.
func MapRemotePath(maps []PathMapping, p string) string {
	for _, m := range maps {
		remote := strings.TrimRight(m.Remote, "/")
		if remote == "" {
			continue
		}
		local := strings.TrimRight(m.Local, "/")
		if p == remote {
			return local
		}
		if strings.HasPrefix(p, remote+"/") {
			return local + p[len(remote):]
		}
	}
	return p
}

// ClientConfig is a stored download client.
type ClientConfig struct {
	ID           int64
	Type         string // qbittorrent | sabnzbd | transmission | deluge | nzbget
	Name         string
	URL          string
	Username     string
	Password     string // API key for sabnzbd
	Category     string
	Enabled      bool
	PathMappings []PathMapping
	// ManualApproval holds a completed download at 'awaiting_import' until
	// the user approves it, instead of importing automatically.
	ManualApproval bool
	// Mode is how Monarr learns this client's state: "poll" (ask every
	// 30 s) or "push" (hold the client's event stream open). Push still
	// polls underneath — it is an optimization, never a dependency — so
	// the worst case for a client wrongly set to push is the behavior it
	// had before. Empty means poll.
	Mode string
	// RemoveCompleted deletes the payload from the client once monarr has
	// imported it.
	//
	// Off means every grab leaves a second full copy behind for as long as the
	// client keeps it, and when the client's directory and the library are on
	// different filesystems — the normal arrangement — that copy is real bytes
	// rather than a hardlink. It adds up faster than anyone expects.
	//
	// Not defaulted the same way for everything. Usenet has no obligation once
	// the download is done, so those default on. A torrent is still seeding,
	// and monarr cannot yet tell "finished seeding" from "seeding happily", so
	// those default off and stay a deliberate choice.
	RemoveCompleted bool
}

// ProtocolOfClient reports whether a client type speaks usenet or torrent.
// It lives here rather than in the acquisition service because the answer
// changes defaults in the API layer too — a usenet client has no obligation
// after a download and a torrent is still seeding, and that difference decides
// what RemoveCompleted starts as.
func ProtocolOfClient(clientType string) string {
	switch clientType {
	case "sabnzbd", "nzbget", "nzbd":
		return ProtocolUsenet
	}
	return "torrent"
}

// ProtocolUsenet is the protocol name of usenet releases and clients.
const ProtocolUsenet = "usenet"

// IsNativeRunnerClient keeps Runner custody guards independent of its protocol.
func IsNativeRunnerClient(clientType string) bool {
	return clientType == "nzbd" || clientType == "runner-torrent"
}

// Handle identifies an item inside a download client (torrent hash, nzo id).
type Handle string

// DownloadState is the client-side lifecycle.
type DownloadState string

// Client-side states, reconciled onto the downloads table.
const (
	StateQueued      DownloadState = "queued"
	StateDownloading DownloadState = "downloading"
	StateCompleted   DownloadState = "completed"
	StateFailed      DownloadState = "failed"
	// StateRemoved is an operator deleting the job in the download client.
	//
	// It is deliberately not StateFailed+Blameless, which is what it used to
	// be. Blameless stops the blocklist, and stopping the blocklist is only
	// half of what a deletion means: the failure path then ran its automatic
	// re-search and grabbed a replacement within seconds. Deleting a job in
	// nzbd and watching Monarr immediately fetch another copy of the same
	// film is not a bug in the re-search — the re-search is right about
	// failures. It is a bug in calling this a failure.
	//
	// A deletion is an instruction. Monarr stops, records why, and does not
	// go looking for another copy of something you just said you did not
	// want. Wanting it again is what the Search button is for.
	StateRemoved DownloadState = "removed"
)

// DownloadStatus is one item's live state in a client.
// DownloadControl is Runner's additive persisted control contract. Its
// revision is scoped to this client, handle, instance and transfer association.
type DownloadControl struct {
	Version     int    `json:"version"`
	Revision    string `json:"revision"`
	Lifecycle   string `json:"lifecycle"`
	Cause       string `json:"cause"`
	Stage       string `json:"stage"`
	ManualPause bool   `json:"manual_pause,omitempty"`
	RetryPolicy string `json:"retry_policy"`
	Message     string `json:"message"`
	Instance    string `json:"instance"`
	// DeadlineInS is the seconds left before Runner ends this hold as
	// failed/hold_expired (contract section 2.3): relative, because hosts do
	// not share a clock. Nil from a Runner older than contract v2.
	DeadlineInS  *int64 `json:"deadline_in_s,omitempty"`
	DeadlineUnix *int64 `json:"deadline_unix,omitempty"`
}

func (c *DownloadControl) Held() bool {
	return c != nil && (c.Version != 1 || c.Lifecycle == "held" ||
		(c.Lifecycle != "running" && c.Lifecycle != "succeeded" && c.Lifecycle != "failed"))
}

type DownloadStatus struct {
	BytesCompleted   *int64
	ConnectedSeeds   *int
	Availability     *float64
	OperationalState string
	Control          *DownloadControl

	Handle   Handle
	Name     string
	Transfer string // stable Monarr request token when the client exposes it
	State    DownloadState
	Progress float64 // 0..1
	SavePath string  // where the payload lands when completed
	Message  string
	// Stage is the client's own post-processing stage, in the client's own
	// spelling — nzbd's `par_verify`, `unpack`, `move` and so on. Empty for a
	// plain fetch and for clients that have no such phase.
	//
	// Both channels already knew this and both threw it away: the poll turned
	// `{"post":{"stage":"par_repair"}}` into the sentence "post-processing:
	// par repair" and dropped the name, and the event stream carried it on
	// ClientEvent where the reconciler never looked. So twenty minutes of
	// repairing a damaged archive was reported as "downloading" — not a
	// summary of what was happening, a different claim about it.
	Stage string
	// RateBps and RemainingBytes are the client's own per-job transfer
	// numbers (Runner's rate_bps and remaining_bytes), relayed unchanged so an
	// ETA is the client's arithmetic, not Curator's. Nil = not reported.
	RateBps        *int64
	RemainingBytes *int64
	// Blameless marks a StateFailed the RELEASE is not responsible for, so
	// it must not be blocklisted.
	//
	// The distinction is not academic. A failed download normally means a bad
	// release, and blocklisting it is how Monarr avoids spending the night
	// re-grabbing the same broken copy. But "someone clicked delete in the
	// download client" arrives on exactly the same channel, and treating that
	// as the release's fault burns a good one and sends Monarr after a worse
	// copy — a punishment for an operator action, applied silently and
	// permanently.
	Blameless bool
	// FetchedKnown marks a StateFailed whose Progress is the share of the
	// release the client actually fetched, measured from its own record.
	// Without it a failure's progress is a stale or default value, and the
	// re-grab budget, which counts bytes, must treat it as a full download.
	FetchedKnown bool
}

// DownloadClient adds and tracks downloads (blueprint §5 ports).
type DownloadClient interface {
	Add(ctx context.Context, downloadURL, category string) (Handle, error)
	Statuses(ctx context.Context) ([]DownloadStatus, error)
	Remove(ctx context.Context, h Handle, deleteData bool) error
	Test(ctx context.Context) error
}

// TaggedAdder is an OPTIONAL capability: a client that can carry Monarr's
// release name and transfer id onto the download itself, so the client can
// show the human title from the first queued frame and the same id is visible
// there, in whatever it reports back, and in Monarr's handoff trace.
// Grepping one id across both applications is the point.
//
// Optional rather than part of DownloadClient because most clients have
// nowhere to put it — qBittorrent tags and SABnzbd's nzo metadata are not
// the same thing and pretending otherwise would make every adapter lie
// about a capability only one of them has. Callers type-assert; a client
// that does not implement this gets a plain Add and Monarr keeps the id
// on its own row.
type TaggedAdder interface {
	AddTagged(ctx context.Context, downloadURL, category, name, transfer string) (Handle, error)
}

// AddOptions carries optional metadata a capable client can apply atomically
// when it creates a download. Priority is nzbd-compatible: higher values are
// scheduled first and 900 is force.
type AddOptions struct {
	Name             string
	Transfer         string
	Priority         int
	DeliveryExpected bool
	ManualAdditional bool
}

// ConfiguredAdder is the most capable optional add path. Callers prefer it to
// TaggedAdder so priority, display name, and transfer id cross the boundary in
// the one request that creates the client job.
type ConfiguredAdder interface {
	AddWithOptions(ctx context.Context, downloadURL, category string, options AddOptions) (Handle, error)
}

// JobPrioritizer is a client whose queued jobs' scheduler priority can be read
// and changed after admission (Runner's native `GET /api/v1/jobs/{id}` and
// `PUT /api/v1/jobs/{id}/priority`). found is false when the job is no longer
// in the client's queue. SetJobPriority reports applied false when the client
// answered that the job was not found, which Runner also answers when it
// refuses a change and rolls it back; a caller reads the job again to tell
// the two apart. Clients without it keep the priority they were admitted
// with.
type JobPrioritizer interface {
	JobPriority(ctx context.Context, h Handle) (priority int, found bool, err error)
	SetJobPriority(ctx context.Context, h Handle, priority int) (applied bool, err error)
}

// ExactTransferCorrelator marks clients that can attach the supplied transfer
// token to a newly admitted job and return it verbatim in DownloadStatus. Such
// clients may acknowledge Add before their native handle is discoverable; the
// caller must persist the accepted token and wait for exact-token correlation,
// never fall back to title matching or replay Add.
type ExactTransferCorrelator interface {
	SupportsExactTransferCorrelation() bool
}

// ClientEventKind is what a pushed event says happened.
type ClientEventKind string

// Event kinds. Progress is advisory; the other three are decisions.
const (
	// EventProgress is a rate/percentage update. High frequency, no
	// decision attached — consumers throttle it.
	EventProgress ClientEventKind = "progress"
	// EventStage is post-processing moving between stages (verify,
	// repair, unpack). This is what turns "stuck" into "repairing, since
	// four minutes ago".
	EventStage ClientEventKind = "stage"
	// EventCompleted means the payload is finished AND ready to import —
	// past post-processing, with a path attached.
	EventCompleted ClientEventKind = "completed"
	// EventFailed means the client gave up on this download.
	EventFailed ClientEventKind = "failed"
	// EventRemoved means somebody deleted the job in the download client.
	//
	// Distinct from EventFailed so the stream describes itself honestly: a
	// consumer reading its own event log should be able to tell an operator
	// action from a broken release without inspecting a boolean three fields
	// away. Carries StateRemoved in Status, so poll and push reach the same
	// branch of the reconciler.
	EventRemoved ClientEventKind = "removed"
	// EventReset means the stream could not be resumed and anything may
	// have been missed. The consumer must reconcile by polling before it
	// trusts the stream again. It is the difference between a consumer
	// that knows it is behind and one that silently is.
	EventReset ClientEventKind = "reset"
)

// ClientEvent is one pushed observation about one download.
type ClientEvent struct {
	Handle Handle
	Kind   ClientEventKind
	// Stage is the post-processing stage name when Kind is EventStage.
	Stage string
	// Status is populated for progress/completed/failed, in exactly the
	// shape the poller produces — so both channels feed one reconciler
	// rather than two that can disagree.
	Status DownloadStatus
	// Seq is the client's own event cursor, for logs and for saying which
	// channel delivered a step. Zero when the client does not number.
	Seq uint64
	// Fact is the pipeline v2 reading of the event, for clients on the
	// reducer (RunnerFeeds). Nil from every other client.
	Fact *RunnerFact
}

// Subscriber is an OPTIONAL capability: a client that can push state
// changes instead of waiting to be asked.
//
// Optional because most download clients have no such stream, and a port
// every adapter must implement by returning "unsupported" is a port that
// tells you nothing. Push is also never load-bearing — the poll keeps
// running underneath — so a client that cannot stream loses latency and
// nothing else.
//
// The returned channel is closed when ctx is cancelled or the stream ends
// unrecoverably. Implementations reconnect internally and report a gap
// they could not bridge as an EventReset rather than by closing.
type Subscriber interface {
	Subscribe(ctx context.Context) (<-chan ClientEvent, error)
}

// ConnectionSubscriber reports transport transitions for subscribers that
// reconnect internally. A nil error means the server accepted the stream.
type ConnectionSubscriber interface {
	SubscribeWithConnection(context.Context, func(error)) (<-chan ClientEvent, error)
}

// Capacity is a download client's own account of whether it can keep
// working — the queue-hold reasons, in its words.
//
// Every field here is a state where the client is up, answering, and
// downloading nothing. That combination is the one worth surfacing:
// "unreachable" is obvious from the outside and gets noticed, while "fine,
// but the destination disk is full" looks identical to "idle" until
// somebody wonders where last night's episodes went.
type Capacity struct {
	Version        string
	DiskLow        bool
	QuotaReached   bool
	BlockedServers int
	Paused         bool
	// HealthAbort is a POLICY, not a problem: nzbd sets it whenever
	// `[post] health_action` is park or delete, which is a deliberate and
	// sensible operator choice — it stops wasting bandwidth on a download
	// that cannot be repaired. It is reported as context, never as a
	// fault. See Problems().
	HealthAbort bool
}

// Problems renders the capacity as plain sentences, or nothing when there
// is nothing wrong. Plain words on purpose: a health page that says
// "quota_reached: true" has made the reader translate.
//
// HealthAbort is deliberately absent. Plan §5.6 maps it to an error, but
// the field does not mean what that reading assumed: nzbd derives it from
// `[post] health_action`, so it is true on any server configured to park or
// delete unrepairable downloads — a default-good setting, on permanently.
// Reporting it as an error produced a red badge that could never clear,
// which is the exact failure this file is careful about everywhere else.
func (c Capacity) Problems() []string {
	var out []string
	if c.DiskLow {
		out = append(out, "the destination disk is low on space")
	}
	if c.QuotaReached {
		out = append(out, "the download quota is used up")
	}
	if c.BlockedServers > 0 {
		out = append(out, fmt.Sprintf("%d news server(s) are blocked", c.BlockedServers))
	}
	if c.Paused {
		out = append(out, "the queue is paused")
	}
	return out
}

// CapacityReporter is an OPTIONAL capability: a client that can say why it
// is not downloading, beyond the queue itself.
//
// Optional because most clients have no such notion, and because a client
// that cannot answer must not thereby look unhealthy. Asserted for, in the
// same shape as TaggedAdder and Subscriber.
type CapacityReporter interface {
	Capacity(ctx context.Context) (Capacity, error)
}

// SameJobResumer resumes the existing handle after resource admission.
type SameJobResumer interface {
	Resume(context.Context, Handle) error
}

// QueueCanceller cancels a job only while it is still in the client's queue.
// Unlike Remove it never falls back to deleting a finished job's history
// record: a job that already left the queue (HTTP 404) is not an error.
type QueueCanceller interface {
	CancelQueued(context.Context, Handle) error
}

// CompleteInventory is optional evidence that includes all live and retained
// historical jobs. A bounded history response cannot prove submission absence.
type CompleteInventory interface {
	Inventory(context.Context) ([]DownloadStatus, bool, error)
}
