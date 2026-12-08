// Package diskio is Curator's side of the shared, advisory disk I/O view
// (ADR 0032).
//
// Three things live here and nothing else:
//
//   - Claims: what Curator is doing to each storage device right now (an
//     import copying, an offload deleting, a library scan reading), held for
//     exactly as long as the work runs. They are published by
//     GET /api/v1/system/io in the same shape Cinema publishes its own, so
//     either app can see the other's.
//   - Peers: the last report read from each peer application. A report older
//     than PeerTTL is treated as missing, and missing is "unknown" — it never
//     blocks anything.
//   - Latency: the NFS latency Curator itself observes per mount, reduced to
//     ok / strained / saturated with hysteresis (monitor.go).
//
// The layer is advisory. It complements each application's own admission
// (Curator's per-device import limit, Cinema's per-disk lease); it is never
// on a playback or download path, and the only behaviour it drives is that
// offloads and the after-watching rule wait while higher-class work is live
// on the same device.
package diskio

import (
	"slices"
	"strconv"
	"sync"
	"time"
)

// Class orders claims. Higher classes go first; a lower-class job that can
// wait (offload, the after-watching rule) waits while a higher one is live on
// its device.
type Class string

const (
	ClassPlayback Class = "playback"
	ClassImport   Class = "import"
	ClassOffload  Class = "offload"
	ClassScan     Class = "scan"
)

func (c Class) rank() int {
	switch c {
	case ClassPlayback:
		return 4
	case ClassImport:
		return 3
	case ClassOffload:
		return 2
	case ClassScan:
		return 1
	}
	return 0
}

// Above reports whether c outranks other.
func (c Class) Above(other Class) bool { return c.rank() > other.rank() }

// ClaimTTL is the lease a published claim advertises: a reader that has not
// refreshed within it must treat the claim as gone. Curator's own claims are
// released explicitly; the TTL is for the reader's benefit.
const ClaimTTL = 60 * time.Second

// PeerTTL is how long a peer's report is believed.
const PeerTTL = 60 * time.Second

// Claim is one live piece of work on one device. The JSON shape is the
// cross-application contract of GET /api/v1/system/io (ADR 0032).
type Claim struct {
	App      string    `json:"app"`
	DeviceID string    `json:"device_id"`
	Class    Class     `json:"class"`
	Kind     string    `json:"kind"`
	Title    string    `json:"title,omitempty"`
	BytesEst int64     `json:"bytes_est"`
	Started  time.Time `json:"started"`
	TTL      int       `json:"ttl"`
}

// Device is one entry of the device map.
type Device struct {
	DeviceID   string  `json:"device_id"`
	Label      string  `json:"label"`
	Kind       string  `json:"kind,omitempty"`
	State      State   `json:"state"`
	LatencyMs  float64 `json:"latency_ms,omitempty"`
	ReadBps    float64 `json:"read_bps,omitempty"`
	WriteBps   float64 `json:"write_bps,omitempty"`
	FreeBytes  *int64  `json:"free_bytes,omitempty"`
	TotalBytes *int64  `json:"total_bytes,omitempty"`
	Stores     []Store `json:"stores"`
}

// Store is one share on a device, as the reporting application sees it.
type Store struct {
	Name       string  `json:"name"`
	Path       string  `json:"path"`
	State      State   `json:"state"`
	LatencyMs  float64 `json:"latency_ms,omitempty"`
	ReadBps    float64 `json:"read_bps,omitempty"`
	WriteBps   float64 `json:"write_bps,omitempty"`
	FreeBytes  *int64  `json:"free_bytes,omitempty"`
	TotalBytes *int64  `json:"total_bytes,omitempty"`
	RootID     int64   `json:"root_id,omitempty"`
}

// Report is GET /api/v1/system/io.
type Report struct {
	App         string    `json:"app"`
	GeneratedAt time.Time `json:"generated_at"`
	Devices     []Device  `json:"devices"`
	Claims      []Claim   `json:"claims"`
}

// Peer is the last thing read from one peer application.
type Peer struct {
	Name      string    `json:"name"`
	State     string    `json:"state"` // ok | unknown
	FetchedAt time.Time `json:"fetched_at,omitzero"`
	Error     string    `json:"error,omitempty"`
	Report    *Report   `json:"report,omitempty"`
}

// Registry holds Curator's live claims and the peers' last reports.
type Registry struct {
	mu     sync.Mutex
	seq    uint64
	claims map[uint64]Claim
	peers  map[string]peerEntry
	now    func() time.Time
	// resolve maps a path, as a peer reports one of its shares, to the
	// Curator device holding it ("" = none). Curator owns the device map.
	resolve func(path string) string
}

