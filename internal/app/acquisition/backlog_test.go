package acquisition

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/app/maintenance"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/quality"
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

// capIndexer sets a daily request limit on every indexer except one.
func capIndexer(t *testing.T, db *sqlite.DB, except int64, limit int) {
	t.Helper()
	if _, err := db.W.Exec(`UPDATE indexers SET daily_request_cap=? WHERE id!=?`, limit, except); err != nil {
		t.Fatal(err)
	}
}

// drainBacklog runs the movie and book worker until the pass is through (nil)
// or has to wait (its deferral), as the job queue would.
func drainBacklog(ctx context.Context, s *Service) error {
	var id int64
	err := s.db.R.QueryRowContext(ctx, `SELECT id FROM jobs WHERE kind=? AND state='queued'`, BacklogSearchJobKind).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	for {
		job, err := s.db.GetJob(ctx, id)
		if err != nil {
			return err
		}
		err = s.handleBacklogSearch(ctx, job)
		var deferred *sqlite.BudgetDeferred
		if errors.As(err, &deferred) && time.Until(deferred.At) < 5*time.Second {
			continue
		}
		if err == nil {
			err = s.db.CompleteJob(ctx, id)
		}
		return err
	}
}

// runBacklog starts a pass and works through its movies and books.
func runBacklog(ctx context.Context, s *Service) error {
	if err := s.BacklogSearch(ctx); err != nil {
		return err
	}
	return drainBacklog(ctx, s)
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
		if err := runBacklog(context.Background(), svc); err != nil {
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

// The pass waits for the request allowance by itself, reaches every title, and
// a pass started meanwhile gives the titles left out their turn first.
func TestBacklogResumesWhereTheAllowanceRanOut(t *testing.T) {
	svc, db, _ := autoSetup(t, nil, &fakeClient{})
	ctx := context.Background()
	svc.newIndexer = func(ports.IndexerConfig) ports.Indexer { return &recordingIndexer{} }
	backlogMovies(t, db, 45)
	capIndexer(t, db, 0, 50)
	if err := svc.BacklogSearch(ctx); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for round := 1; seen < 46; round++ {
		if round > 30 {
			t.Fatalf("only %d of 46 titles searched after 30 waits", seen)
		}
		err := drainBacklog(ctx, svc)
		now := len(searchedIDs(t, db))
		if now == seen {
			t.Fatalf("round %d reached no new title; stuck at %d (%v)", round, seen, err)
		}
		seen = now
		if seen == 46 {
			break
		}
		var deferred *sqlite.BudgetDeferred
		if !errors.As(err, &deferred) || time.Until(deferred.At) < time.Minute {
			t.Fatalf("round %d with %d searched: %v, want a wait for the allowance", round, seen, err)
		}
		if round == 1 {
			time.Sleep(2 * time.Millisecond) // a later pass, by the millisecond clock
			if err := svc.BacklogSearch(ctx); err != nil {
				t.Fatal(err)
			}
		}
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

// With one indexer failing for good, a pass still waits for the limited one
// instead of writing the remaining titles off as unavailable.
func TestBacklogWaitsForALimitedIndexerBesideABrokenOne(t *testing.T) {
	svc, db, _ := autoSetup(t, nil, &fakeClient{})
	ctx := context.Background()
	backlogMovies(t, db, 45)
	broken, err := db.AddIndexer(ctx, ports.IndexerConfig{Name: "broken", URL: "http://broken.invalid", Protocol: "usenet", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	good, failing := &recordingIndexer{}, &recordingIndexer{fail: errors.New("auth failed")}
	svc.newIndexer = func(cfg ports.IndexerConfig) ports.Indexer {
		if cfg.ID == broken {
			return failing
		}
		return good
	}
	capIndexer(t, db, broken, 50)
	answered := func() (n int) {
		t.Helper()
		if err := db.R.QueryRow(`SELECT count(DISTINCT wantable_id) FROM search_records WHERE skipped=''`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := svc.BacklogSearch(ctx); err != nil {
		t.Fatal(err)
	}
	for wait := 0; ; wait++ {
		err := drainBacklog(ctx, svc)
		if err == nil {
			break
		}
		var deferred *sqlite.BudgetDeferred
		if !errors.As(err, &deferred) || wait > 30 {
			t.Fatalf("after %d waits, %d titles: %v", wait, answered(), err)
		}
		if _, err := db.W.Exec(`DELETE FROM indexer_request_usage`); err != nil {
			t.Fatal(err)
		}
	}
	if n := answered(); n != 46 {
		t.Fatalf("the pass ended with %d of 46 titles answered", n)
	}
}

// A pass started just as the last one ends is not lost, one that is under way
// starts over, and a cancelled search leaves its title due.
func TestBacklogPassIsNeverLost(t *testing.T) {
	svc, db, _ := autoSetup(t, nil, &fakeClient{})
	svc.newIndexer = func(ports.IndexerConfig) ports.Indexer { return &recordingIndexer{} }
	ctx := context.Background()
	if err := svc.BacklogSearch(ctx); err != nil {
		t.Fatal(err)
	}
	job, err := db.ClaimJob(ctx, "backlog-fixture", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	stopped, cancel := context.WithCancel(ctx)
	svc.newIndexer = func(ports.IndexerConfig) ports.Indexer { cancel(); return &recordingIndexer{} }
	var deferred *sqlite.BudgetDeferred
	if err := svc.handleBacklogSearch(stopped, job); !errors.As(err, &deferred) {
		t.Fatalf("cancelled step = %v, want it left due", err)
	}
	if n := len(searchedIDs(t, db)); n != 0 {
		t.Fatal("a cancelled search used up the title's turn")
	}
	svc.newIndexer = func(ports.IndexerConfig) ports.Indexer { return &recordingIndexer{} }
	time.Sleep(2 * time.Millisecond)
	if err := svc.startBacklogPass(ctx); err != nil {
		t.Fatal(err)
	}
	if err := svc.handleBacklogSearch(ctx, job); !errors.As(err, &deferred) {
		t.Fatalf("result = %v, want the pass started meanwhile to go on", err)
	}
	if job, err = db.GetJob(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.handleBacklogSearch(ctx, job); err != nil {
		t.Fatal(err)
	}
	// Ended, but not stored as done yet.
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = db.CompleteJob(ctx, job.ID)
	}()
	if err := svc.startBacklogPass(ctx); err != nil {
		t.Fatal(err)
	}
	var queued int
	if err := db.R.QueryRow(`SELECT count(*) FROM jobs WHERE kind=? AND state='queued' AND id!=?`, BacklogSearchJobKind, job.ID).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 1 {
		t.Fatalf("%d new passes queued, want 1", queued)
	}
}

// "Run now" must not hand the library to the worker kept free for people.
func TestBacklogStartedByAPersonStaysBackgroundWork(t *testing.T) {
	svc, db, _, _ := seriesFixture(t)
	backlogMovies(t, db, 1)
	if err := svc.BacklogSearch(domain.WithInteractiveJob(context.Background())); err != nil {
		t.Fatal(err)
	}
	var n, least int
	if err := db.R.QueryRow(`SELECT count(*), min(priority) FROM jobs WHERE state='queued'`).Scan(&n, &least); err != nil {
		t.Fatal(err)
	}
	if n < 2 || least != 110 {
		t.Fatalf("%d jobs, best priority %d; want a season and the titles at 110", n, least)
	}
}

// A comparison that finished without some indexer is parked up to a day. The
// next pass searches its season all the same.
func TestBacklogBringsForwardAParkedSeason(t *testing.T) {
	ctx := context.Background()
	svc, db, _, _ := seriesFixture(t)
	if err := svc.BacklogSearch(ctx); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-8 * 24 * time.Hour).UTC().Format(time.RFC3339Nano)
	park := func(reason string) {
		t.Helper()
		if _, err := db.W.Exec(`UPDATE jobs SET run_after=?, last_error=?, payload=json_set(payload,'$.deepSince',?) WHERE kind=?`,
			time.Now().Add(20*time.Hour).UnixMilli(), reason+"; retry at x", old, SeasonSearchJobKind); err != nil {
			t.Fatal(err)
		}
	}
	due := func() (n, deep int) {
		t.Helper()
		if err := db.R.QueryRow(`SELECT count(*), COALESCE(sum(json_extract(payload,'$.deep')),0) FROM jobs WHERE kind=? AND run_after<=?`,
			SeasonSearchJobKind, time.Now().UnixMilli()).Scan(&n, &deep); err != nil {
			t.Fatal(err)
		}
		return n, deep
	}
	total, _ := due()
	park("provider search deferred")
	if err := svc.BacklogSearch(ctx); err != nil {
		t.Fatal(err)
	}
	if n, _ := due(); n != 0 {
		t.Fatalf("%d comparisons waiting for an indexer were rushed", n)
	}
	park(waitingForEpoch)
	if err := svc.BacklogSearch(ctx); err != nil {
		t.Fatal(err)
	}
	if n, deep := due(); n != total || deep != total {
		t.Fatalf("%d due and %d deep, want all %d", n, deep, total)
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
		if err := runBacklog(ctx, svc); err != nil {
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

// A deployment stops the pass between two titles; the rest is still queued.
func TestBacklogStopsForMaintenance(t *testing.T) {
	svc, db, _ := autoSetup(t, nil, &fakeClient{})
	gate := maintenance.New()
	svc.admission = gate
	backlogMovies(t, db, 5)
	calls := 0
	svc.newIndexer = func(ports.IndexerConfig) ports.Indexer {
		if calls++; calls == 1 {
			gate.Close()
		}
		return &recordingIndexer{}
	}
	ctx, release, err := gate.TryEnter(context.Background(), "job execution")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := svc.BacklogSearch(ctx); err != nil {
		t.Fatal(err)
	}
	job, err := db.ClaimJob(ctx, "backlog-fixture", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var deferred *sqlite.BudgetDeferred
	if err := svc.handleBacklogSearch(ctx, job); !errors.As(err, &deferred) || time.Until(deferred.At) > 0 {
		t.Fatalf("result = %v, want the pass left due", err)
	}
	if got := len(searchedIDs(t, db)); got != 1 {
		t.Fatalf("searched %d titles, want the one under way when the deployment began", got)
	}
}

// With the slot free, a comparison lets one that has waited longer go first.
func TestSeasonYieldsTheSlotToALongerWaiter(t *testing.T) {
	ctx := context.Background()
	svc, db, _, _ := seriesFixture(t)
	add := func(key string) int64 {
		t.Helper()
		id, err := db.EnqueueJob(ctx, domain.Job{Kind: SeasonSearchJobKind, Payload: "{}", DedupeKey: key, Priority: 110, MaxAttempts: 3, RunAfter: time.Now().Add(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.W.Exec(`UPDATE jobs SET last_error=? WHERE id=?`, waitingForSlot+"; retry at x", id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	longer := add("longer")
	if err := svc.BacklogSearch(ctx); err != nil {
		t.Fatal(err)
	}
	job, err := db.ClaimJob(ctx, "season-fixture", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var deferred *sqlite.BudgetDeferred
	if err := svc.handleSeasonSearch(ctx, job); !errors.As(err, &deferred) || deferred.Reason != waitingForSlot {
		t.Fatalf("result = %v, want it to wait its turn", err)
	}
	woken, err := db.GetJob(ctx, longer)
	if err != nil {
		t.Fatal(err)
	}
	if woken.RunAfter.After(time.Now()) {
		t.Fatal("the longer waiter was not made due")
	}
	// Once it is through, the season goes ahead and wakes whoever is next.
	if err := db.CompleteJob(ctx, longer); err != nil {
		t.Fatal(err)
	}
	next := add("next")
	if err := svc.handleSeasonSearch(ctx, job); err != nil {
		t.Fatal(err)
	}
	if woken, err = db.GetJob(ctx, next); err != nil {
		t.Fatal(err)
	}
	if time.Until(woken.RunAfter) > 2*slotHandover {
		t.Fatalf("the next waiter is due in %v", time.Until(woken.RunAfter))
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

func busyQueue(t *testing.T, db *sqlite.DB, itemID int64, n int) {
	t.Helper()
	for i := range n {
		if _, err := db.InsertDownloadRecord(context.Background(), sqlite.Download{MediaItemID: itemID, CopyID: 99, State: "downloading",
			Protocol: "usenet", ReleaseTitle: fmt.Sprintf("Something.Else.%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
}

// With the download queue full the pass still searches everything missing. The
// upgrades wait, lose nothing by it, and follow once the queue is shorter.
func TestBacklogUpgradesWaitForTheDownloadQueue(t *testing.T) {
	ctx := context.Background()
	svc, db, itemID := autoSetup(t, nil, &fakeClient{})
	svc.newIndexer = func(ports.IndexerConfig) ports.Indexer { return &recordingIndexer{} }
	svc.upgradeQueueLimit = 3
	backlogMovies(t, db, 12)
	if _, err := db.W.Exec(`UPDATE media_items SET path='/library/'||id`); err != nil {
		t.Fatal(err)
	}
	// Five of the thirteen have a copy that could be better.
	var upgrades []int64
	rows, err := db.R.Query(`SELECT id FROM media_items WHERE id!=? ORDER BY id LIMIT 5`, itemID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		upgrades = append(upgrades, id)
	}
	_ = rows.Close()
	for _, id := range upgrades {
		fid, err := db.UpsertFile(ctx, id, 0, fmt.Sprintf("/library/%d/old.mkv", id), 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SetFileQualityFrom(ctx, fid, quality.Quality{Source: quality.SourceWEBDL, Resolution: 480}, mediainfo.ProvenanceProbe, mediainfo.ConfidenceHigh); err != nil {
			t.Fatal(err)
		}
	}
	busyQueue(t, db, itemID, 3)
	svc.InvalidateWanted()
	err = runBacklog(ctx, svc)
	var deferred *sqlite.BudgetDeferred
	if !errors.As(err, &deferred) || !strings.Contains(deferred.Reason, waitingForDownloads) || time.Until(deferred.At) < time.Minute {
		t.Fatalf("the pass did not wait for the queue: %v", err)
	}
	if got := len(searchedIDs(t, db)); got != 8 {
		t.Fatalf("%d titles searched with the queue full, want the 8 missing ones", got)
	}
	if _, err := db.W.Exec(`UPDATE downloads SET state='failed' WHERE id=(SELECT min(id) FROM downloads)`); err != nil {
		t.Fatal(err)
	}
	if err := drainBacklog(ctx, svc); err != nil {
		t.Fatal(err)
	}
	if got := len(searchedIDs(t, db)); got != 13 {
		t.Fatalf("%d titles searched once the queue was shorter, want all 13", got)
	}
	// A full queue with no upgrade to wait for does not keep the pass open.
	if _, err := db.W.Exec(`DELETE FROM media_files`); err != nil {
		t.Fatal(err)
	}
	busyQueue(t, db, itemID, 3)
	svc.InvalidateWanted()
	if err := runBacklog(ctx, svc); err != nil {
		t.Fatalf("a pass with nothing to hold back did not end: %v", err)
	}
}

// A queued season of upgrades waits without taking the slot other seasons
// need; one with an episode missing, or a person's, does not wait.
func TestBacklogSeasonOfUpgradesWaitsForTheDownloadQueue(t *testing.T) {
	for _, tc := range []struct {
		name            string
		missing, manual bool
		waits           bool
	}{{name: "all on disk", waits: true}, {name: "one missing", missing: true}, {name: "asked for", manual: true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, db, itemID, idx := seriesFixture(t)
			svc.upgradeQueueLimit = 1
			rows, err := db.R.Query(`SELECT id FROM episodes WHERE media_item_id=? AND season_number=1 ORDER BY id`, itemID)
			if err != nil {
				t.Fatal(err)
			}
			var eps []int64
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				eps = append(eps, id)
			}
			_ = rows.Close()
			if tc.missing {
				eps = eps[1:]
			}
			for _, ep := range eps {
				fid, err := db.UpsertFile(ctx, itemID, 0, fmt.Sprintf("/library/e%d.mkv", ep), 1)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.ReplaceFileEpisodeLinks(ctx, fid, []int64{ep}); err != nil {
					t.Fatal(err)
				}
				if err := db.SetFileQualityFrom(ctx, fid, quality.Quality{Source: quality.SourceWEBDL, Resolution: 480}, mediainfo.ProvenanceProbe, mediainfo.ConfidenceHigh); err != nil {
					t.Fatal(err)
				}
			}
			svc.InvalidateWanted()
			if err := svc.BacklogSearch(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.manual {
				if err := svc.enqueueSeason(WithManualSearch(ctx), itemID, 0, 1, "manual", false); err != nil {
					t.Fatal(err)
				}
			}
			busyQueue(t, db, itemID, 1)
			var id int64
			if err := db.R.QueryRow(`SELECT id FROM jobs WHERE kind=? AND json_extract(payload,'$.season')=1`, SeasonSearchJobKind).Scan(&id); err != nil {
				t.Fatal(err)
			}
			if _, err := db.W.Exec(`DELETE FROM jobs WHERE kind=? AND id!=?`, SeasonSearchJobKind, id); err != nil {
				t.Fatal(err)
			}
			job, err := db.ClaimJob(ctx, "test", nil, time.Hour)
			if err != nil || job.ID != id {
				t.Fatalf("claimed %d, want %d (%v)", job.ID, id, err)
			}
			err = svc.handleSeasonSearch(ctx, job)
			var deferred *sqlite.BudgetDeferred
			waited := errors.As(err, &deferred) && deferred.Reason == waitingForDownloads
			if waited != tc.waits {
				t.Fatalf("waited=%v (%v), want %v", waited, err, tc.waits)
			}
			if asked := len(idx.queries) > 0; asked == tc.waits {
				t.Fatalf("indexer asked=%v, want %v", asked, !tc.waits)
			}
		})
	}
}

func TestUpgradeQueueLimit(t *testing.T) {
	for raw, want := range map[string]int{"": 10, " 25 ": 25, "0": 0, "-1": 10, "many": 10} {
		if got := upgradeQueueLimit(raw); got != want {
			t.Errorf("upgradeQueueLimit(%q) = %d, want %d", raw, got, want)
		}
	}
	svc, db, itemID := setup(t, nil, &fakeClient{})
	busyQueue(t, db, itemID, 30)
	if wait, err := svc.upgradesMustWait(context.Background()); !wait || err != nil {
		t.Fatalf("30 downloads and no wait: %v %v", wait, err)
	}
	// Imports waiting for a person would hold upgrades until somebody came.
	if _, err := db.W.Exec(`UPDATE downloads SET state='awaiting_import'`); err != nil {
		t.Fatal(err)
	}
	if wait, err := svc.upgradesMustWait(context.Background()); wait || err != nil {
		t.Fatalf("waited for imports only a person can start: %v %v", wait, err)
	}
	if _, err := db.W.Exec(`UPDATE downloads SET state='downloading'`); err != nil {
		t.Fatal(err)
	}
	svc.upgradeQueueLimit = 0
	if wait, err := svc.upgradesMustWait(context.Background()); wait || err != nil {
		t.Fatalf("no limit still waits: %v %v", wait, err)
	}
}
