package diskio

import (
	"errors"
	"strings"
	"testing"
	"time"
)

const mountstats = `device rootfs mounted on / with fstype rootfs
device nas:/20T mounted on /mnt/20T with fstype nfs4 statvers=1.1
	opts:	rw,vers=4.2
	per-op statistics
	        NULL: 0 0 0 0 0 0 0 0
	        READ: 100 100 0 12000 4000000 5 900 1000 0
	       WRITE: 50 50 0 6000000 8000 3 400 500 0
	      COMMIT: 1 1 0 1 1 1 1 1 0
device nas:/media\040pool mounted on /mnt/media\040pool with fstype nfs statvers=1.1
	per-op statistics
	        READ: 10 10 0 1 2000 0 0 20 0
device /dev/sda1 mounted on /data with fstype ext4
`

func TestParseMountstatsSumsReadAndWrite(t *testing.T) {
	got, err := ParseMountstats(strings.NewReader(mountstats))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("want the two NFS mounts, got %+v", got)
	}
	a := got[0]
	if a.MountPoint != "/mnt/20T" || a.Ops != 150 || a.ExecuteMs != 1500 || a.ReadBytes != 4000000 || a.WriteBytes != 6000000 {
		t.Fatalf("20T sample wrong: %+v", a)
	}
	if got[1].MountPoint != "/mnt/media pool" {
		t.Fatalf("escaped mount point not decoded: %q", got[1].MountPoint)
	}
}

func feed(m *Monitor, at time.Time, ops, exec int64) {
	m.Observe([]MountSample{{MountPoint: "/mnt/20T", Ops: ops, ExecuteMs: exec}}, at)
}

func TestMonitorNeedsConsecutiveSamplesBothWays(t *testing.T) {
	m := NewMonitor()
	at := time.Unix(1000, 0)
	ops, exec := int64(0), int64(0)
	feed(m, at, ops, exec)
	if s, _ := m.For("/mnt/20T/Show/x.mkv"); s.State != StateUnknown {
		t.Fatalf("one sample is no observation: %v", s.State)
	}
	step := func(perOp int64) State {
		at = at.Add(10 * time.Second)
		ops += 10
		exec += 10 * perOp
		feed(m, at, ops, exec)
		s, _ := m.For("/mnt/20T/Show/x.mkv")
		return s.State
	}
	if step(5) != StateOK {
		t.Fatal("a fast mount is ok")
	}
	// Two slow samples are not yet saturation; the third is.
	first, second := step(400), step(400)
	if first != StateOK || second != StateOK {
		t.Fatal("state moved before three consecutive samples")
	}
	if step(400) != StateSaturated {
		t.Fatal("three slow samples did not saturate")
	}
	// One fast sample in between resets the count down.
	if step(5) != StateSaturated || step(400) != StateSaturated || step(5) != StateSaturated || step(5) != StateSaturated {
		t.Fatal("left saturated without three consecutive fast samples")
	}
	if step(5) != StateOK {
		t.Fatal("three fast samples did not recover")
	}
	// Recovering from saturated to a middling latency lands on strained.
	for range 3 {
		step(400)
	}
	for range 2 {
		step(100)
	}
	if got := step(100); got != StateStrained {
		t.Fatalf("100 ms after saturation: want strained, got %v", got)
	}
	for range 3 {
		if got := step(40); got != StateStrained {
			t.Fatalf("40 ms is above strained's exit, want strained: %v", got)
		}
	}
}

func TestMonitorIdleDecaysToOK(t *testing.T) {
	m := NewMonitor()
	at := time.Unix(1000, 0)
	ops, exec := int64(0), int64(0)
	feed(m, at, ops, exec)
	for range 3 {
		at = at.Add(10 * time.Second)
		ops += 10
		exec += 4000
		feed(m, at, ops, exec)
	}
	if s, _ := m.For("/mnt/20T"); s.State != StateSaturated {
		t.Fatalf("setup: %v", s.State)
	}
	at = at.Add(30 * time.Second)
	feed(m, at, ops, exec)
	if s, _ := m.For("/mnt/20T"); s.State != StateSaturated {
		t.Fatal("a short idle gap must not clear saturation")
	}
	at = at.Add(40 * time.Second)
	feed(m, at, ops, exec)
	if s, _ := m.For("/mnt/20T"); s.State != StateOK {
		t.Fatalf("a mount idle past the decay window is ok, got %v", s.State)
	}
}

