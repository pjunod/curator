package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/infra/sqlite/sqlitetest"
)

func watchServer(t *testing.T) (*Server, *sqlite.DB) {
	t.Helper()
	db, err := sqlite.Open(sqlitetest.Dir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return &Server{deps: Deps{Store: db, Log: slog.New(slog.DiscardHandler)}}, db
}

func postWatched(t *testing.T, srv *Server, body map[string]any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", "/api/v1/webhooks/plurx", bytes.NewReader(raw))
	rr := httptest.NewRecorder()
	srv.PlurxWebhook(rr, req)
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out
}

func TestAWatchedNotificationIsMatchedByIDAndRecorded(t *testing.T) {
	srv, db := watchServer(t)
	ctx := t.Context()
	item, err := db.CreateMediaItem(ctx, domain.MediaItem{
		Kind: domain.KindSeries, Title: "Severance", Year: 2022, Monitored: true,
		IDs: domain.ExternalIDs{TMDB: 95396},
	})
	if err != nil {
		t.Fatal(err)
	}

	code, out := postWatched(t, srv, map[string]any{
		"event": "watched", "kind": "episode", "tmdb": 95396,
		"season": 1, "episode": 3, "watched_at": time.Now().Unix(), "user": "paul",
	})
	if code != http.StatusOK {
		t.Fatalf("status = %d: %v", code, out)
	}
	if out["matched"] != true {
		t.Fatalf("matched = %v, want true: %v", out["matched"], out)
	}

	rows, err := db.ListPlurxWatched(ctx, item, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("recorded %d rows", len(rows))
	}
	if rows[0].Username != "paul" || rows[0].Season != 1 || rows[0].Episode != 3 {
		t.Errorf("row = %+v", rows[0])
	}
}

// A notification for something Monarr does not manage is not a failure. It
// must not 404 either: plurx retries failures, and there is nothing to retry
// about a film Monarr was never asked to look after.
func TestAnUnknownItemIsAcceptedAndIgnored(t *testing.T) {
	srv, _ := watchServer(t)
	code, out := postWatched(t, srv, map[string]any{
		"event": "watched", "kind": "movie", "tmdb": 999999,
		"watched_at": time.Now().Unix(), "user": "paul",
	})
	if code != http.StatusOK {
		t.Fatalf("status = %d — an unknown item must not read as a delivery failure: %v", code, out)
	}
	if out["matched"] != false {
		t.Errorf("matched = %v, want false", out["matched"])
	}
}

// Matching on a title is the mistake this whole integration removes. Refused
// outright rather than falling back to one.
func TestAPayloadWithNoIDsIsRefused(t *testing.T) {
	srv, _ := watchServer(t)
	code, _ := postWatched(t, srv, map[string]any{
		"event": "watched", "kind": "movie", "watched_at": time.Now().Unix(),
	})
	if code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", code)
	}
}

// Watching something twice is one fact with a newer date, not two rows —
// which also bounds the table by library size rather than by how much
// television gets watched.
func TestRewatchingReplacesRatherThanAccumulates(t *testing.T) {
	srv, db := watchServer(t)
	ctx := t.Context()
	item, err := db.CreateMediaItem(ctx, domain.MediaItem{
		Kind: domain.KindMovie, Title: "Heat", Year: 1995, Monitored: true,
		IDs: domain.ExternalIDs{TMDB: 949},
	})
	if err != nil {
		t.Fatal(err)
	}
	first := time.Now().Add(-48 * time.Hour).Unix()
	for _, at := range []int64{first, time.Now().Unix()} {
		if code, out := postWatched(t, srv, map[string]any{
			"event": "watched", "kind": "movie", "tmdb": 949,
			"watched_at": at, "user": "paul",
		}); code != http.StatusOK {
			t.Fatalf("status = %d: %v", code, out)
		}
	}
	rows, err := db.ListPlurxWatched(ctx, item, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1 (same person, same item)", len(rows))
	}
	if rows[0].WatchedAt.Unix() == first {
		t.Error("the newer watch did not replace the older one")
	}

	// Two people watching the same film IS two facts.
	postWatched(t, srv, map[string]any{
		"event": "watched", "kind": "movie", "tmdb": 949,
		"watched_at": time.Now().Unix(), "user": "someone-else",
	})
	rows, _ = db.ListPlurxWatched(ctx, item, 10)
	if len(rows) != 2 {
		t.Errorf("rows = %d, want 2 — per-user is the point of the decision", len(rows))
	}
}

