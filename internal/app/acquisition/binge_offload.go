package acquisition

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// Binge plan offloads (ADR 0033 §5). The plan decides which of its files go
// behind the group; each goes as an ordinary episode-scope Offload (ADR
// 0028), the path the after-watching rule uses, with the preview
// fingerprint, history, fences and Cinema sub-deliveries of any Offload.
// There is no second deletion path.
//
// A plan's Offload can wait queued (behind other work on the title, the
// share, a restart) while the plan's watch state changes, so the plan is
// asked again, under its lock, right before the Offload deletes anything
// (BingeOffloadGate).

// BingeRequestPrefix is reserved for the request ids of plan offloads: a
// person's Offload may not use it.
const BingeRequestPrefix = "binge:"

// BingeCancelReason starts the reason of every plan offload the plan itself
// cancelled, telling it from one a person stopped.
const BingeCancelReason = "Binge plan: "

// ErrBingePlanBusy: the plan is being reconciled; ask again shortly.
var ErrBingePlanBusy = errors.New("binge plan busy")

// BingeOffloadGate answers, under the plan's lock, whether the plan still
// lets the offload with this request id go now (satisfied by
// *binge.Service). ErrBingePlanBusy means ask again later.
type BingeOffloadGate interface {
	BingeOffloadDue(ctx context.Context, planID int64, requestID string) (bool, error)
}

type bingeGateBox struct{ gate BingeOffloadGate }

// SetBingeOffloadGate wires the plan service that re-checks a plan offload
// before it deletes anything. Without one, a plan offload never starts
// deleting.
func (s *Service) SetBingeOffloadGate(g BingeOffloadGate) { s.bingeGate.Store(&bingeGateBox{g}) }

// BingeOffload is one plan offload: a group of episodes sharing files, every
// one of which the plan lets go, and the plan's files that cover them.
type BingeOffload struct {
	PlanID, ItemID int64
	// EpisodeID is the group's first episode, the Offload's scope; Episodes
	// is every episode of the group.
	EpisodeID int64
	Episodes  []int64
	// FileIDs are the files the plan decided on, every one carrying its id.
	FileIDs []int64
}

// BingeOffloadOutcome is what one OffloadBingeEpisodes call did.
type BingeOffloadOutcome struct {
	Started bool
	// Exists: the group already has an Offload that is open, finished, or
	// stopped by a person (which the plan respects: only new files make a
	// new group).
	Exists bool
	// Waiting says why nothing started now; the next pass tries again.
	Waiting string
}

// BingeOffloadRequestPrefix starts the request id of every offload the plan
// starts.
func BingeOffloadRequestPrefix(planID int64) string {
	return fmt.Sprintf("%s%d:", BingeRequestPrefix, planID)
}

// BingeOffloadRequestID is the base request id of one plan offload. It
// carries the file ids, so the same files are always the same group while a
// re-acquired episode (new files) is a new one. A retry after a failure
// adds ":r<n>".
func BingeOffloadRequestID(o BingeOffload) string {
	ids := slices.Clone(o.FileIDs)
	slices.Sort(ids)
	h := sha256.New()
	for _, id := range ids {
		fmt.Fprintf(h, "%d,", id)
	}
	return fmt.Sprintf("%s%d:e%d:%s", BingeOffloadRequestPrefix(o.PlanID), o.ItemID, o.EpisodeID, hex.EncodeToString(h.Sum(nil))[:16])
}

// BingeOffloadRequestBase strips a retry's attempt suffix.
func BingeOffloadRequestBase(requestID string) string {
	base, _ := splitBingeAttempt(requestID)
	return base
}

// bingeRetrySep starts a retry's suffix. "r" is outside the hash's hex
// alphabet and no other part of a base request id contains ":r", so a hash
// is never mistaken for a suffix.
const bingeRetrySep = ":r"

func splitBingeAttempt(requestID string) (string, int) {
	if i := strings.LastIndex(requestID, bingeRetrySep); i > 0 {
		if n, err := strconv.Atoi(requestID[i+len(bingeRetrySep):]); err == nil && n > 0 {
			return requestID[:i], n
		}
	}
	return requestID, 0
}

