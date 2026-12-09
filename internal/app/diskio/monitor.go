package diskio

import (
	"bufio"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
)

// State is a device's or store's latency state as Curator observes it.
type State string

const (
	StateOK        State = "ok"
	StateStrained  State = "strained"
	StateSaturated State = "saturated"
	StateUnknown   State = "unknown"
)

func (s State) rank() int {
	switch s {
	case StateStrained:
		return 1
	case StateSaturated:
		return 2
	}
	return 0
}

// Worse returns the worse of two states; unknown loses to anything known.
func Worse(a, b State) State {
	if a == "" || a == StateUnknown {
		return b
	}
	if b == "" || b == StateUnknown {
		return a
	}
	if b.rank() > a.rank() {
		return b
	}
	return a
}

// Thresholds are the per-operation NFS latencies (execute time per READ or
// WRITE, in milliseconds) that move a mount between states. Entering a worse
// state takes Confirm consecutive samples above its enter threshold; leaving
// it takes Confirm consecutive samples below its exit threshold, so a mount
// near a boundary does not flap.
const (
	strainedEnterMs  = 50.0
	strainedExitMs   = 30.0
	saturatedEnterMs = 250.0
	saturatedExitMs  = 150.0
	confirmSamples   = 3
	// idleDecay: a mount that saw no READ or WRITE for this long is ok
	// again — "nothing is waiting on it" is the observation, not "it is
	// still as slow as the last time anyone asked".
	idleDecay = 60 * time.Second
)

// MountSample is one mount's cumulative READ and WRITE counters from
// /proc/self/mountstats.
type MountSample struct {
	Device     string // server:/export
	MountPoint string
	Ops        int64 // READ + WRITE operations
	ExecuteMs  int64 // their cumulative execute time
	ReadBytes  int64
	WriteBytes int64
}

// ParseMountstats reads /proc/self/mountstats and returns the NFS mounts.
// Mounts without per-op statistics (non-NFS) are skipped.
func ParseMountstats(r io.Reader) ([]MountSample, error) {
	var out []MountSample
	var cur *MountSample
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "device ") {
			cur = nil
			// device <dev> mounted on <mountpoint> with fstype <type> ...
			f := strings.Fields(line)
			if len(f) >= 8 && f[2] == "mounted" && f[3] == "on" && f[5] == "with" && f[6] == "fstype" && strings.HasPrefix(f[7], "nfs") {
				out = append(out, MountSample{Device: f[1], MountPoint: unescapeMount(f[4])})
				cur = &out[len(out)-1]
			}
			continue
		}
		if cur == nil {
			continue
		}
		t := strings.TrimSpace(line)
		op, rest, ok := strings.Cut(t, ":")
		if !ok || (op != "READ" && op != "WRITE") {
			continue
		}
		f := strings.Fields(rest)
		// ops trans timeouts bytes_sent bytes_recv queue_ms rtt_ms execute_ms [errors]
		if len(f) < 8 {
			continue
		}
		n := func(i int) int64 { v, _ := strconv.ParseInt(f[i], 10, 64); return v }
		cur.Ops += n(0)
		cur.ExecuteMs += n(7)
		if op == "READ" {
			cur.ReadBytes += n(4)
		} else {
			cur.WriteBytes += n(3)
		}
	}
	return out, sc.Err()
}

// unescapeMount undoes the octal escaping /proc uses for spaces and tabs.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// MountState is the monitor's current view of one mount.
type MountState struct {
	MountPoint string `json:"mountPoint"`
	// Source is the NFS export ("nas:/20T"), the id a peer that mounts
	// the same export reports it under.
	Source     string    `json:"source,omitempty"`
	State      State     `json:"state"`
	LatencyMs  float64   `json:"latencyMs"`
	ReadBps    float64   `json:"readBps"`
	WriteBps   float64   `json:"writeBps"`
	ObservedAt time.Time `json:"observedAt"`
}

