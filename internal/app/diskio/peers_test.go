package diskio

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// pollOnce runs PollPeers for exactly its first, immediate poll: the list
// cancels the context, so the loop returns without waiting on the ticker.
func pollOnce(t *testing.T, r *Registry, sources []PeerSource) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.PollPeers(ctx, func(context.Context) []PeerSource {
		cancel()
		return sources
	}, time.Hour)
}

func TestPollPeersRecordsReportsFailuresAndAgesThemOut(t *testing.T) {
	r := NewRegistry()
	now := time.Unix(10_000, 0)
	r.now = func() time.Time { return now }
	report := `{"app":"cinema","generated_at":"2026-12-08T10:00:00Z","devices":[],
		"claims":[{"device_id":"dev","class":"playback","kind":"playback"},{"app":"other","device_id":"dev","class":"scan","kind":"scan"}]}`
	pollOnce(t, r, []PeerSource{
		{Name: "cinema", Fetch: func(context.Context) ([]byte, error) { return []byte(report), nil }},
		{Name: "down", Fetch: func(context.Context) ([]byte, error) { return nil, errors.New("connection refused") }},
		{Name: "garbled", Fetch: func(context.Context) ([]byte, error) { return []byte("<html>"), nil }},
	})

	peers := r.Peers()
	if len(peers) != 3 {
		t.Fatalf("want three peers, got %+v", peers)
	}
	byName := map[string]Peer{}
	for _, p := range peers {
		byName[p.Name] = p
	}
	ok := byName["cinema"]
	if ok.State != "ok" || ok.Report == nil || ok.Error != "" || !ok.FetchedAt.Equal(now) {
		t.Fatalf("a readable report is ok: %+v", ok)
	}
	if got := ok.Report.Claims; len(got) != 2 || got[0].App != "cinema" || got[1].App != "other" {
		t.Fatalf("claims without an app take the report's app, others keep theirs: %+v", got)
	}
	if c, found := r.Outranking("dev", ClassOffload); !found || c.Class != ClassPlayback || c.App != "cinema" {
		t.Fatalf("the fresh peer playback outranks an offload: %+v %v", c, found)
	}
	if down := byName["down"]; down.State != "unknown" || down.Report != nil || down.Error != "connection refused" {
		t.Fatalf("a failed read is unknown with its reason: %+v", down)
	}
	if g := byName["garbled"]; g.State != "unknown" || !strings.Contains(g.Error, "unreadable disk report") {
		t.Fatalf("an unparseable report is unknown with its reason: %+v", g)
	}

	// Past PeerTTL the report is no longer believed: unknown, withheld, and
	// it no longer makes anything wait.
	now = now.Add(PeerTTL + time.Second)
	for _, p := range r.Peers() {
		if p.Name != "cinema" {
			continue
		}
		if p.State != "unknown" || p.Report != nil || !strings.Contains(p.Error, "no report in the last 60 s") {
			t.Fatalf("a stale peer reads as unknown with a reason: %+v", p)
		}
	}
	if _, found := r.Outranking("dev", ClassOffload); found {
		t.Fatal("a stale peer claim must not outrank anything")
	}

	// A later poll that no longer lists a peer forgets it.
	pollOnce(t, r, []PeerSource{
		{Name: "cinema", Fetch: func(context.Context) ([]byte, error) { return []byte(report), nil }},
	})
	peers = r.Peers()
	if len(peers) != 1 || peers[0].Name != "cinema" || peers[0].State != "ok" {
		t.Fatalf("only the configured peer remains, fresh again: %+v", peers)
	}
}

// Cinema's report as it ships (claude/hdr10plus-scan-progress): export ids,
// RFC 3339 times, a null bytes_est and fields Curator does not use. A claim
// is believed for as long as the report is fresh, however long ago its work
// started.
func TestPollPeersReadsCinemasShape(t *testing.T) {
	r := NewRegistry()
	now := time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	report := `{"app":"cinema","generated_at":"2026-12-08T16:59:58Z","ttl_s":60,
		"devices":[{"device_id":"nas:/20T","label":"20T","kind":"nfs","state":"saturated",
			"stores":[{"path":"/mnt/20T","state":"saturated","node":"nuc3","latency_ms":310.5,"read_bps":1200000,"write_bps":0}]}],
		"claims":[
			{"app":"cinema","device_id":"nas:/20T","class":"scan","kind":"hdr10plus_generation","bytes_est":null,"started":"2026-12-08T16:10:00Z","ttl":60,"node":"nuc3","title":"Dune (2021)"},
			{"app":"cinema","device_id":"nas:/20T","class":"playback","kind":"stream","bytes_est":null,"started":"2026-12-08T16:30:00Z","ttl":60,"title":"Breaking Bad S03E07"}]}`
	pollOnce(t, r, []PeerSource{{Name: "Cinema", Fetch: func(context.Context) ([]byte, error) { return []byte(report), nil }}})

	peers := r.Peers()
	if len(peers) != 1 || peers[0].State != "ok" || peers[0].Report == nil {
		t.Fatalf("peer: %+v", peers)
	}
	c := peers[0].Report.Claims[0]
	if c.DeviceID != "nas:/20T" || c.Class != ClassScan || c.BytesEst != 0 || !c.Started.Equal(time.Date(2026, 12, 8, 16, 10, 0, 0, time.UTC)) {
		t.Fatalf("scan claim: %+v", c)
	}
	// The playback outranks an offload on the export; the scan alone would not.
	got, ok := r.Outranking("nas:/20T", ClassOffload)
	if !ok || got.Class != ClassPlayback {
		t.Fatalf("outranking = %+v, %v", got, ok)
	}
	if _, ok := r.Outranking("nas:/20T", ClassImport); !ok {
		t.Fatal("playback outranks an import")
	}
	if _, ok := r.Outranking("nas:/8T", ClassOffload); ok {
		t.Fatal("another device is not held")
	}
}