func bingeAttemptID(base string, n int) string {
	if n == 0 {
		return base
	}
	return fmt.Sprintf("%s%s%d", base, bingeRetrySep, n)
}

// BingePlanOfRequest is the plan a plan offload's request id names.
func BingePlanOfRequest(requestID string) (int64, bool) {
	rest, ok := strings.CutPrefix(requestID, BingeRequestPrefix)
	if !ok {
		return 0, false
	}
	id, _, _ := strings.Cut(rest, ":")
	n, err := strconv.ParseInt(id, 10, 64)
	return n, err == nil && n > 0
}

// bingeRetryAfter is the wait before a failed plan offload is tried again
// under a new request: 15 minutes doubling to 6 hours.
func bingeRetryAfter(attempt int) time.Duration {
	d := 15 * time.Minute
	for i := 0; i < attempt && d < 6*time.Hour; i++ {
		d *= 2
	}
	return min(d, 6*time.Hour)
}

// BingeCancelledByPlan reports a plan offload the plan itself cancelled, not
// a person's Stop.
func BingeCancelledByPlan(op sqlite.OffloadOperation) bool {
	return op.State == "cancelled" && strings.HasPrefix(op.LastError, BingeCancelReason)
}

// BingeOffloadSettled reports whether a group's latest Offload is done with
// for good: finished, or stopped by a person. A failed one, one waiting for
// review and one the plan cancelled are tried again; an open one is not done.
func BingeOffloadSettled(op sqlite.OffloadOperation) bool {
	return op.State == "complete" || (op.State == "cancelled" && !BingeCancelledByPlan(op))
}

// OffloadBingeEpisodes starts one plan offload, unless the group already has
// an Offload that is open, finished or stopped by a person. A failed one, or
// one waiting for review, is retried under a new request after a backoff;
// one the plan cancelled starts again at once. It starts nothing, and says
// why, while higher-class work holds the show's device, while the Offload
// would be blocked (a download or import on the episodes, an unreadable
// share), while Cinema would drop the title's watch history, or when the
// Offload would delete any file the plan did not decide on or offload any
// episode outside the group.
func (s *Service) OffloadBingeEpisodes(ctx context.Context, o BingeOffload) (BingeOffloadOutcome, error) {
	var out BingeOffloadOutcome
	if o.PlanID == 0 || o.ItemID == 0 || o.EpisodeID == 0 || len(o.FileIDs) == 0 {
		return out, fmt.Errorf("%w: a plan offload names its plan, show, episode and files", ErrInvalidOffload)
	}
	base := BingeOffloadRequestID(o)
	requestID := base
	last, err := s.db.LatestOffloadRequestedAs(ctx, base)
	switch {
	case errors.Is(err, sqlite.ErrNotFound):
	case err != nil:
		return out, err
	case sqlite.OffloadOpen(last.State) || BingeOffloadSettled(last):
		out.Exists = true
		return out, nil
	default:
		_, n := splitBingeAttempt(last.RequestID)
		if !BingeCancelledByPlan(last) {
			if retry := last.UpdatedAt + bingeRetryAfter(n).Milliseconds(); time.Now().UnixMilli() < retry {
				out.Waiting = fmt.Sprintf("the last attempt is %s; it is tried again after %s", last.State, time.UnixMilli(retry).UTC().Format(time.RFC3339))
				return out, nil
			}
		}
		requestID = bingeAttemptID(base, n+1)
	}
	if path, err := s.db.ImportDestination(ctx, o.ItemID, 0); err == nil && path != "" {
		if why := s.offloadYield(s.offloadDevices(ctx, []string{path})); why != "" {
			out.Waiting = why
			return out, nil
		}
	}
	req := OffloadRequest{ItemID: o.ItemID, Scope: "episode", EpisodeID: o.EpisodeID}
	plan, err := s.planOffload(ctx, req)
	if err != nil {
		return out, err
	}
	p := plan.preview
	switch {
	case p.CinemaWarning:
		out.Waiting = "Cinema does not keep watch history for offloaded titles: " + p.Cinema
		return out, nil
	case p.Blocked != nil:
		out.Waiting = p.Blocked.Message
		return out, nil
	}
	if !planOwnsOffload(plan, o) {
		out.Waiting = "the episode's files changed"
		return out, nil
	}
	req.RequestID, req.PlanFingerprint = requestID, p.Fingerprint
	if _, err := s.StartOffload(ctx, req); err != nil {
		var blocked *OffloadBlockedError
		switch {
		case errors.As(err, &blocked):
			out.Waiting = blocked.Blocked.Message
			return out, nil
		case errors.Is(err, ErrOffloadStalePreview):
			out.Waiting = "the episode's files changed"
			return out, nil
		}
		return out, err
	}
	out.Started = true
	return out, nil
}