func TestOutrankingUsesLocalAndFreshPeerClaimsOnly(t *testing.T) {
	r := NewRegistry()
	now := time.Unix(5000, 0)
	r.now = func() time.Time { return now }
	if _, ok := r.Outranking("dev", ClassOffload); ok {
		t.Fatal("nothing is live")
	}
	release := r.Hold(Claim{DeviceID: "dev", Class: ClassImport, Kind: "import"})
	if c, ok := r.Outranking("dev", ClassOffload); !ok || c.Class != ClassImport {
		t.Fatal("a live import outranks an offload")
	}
	if _, ok := r.Outranking("other", ClassOffload); ok {
		t.Fatal("claims are per device")
	}
	if _, ok := r.Outranking("dev", ClassImport); ok {
		t.Fatal("an equal class does not outrank")
	}
	release()
	release()
	if len(r.Claims()) != 0 {
		t.Fatal("release must remove the claim")
	}
	r.SetPeer("cinema", &Report{Claims: []Claim{{App: "cinema", DeviceID: "dev", Class: ClassPlayback}}}, nil)
	if c, ok := r.Outranking("dev", ClassImport); !ok || c.App != "cinema" {
		t.Fatal("a fresh peer playback outranks an import")
	}
	now = now.Add(PeerTTL + time.Second)
	if _, ok := r.Outranking("dev", ClassOffload); ok {
		t.Fatal("a stale peer report must never make anything wait")
	}
	peers := r.Peers()
	if len(peers) != 1 || peers[0].State != "unknown" || peers[0].Report != nil {
		t.Fatalf("stale peer must read as unknown: %+v", peers)
	}
	r.SetPeer("cinema", nil, errors.New("cinema answered 404"))
	if p := r.Peers()[0]; p.State != "unknown" || p.Error != "cinema answered 404" {
		t.Fatalf("a failed read is unknown with its reason: %+v", p)
	}
	r.RetainPeers(nil)
	if len(r.Peers()) != 0 {
		t.Fatal("unconfigured peers are forgotten")
	}
}

func TestPeerClaimsArePlacedByPathWhenTheirDeviceIsUnknown(t *testing.T) {
	r := NewRegistry()
	r.SetResolver(func(path string) string {
		if strings.HasPrefix(path, "/mnt/20T") {
			return "qnap:usb-20t"
		}
		return ""
	})
	r.SetPeer("cinema", &Report{
		Devices: []Device{{DeviceID: "nas-20t", Stores: []Store{{Path: "/mnt/20T/tv"}}}},
		Claims:  []Claim{{App: "cinema", DeviceID: "nas-20t", Class: ClassPlayback, Kind: "playback"}},
	}, nil)
	if _, ok := r.Outranking("qnap:usb-20t", ClassOffload); !ok {
		t.Fatal("a peer playback on the same share must outrank an offload")
	}
	on := r.PeerClaimsOn(func(id string) bool { return id == "qnap:usb-20t" })
	if len(on["qnap:usb-20t"]) != 1 {
		t.Fatalf("peer claim not placed on the Curator device: %+v", on)
	}
}

// A mount's state carries its export, the id a peer mounting it reports.
func TestMonitorKeepsTheExportSource(t *testing.T) {
	m := NewMonitor()
	m.Observe([]MountSample{{Device: "nas:/20T", MountPoint: "/mnt/20T"}}, time.Unix(1000, 0))
	s, ok := m.For("/mnt/20T/tv")
	if !ok || s.Source != "nas:/20T" {
		t.Fatalf("source = %q (%v)", s.Source, ok)
	}
}

// A mount point ending in an escape (a name ending in a space) still decodes:
// the last octal digit is the string's last byte.
func TestUnescapeMountDecodesATrailingEscape(t *testing.T) {
	for in, want := range map[string]string{
		`/mnt/My\040Media`: "/mnt/My Media",
		`/mnt/media\040`:   "/mnt/media ",
		`/mnt/media\04`:    `/mnt/media\04`,
		`/mnt/a\134b`:      `/mnt/a\b`,
		`/mnt/plain`:       "/mnt/plain",
	} {
		if got := unescapeMount(in); got != want {
			t.Errorf("unescapeMount(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWorsePrefersAnyKnownState(t *testing.T) {
	for _, tc := range []struct{ a, b, want State }{
		{"", StateOK, StateOK},
		{StateUnknown, StateStrained, StateStrained},
		{StateSaturated, "", StateSaturated},
		{StateOK, StateUnknown, StateOK},
		{StateOK, StateSaturated, StateSaturated},
		{StateSaturated, StateStrained, StateSaturated},
		{StateStrained, StateOK, StateStrained},
	} {
		if got := Worse(tc.a, tc.b); got != tc.want {
			t.Errorf("Worse(%q, %q) = %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}