// The signal has to reach the thing it was collected for.
func TestActivelyWatchedReportsWhatWasWatchedInTheWindow(t *testing.T) {
	srv, db := watchServer(t)
	ctx := t.Context()
	recent, err := db.CreateMediaItem(ctx, domain.MediaItem{
		Kind: domain.KindMovie, Title: "Heat", Year: 1995, IDs: domain.ExternalIDs{TMDB: 949},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateMediaItem(ctx, domain.MediaItem{
		Kind: domain.KindMovie, Title: "Alien", Year: 1979, IDs: domain.ExternalIDs{TMDB: 348},
	}); err != nil {
		t.Fatal(err)
	}
	postWatched(t, srv, map[string]any{
		"event": "watched", "kind": "movie", "tmdb": 949,
		"watched_at": time.Now().Unix(), "user": "paul",
	})
	postWatched(t, srv, map[string]any{
		"event": "watched", "kind": "movie", "tmdb": 348,
		"watched_at": time.Now().Add(-90 * 24 * time.Hour).Unix(), "user": "paul",
	})

	active, err := db.ActivelyWatched(ctx, time.Now().Add(-30*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := active[recent]; !ok {
		t.Error("something watched today is not counted as active")
	}
	if len(active) != 1 {
		t.Errorf("active = %v — a film watched three months ago is not what somebody is following", active)
	}
}

func connectCinema(t *testing.T, db *sqlite.DB, issuer string) {
	t.Helper()
	if _, err := db.W.ExecContext(t.Context(), `INSERT INTO cinema_connection(id,base_url,issuer,client_id,client_secret,redirect) VALUES(1,'http://cinema','`+issuer+`','c','secret','http://curator/cb')`); err != nil {
		t.Fatal(err)
	}
}

func identityEvent(event string, episode int, seq int64) map[string]any {
	return map[string]any{
		"event": event, "kind": "episode", "tmdb": 95396, "season": 1, "episode": episode,
		"at": time.Now().Unix(), "seq": seq, "user": "paul", "user_id": "9c1e0000-0000-4000-8000-000000000001",
		"issuer": "4f0a0000-0000-4000-8000-000000000001", "source": "playback",
	}
}

// Contract §4.8: people are keyed by (issuer, user_id), the issuer must be
// the connected Cinema, and a stale seq is dropped with applied:false.
func TestIdentityWatchEventsAreBoundToTheConnectedCinema(t *testing.T) {
	srv, db := watchServer(t)
	ctx := t.Context()
	item, err := db.CreateMediaItem(ctx, domain.MediaItem{
		Kind: domain.KindSeries, Title: "Severance", Year: 2022, Monitored: true,
		IDs: domain.ExternalIDs{TMDB: 95396},
	})
	if err != nil {
		t.Fatal(err)
	}
	connectCinema(t, db, "4f0a0000-0000-4000-8000-000000000001")

	if code, out := postWatched(t, srv, identityEvent("watched", 1, 10)); code != 200 || out["applied"] != true {
		t.Fatalf("watched: %d %v", code, out)
	}
	if code, out := postWatched(t, srv, identityEvent("started", 2, 11)); code != 200 || out["applied"] != true {
		t.Fatalf("started: %d %v", code, out)
	}
	if code, out := postWatched(t, srv, identityEvent("unwatched", 1, 10)); code != 200 || out["applied"] != false || out["matched"] != true {
		t.Fatalf("stale seq: %d %v", code, out)
	}
	rows, err := db.ListPlurxWatched(ctx, item, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || !rows[0].Identified() || rows[0].Episode != 1 || rows[0].Source != "playback" {
		t.Fatalf("watches = %+v", rows)
	}

	// Another issuer's watch is not refused (Cinema would drop it for good):
	// it is kept by username and never names an identity.
	other := identityEvent("watched", 3, 12)
	other["issuer"] = "aaaa0000-0000-4000-8000-000000000001"
	if code, out := postWatched(t, srv, other); code != 200 || out["applied"] != true {
		t.Fatalf("foreign issuer: %d %v", code, out)
	}
	rows, err = db.ListPlurxWatched(ctx, item, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Episode == 3 && r.Identified() {
			t.Fatalf("a foreign issuer's identity was recorded: %+v", r)
		}
	}
}

// With no Cinema connection there is nothing to bind the issuer to: the
// event is kept by username, as an old Cinema's would be.
func TestAnUnverifiableIdentityIsKeptByUsername(t *testing.T) {
	srv, db := watchServer(t)
	ctx := t.Context()
	item, err := db.CreateMediaItem(ctx, domain.MediaItem{
		Kind: domain.KindSeries, Title: "Severance", Year: 2022, Monitored: true,
		IDs: domain.ExternalIDs{TMDB: 95396},
	})
	if err != nil {
		t.Fatal(err)
	}
	if code, out := postWatched(t, srv, identityEvent("watched", 1, 10)); code != 200 || out["applied"] != true {
		t.Fatalf("watched: %d %v", code, out)
	}
	rows, err := db.ListPlurxWatched(ctx, item, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Identified() || rows[0].Username != "paul" {
		t.Fatalf("watches = %+v", rows)
	}
}

// Events this build does not store stay 200 matched:false with no `state`,
// which is how Cinema detects a Curator without binge plans.
func TestBingeEventsAreAcceptedAndDroppedByThisBuild(t *testing.T) {
	srv, _ := watchServer(t)
	code, out := postWatched(t, srv, map[string]any{"event": "binge_status", "kind": "show", "tmdb": 1})
	if code != 200 || out["matched"] != false || out["state"] != nil {
		t.Fatalf("%d %v", code, out)
	}
}