// planOwnsOffload reports whether the Offload deletes only the files the
// plan decided on and offloads only the group's episodes.
func planOwnsOffload(plan *offloadPlan, o BingeOffload) bool {
	for _, f := range plan.files {
		if f.Kind == "media" && !slices.Contains(o.FileIDs, f.FileID) {
			return false
		}
	}
	for _, id := range plan.episodes {
		if !slices.Contains(o.Episodes, id) {
			return false
		}
	}
	return true
}

// BingeOffloadUnavailable reports, with Cinema's line, that an Offload
// would make Cinema drop the title's watch history (a Cinema without the
// offload feature): plans do not offload then (ADR 0033 §7).
func (s *Service) BingeOffloadUnavailable(ctx context.Context) (string, bool) {
	return s.offloadCinemaLine(ctx)
}

// CancelBingeOffloads cancels, with reason, the plan offloads whose own
// request id starts with prefix (a plan's prefix, or one request id), that
// are queued (with review, also those waiting for review), and that no
// person also asked for, and reports how many. One already deleting
// finishes, as ADR 0028 §6 requires.
func (s *Service) CancelBingeOffloads(ctx context.Context, prefix, reason string, review bool) (int64, error) {
	n, err := s.db.CancelOffloadsOnlyRequestedAs(ctx, prefix, BingeRequestPrefix, BingeCancelReason+reason, review)
	if err != nil || n == 0 {
		return n, err
	}
	s.InvalidateWanted()
	s.dispatchOffloads(s.rematchBase())
	return n, nil
}

// QueuedBingeOffloads lists the plan's queued offloads no person also asked
// for.
func (s *Service) QueuedBingeOffloads(ctx context.Context, planID int64) ([]sqlite.OffloadOperation, error) {
	return s.db.QueuedOffloadsOnlyRequestedAs(ctx, BingeOffloadRequestPrefix(planID), BingeRequestPrefix)
}

// bingeActivation is the plan's last word before a queued Offload deletes
// anything: an operation only plans asked for goes only if its plan still
// lets that exact group go now. It reports whether activation may go on;
// when not, the operation was left queued with a reason, or cancelled.
func (s *Service) bingeActivation(ctx context.Context, op sqlite.OffloadOperation) (bool, error) {
	planID, ok := BingePlanOfRequest(op.RequestID)
	if !ok {
		return true, nil
	}
	only, err := s.db.OffloadOnlyRequestedAs(ctx, op.ID, op.RequestID, BingeRequestPrefix)
	if err != nil {
		return false, err
	}
	if !only {
		return true, nil // a person asked for it too
	}
	box := s.bingeGate.Load()
	if box == nil || box.gate == nil {
		return false, s.db.SetQueuedOffloadReason(ctx, op.ID, "Waiting for its binge plan")
	}
	due, err := box.gate.BingeOffloadDue(ctx, planID, op.RequestID)
	switch {
	case errors.Is(err, ErrBingePlanBusy):
		return false, s.db.SetQueuedOffloadReason(ctx, op.ID, "Waiting for its binge plan")
	case err != nil:
		return false, err
	case !due:
		// The runner holds the title here, so only the row changes.
		_, err := s.db.CancelOffloadsOnlyRequestedAs(ctx, op.RequestID, BingeRequestPrefix,
			BingeCancelReason+"its group no longer lets this episode go", false)
		return false, err
	}
	return true, nil
}