type mountTrack struct {
	prev     MountSample
	prevAt   time.Time
	lastOpAt time.Time
	state    State
	up, down int
	view     MountState
}

// Monitor turns successive mountstats samples into per-mount states.
type Monitor struct {
	mu     sync.Mutex
	mounts map[string]*mountTrack
}

// NewMonitor returns an empty monitor; until it has two samples every mount
// is unknown.
func NewMonitor() *Monitor { return &Monitor{mounts: map[string]*mountTrack{}} }

// Observe feeds one sample of every mount taken at now.
func (m *Monitor) Observe(samples []MountSample, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := map[string]bool{}
	for _, s := range samples {
		seen[s.MountPoint] = true
		t := m.mounts[s.MountPoint]
		if t == nil {
			m.mounts[s.MountPoint] = &mountTrack{prev: s, prevAt: now, lastOpAt: now, state: StateOK,
				view: MountState{MountPoint: s.MountPoint, Source: s.Device, State: StateUnknown, ObservedAt: now}}
			continue
		}
		t.step(s, now)
	}
	for mp := range m.mounts {
		if !seen[mp] {
			delete(m.mounts, mp)
		}
	}
}

func (t *mountTrack) step(s MountSample, now time.Time) {
	secs := now.Sub(t.prevAt).Seconds()
	dOps, dExec := s.Ops-t.prev.Ops, s.ExecuteMs-t.prev.ExecuteMs
	dRead, dWrite := s.ReadBytes-t.prev.ReadBytes, s.WriteBytes-t.prev.WriteBytes
	t.prev, t.prevAt = s, now
	if secs <= 0 || dOps < 0 || dExec < 0 {
		// A remount resets the counters; start again from this sample.
		return
	}
	t.view.ObservedAt = now
	t.view.ReadBps = float64(max(dRead, 0)) / secs
	t.view.WriteBps = float64(max(dWrite, 0)) / secs
	if dOps == 0 {
		t.view.LatencyMs = 0
		if now.Sub(t.lastOpAt) >= idleDecay {
			t.state, t.up, t.down = StateOK, 0, 0
		}
		t.view.State = t.state
		return
	}
	t.lastOpAt = now
	lat := float64(dExec) / float64(dOps)
	t.view.LatencyMs = lat
	t.state, t.up, t.down = next(t.state, lat, t.up, t.down)
	t.view.State = t.state
}

// next applies the hysteresis: up counts consecutive samples that would move
// the state worse, down counts consecutive samples that would move it better.
func next(cur State, lat float64, up, down int) (State, int, int) {
	target := StateOK
	switch {
	case lat > saturatedEnterMs:
		target = StateSaturated
	case lat > strainedEnterMs:
		target = StateStrained
	}
	if target.rank() > cur.rank() {
		up++
		down = 0
		if up >= confirmSamples {
			return target, 0, 0
		}
		return cur, up, down
	}
	up = 0
	exit := strainedExitMs
	if cur == StateSaturated {
		exit = saturatedExitMs
	}
	if cur != StateOK && lat < exit {
		down++
		if down >= confirmSamples {
			if cur == StateSaturated && lat >= strainedExitMs {
				return StateStrained, 0, 0
			}
			return StateOK, 0, 0
		}
		return cur, up, down
	}
	return cur, up, 0
}

// For returns the state of the mount holding path (longest mount-point
// prefix), and false when path is on no observed NFS mount.
func (m *Monitor) For(path string) (MountState, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *mountTrack
	for mp, t := range m.mounts {
		if within(mp, path) && (best == nil || len(mp) > len(best.view.MountPoint)) {
			best = t
		}
	}
	if best == nil {
		return MountState{}, false
	}
	return best.view, true
}

func within(root, path string) bool {
	root = strings.TrimRight(root, "/")
	return path == root || root == "" || strings.HasPrefix(path, root+"/")
}