// SetResolver installs the path-to-device map peers' claims are placed by.
func (r *Registry) SetResolver(resolve func(path string) string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.resolve = resolve
	r.mu.Unlock()
}

// placePeerClaim is the Curator device a peer claim is on: its own id when
// Curator knows it, else the device holding one of the peer device's shares.
func (r *Registry) placePeerClaim(rep *Report, c Claim, known func(string) bool) string {
	if known(c.DeviceID) || r.resolve == nil {
		return c.DeviceID
	}
	for _, d := range rep.Devices {
		if d.DeviceID != c.DeviceID {
			continue
		}
		for _, st := range d.Stores {
			if dev := r.resolve(st.Path); dev != "" {
				return dev
			}
		}
	}
	return c.DeviceID
}

// PeerClaimsOn returns fresh peer claims placed on Curator's devices, keyed
// by the Curator device id (unplaced claims keep their own id).
func (r *Registry) PeerClaimsOn(known func(string) bool) map[string][]Claim {
	out := map[string][]Claim{}
	if r == nil {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for _, e := range r.peers {
		if e.report == nil || now.Sub(e.fetchedAt) > PeerTTL {
			continue
		}
		for _, c := range e.report.Claims {
			dev := r.placePeerClaim(e.report, c, known)
			out[dev] = append(out[dev], c)
		}
	}
	return out
}

type peerEntry struct {
	report    *Report
	fetchedAt time.Time
	err       string
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{claims: map[uint64]Claim{}, peers: map[string]peerEntry{}, now: time.Now}
}

// Hold records a claim until release is called. Release is idempotent. A
// nil registry or an empty device holds nothing.
func (r *Registry) Hold(c Claim) (release func()) {
	if r == nil || c.DeviceID == "" {
		return func() {}
	}
	r.mu.Lock()
	r.seq++
	id := r.seq
	c.App = "curator"
	if c.Started.IsZero() {
		c.Started = r.now()
	}
	c.TTL = int(ClaimTTL / time.Second)
	r.claims[id] = c
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.claims, id)
			r.mu.Unlock()
		})
	}
}

// Claims is Curator's live claims, oldest first.
func (r *Registry) Claims() []Claim {
	if r == nil {
		return []Claim{}
	}
	r.mu.Lock()
	ids := make([]uint64, 0, len(r.claims))
	for id := range r.claims {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]Claim, 0, len(ids))
	for _, id := range ids {
		out = append(out, r.claims[id])
	}
	r.mu.Unlock()
	return out
}

// SetPeer stores the outcome of one read of a peer.
func (r *Registry) SetPeer(name string, report *Report, err error) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	e := r.peers[name]
	if err != nil {
		e.err = err.Error()
	} else {
		e = peerEntry{report: report, fetchedAt: r.now()}
	}
	r.peers[name] = e
}

// RetainPeers forgets peers no longer configured.
func (r *Registry) RetainPeers(names []string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for name := range r.peers {
		if !slices.Contains(names, name) {
			delete(r.peers, name)
		}
	}
}

// Peers is each configured peer's last report, with stale ones (older than
// PeerTTL) reported as unknown and their report withheld.
func (r *Registry) Peers() []Peer {
	if r == nil {
		return []Peer{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	out := make([]Peer, 0, len(r.peers))
	for name, e := range r.peers {
		p := Peer{Name: name, State: "unknown", FetchedAt: e.fetchedAt, Error: e.err}
		if e.report != nil && now.Sub(e.fetchedAt) <= PeerTTL {
			p.State = "ok"
			p.Report = e.report
		} else if p.Error == "" {
			p.Error = "no report in the last " + strconv.Itoa(int(PeerTTL/time.Second)) + " s"
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Peer) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	return out
}

// Outranking returns a live claim on device whose class is above class:
// Curator's own, or a fresh peer's. Missing or stale peer data is no claim at
// all, so it never makes anything wait.
func (r *Registry) Outranking(device string, class Class) (Claim, bool) {
	if r == nil || device == "" {
		return Claim{}, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var best Claim
	found := false
	consider := func(c Claim) {
		if c.DeviceID == device && c.Class.Above(class) && (!found || c.Class.Above(best.Class)) {
			best, found = c, true
		}
	}
	for _, c := range r.claims {
		consider(c)
	}
	now := r.now()
	for _, e := range r.peers {
		if e.report == nil || now.Sub(e.fetchedAt) > PeerTTL {
			continue
		}
		for _, c := range e.report.Claims {
			c.DeviceID = r.placePeerClaim(e.report, c, func(id string) bool { return id == device })
			consider(c)
		}
	}
	return best, found
}
