package acquisition

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/app/maintenance"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

func backlogMovies(t *testing.T, db *sqlite.DB, n int) {
	t.Helper()
	for i := range n {
		if _, err := db.CreateMediaItem(context.Background(), domain.MediaItem{
			Kind: domain.KindMovie, Title: fmt.Sprintf("Filler %02d", i), SortTitle: fmt.Sprintf("filler %02d", i),
			Year: 2000, IDs: domain.ExternalIDs{TMDB: int64(9000 + i)}, Monitored: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func searchedIDs(t *testing.T, db *sqlite.DB) map[string]sqlite.LastSearch {
	t.Helper()
	last, err := db.LastSearches(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return last
}

// Every pass searches everything wanted. A cap of 20 used to end it, and with
// a fixed order the same 20 were searched every time.
func TestBacklogSearchesEverythingEveryPass(t *testing.T) {
	svc, db, _ := autoSetup(t, nil, &fakeClient{})
	idx := &recordingIndexer{}
	svc.newIndexer = func(ports.IndexerConfig) ports.Indexer { return idx }
	backlogMovies(t, db, 45)
	for pass := 1; pass <= 2; pass++ {
		svc.InvalidateWanted()
		if err := svc.BacklogSearch(context.Background()); err != nil {
			t.Fatal(err)
		}
		var records int
		if err := db.R.QueryRow(`SELECT count(*) FROM search_records WHERE skipped=''`).Scan(&records); err != nil {
			t.Fatal(err)
		}
		if got := len(searchedIDs(t, db)); got != 46 || records != 46*pass {
			t.Fatalf("pass %d: %d titles searched, %d records; want 46 and %d", pass, got, records, 46*pass)
		}
	}
}

// When the request allowance ends a pass, the titles left out lead the next.
func TestBacklogResumesWhereTheAllowanceRanOut(t *testing.T) {
	svc, db, _ := autoSetup(t, nil, &fakeClient{})
	ctx := context.Background()
	idx := &recordingIndexer{}
	svc.newIndexer = func(ports.IndexerConfig) ports.Indexer { return idx }
	backlogMovies(t, db, 45)
	indexers, err := db.ListIndexers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetDailyRequestCap(ctx, indexers[0].ID, 50); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for pass := 1; seen < 46; pass++ {
		if pass > 30 {
			t.Fatalf("only %d of 46 titles searched after 30 passes", seen)
		}
		svc.InvalidateWanted()
		if err := svc.BacklogSearch(ctx); err != nil {
			t.Fatal(err)
		}
		now := len(searchedIDs(t, db))
		if now == seen {
			t.Fatalf("pass %d reached no new title; stuck at %d", pass, seen)
		}
		if pass == 1 && now >= 46 {
			t.Fatal("the allowance did not bind; the fixture proves nothing")
		}
		seen = now
		// The next pass runs once the allowance has come back.
		if _, err := db.W.Exec(`DELETE FROM indexer_request_usage`); err != nil {
			t.Fatal(err)
		}
	}
	var unasked int
	if err := db.R.QueryRow(`SELECT count(*) FROM search_records WHERE skipped=?`, SkipIndexersUnavailable).Scan(&unasked); err != nil {
		t.Fatal(err)
	}
	if unasked != 0 {
		t.Errorf("%d searches were recorded with nobody asked", unasked)
	}
}

func TestBacklogOrder(t *testing.T) {
	at := func(h int) sqlite.LastSearch {
		x := time.Unix(int64(h)*3600, 0)
		return sqlite.LastSearch{Complete: x, Any: x}
	}
	missing := func(id int64) domain.Wantable { return domain.MovieWantable{Item: id} }
	have := func(id int64) domain.Wantable { return domain.MovieWantable{Item: id, Files: true} }
	wanted := []domain.Wantable{missing(1), missing(2), missing(3), missing(4), have(5), have(6), missing(7)}
	last := map[string]sqlite.LastSearch{}
	for id, l := range map[int64]sqlite.LastSearch{1: at(9), 2: at(3), 4: at(5), 5: at(8), 6: at(2), 7: at(9)} {
		last[string(missing(id).ID())] = l
	}
	// Searched last of all, but one indexer sat it out: still owed its turn.
	last[string(missing(4).ID())] = sqlite.LastSearch{Any: time.Unix(99*3600, 0)}
	var got []int64
	for _, u := range backlogOrder(wanted, map[int64]time.Time{7: {}}, last) {
		got = append(got, u.w.MediaItemID())
	}
	if want := []int64{7, 3, 6, 4, 5, 2, 1}; !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v (watching, missing and upgrades take turns, longest-unsearched first)", got, want)
	}
}

// A completed comparison used to keep its season out of the backlog for a
// week. The weekly episode-by-episode comparison must survive the change.
func TestBacklogComparesASeasonAgainEveryPass(t *testing.T) {
	ctx := context.Background()
	svc, db, itemID, _ := seriesFixture(t)
	jobs := func() (n int, p seasonCheckpoint) {
		t.Helper()
		if err := db.R.QueryRow(`SELECT count(*) FROM jobs WHERE kind=? AND state='queued'`, SeasonSearchJobKind).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			var raw string
			if err := db.R.QueryRow(`SELECT payload FROM jobs WHERE kind=? AND state='queued' ORDER BY id LIMIT 1`, SeasonSearchJobKind).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				t.Fatal(err)
			}
		}
		return n, p
	}
	pass := func() (int, seasonCheckpoint) {
		t.Helper()
		svc.InvalidateWanted()
		if err := svc.BacklogSearch(ctx); err != nil {
			t.Fatal(err)
		}
		return jobs()
	}
	first, p := pass()
	if first == 0 || p.DeepSince.IsZero() || p.Deep {
		t.Fatalf("first pass queued %d seasons, checkpoint %+v", first, p)
	}
	for range first {
		runQueuedSeason(t, svc, db)
	}
	again, q := pass()
	if again != first || q.Deep || !q.DeepSince.Equal(p.DeepSince) {
		t.Fatalf("second pass queued %d of %d seasons, deep %v since %v (was %v)", again, first, q.Deep, q.DeepSince, p.DeepSince)
	}
	for range again {
		runQueuedSeason(t, svc, db)
	}
	if _, err := db.W.Exec(`UPDATE jobs SET payload=json_set(payload,'$.deepSince',?) WHERE kind=? AND state='done'`,
		time.Now().Add(-deepComparisonEvery).UTC().Format(time.RFC3339Nano), SeasonSearchJobKind); err != nil {
		t.Fatal(err)
	}
	if _, r := pass(); !r.Deep || time.Since(r.DeepSince) > time.Hour {
		t.Fatalf("a week on: deep %v since %v, want a deep comparison", r.Deep, r.DeepSince)
	}
	_ = itemID
}

// A pass over a large library must not hold up a deployment.
func TestBacklogStopsForMaintenance(t *testing.T) {
	svc, db, _ := autoSetup(t, nil, &fakeClient{})
	gate := maintenance.New()
	svc.admission = gate
	backlogMovies(t, db, 5)
	svc.InvalidateWanted()
	ctx, release, err := gate.TryEnter(context.Background(), "scheduled task backlog.search")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	gate.Close()
	if err := svc.BacklogSearch(ctx); err != nil {
		t.Fatal(err)
	}
	if got := len(searchedIDs(t, db)); got != 0 {
		t.Fatalf("searched %d titles while draining", got)
	}
}

// The comparison next in line is due as soon as the slot is free.
func TestFinishedSeasonWakesTheNextWaiter(t *testing.T) {
	_, db, _ := autoSetup(t, nil, &fakeClient{})
	ctx := context.Background()
	later := time.Now().Add(time.Minute)
	add := func(key, reason string) {
		t.Helper()
		if _, err := db.EnqueueJob(ctx, domain.Job{Kind: SeasonSearchJobKind, Payload: "{}", DedupeKey: key, Priority: 110, MaxAttempts: 3, RunAfter: later}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.W.Exec(`UPDATE jobs SET last_error=? WHERE dedupe_key=?`, reason, key); err != nil {
			t.Fatal(err)
		}
	}
	add("backoff", "provider search deferred; retry at x")
	add("next", waitingForSlot+"; retry at x")
	add("after", waitingForSlot+"; retry at x")
	now := time.Now()
	if err := db.WakeSeasonWaiter(ctx, SeasonSearchJobKind, waitingForSlot, now); err != nil {
		t.Fatal(err)
	}
	rows, err := db.R.Query(`SELECT dedupe_key FROM jobs WHERE kind=? AND run_after<=?`, SeasonSearchJobKind, now.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var due []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		due = append(due, k)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(due, []string{"next"}) {
		t.Fatalf("due = %v, want only the next waiter", due)
	}
}
