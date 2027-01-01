package acquisition

import (
	"context"
	"errors"
	"fmt"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/quality"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

type wantedDBQueue struct{ db *sqlite.DB }

func (q wantedDBQueue) Enqueue(ctx context.Context, job domain.Job) (int64, error) {
	return q.db.EnqueueJob(ctx, job)
}

func TestWantedSearchEmptyScopeCompletesAndNoIndexersStayAnExplicitError(t *testing.T) {
	t.Run("empty reason", func(t *testing.T) {
		svc, db, _ := autoSetup(t, nil, &fakeClient{})
		svc.WithWantedSearchQueue(wantedDBQueue{db: db})
		run, err := svc.StartWantedSearch(context.Background(), WantedSearchRequest{
			Scope: "reason", Reason: WantedUpgrade,
		})
		if err != nil {
			t.Fatal(err)
		}
		if run.Status != "completed" || run.Selected != 0 || run.Processed != 0 {
			t.Fatalf("empty run = %+v", run)
		}
	})

	t.Run("no indexers", func(t *testing.T) {
		svc, db, _ := autoSetup(t, nil, &fakeClient{})
		indexers, _ := db.ListIndexers(context.Background())
		for _, indexer := range indexers {
			if err := db.DeleteIndexer(context.Background(), indexer.ID); err != nil {
				t.Fatal(err)
			}
		}
		svc.WithWantedSearchQueue(wantedDBQueue{db: db})
		if _, err := svc.StartWantedSearch(context.Background(), WantedSearchRequest{Scope: "all"}); !errors.Is(err, ErrNoIndexers) {
			t.Fatalf("StartWantedSearch = %v, want ErrNoIndexers", err)
		}
	})
}

func TestWantedSearchRunDrainsEveryTargetOneJobAtATime(t *testing.T) {
	svc, db, _ := autoSetup(t, nil, &fakeClient{})
	ctx := context.Background()
	for i := 0; i < 25; i++ {
		if _, err := db.CreateMediaItem(ctx, domain.MediaItem{
			Kind: domain.KindMovie, Title: fmt.Sprintf("Wanted %02d", i),
			SortTitle: fmt.Sprintf("wanted %02d", i), Year: 2000 + i,
			IDs: domain.ExternalIDs{TMDB: int64(8000 + i)}, Monitored: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	svc.WithWantedSearchQueue(wantedDBQueue{db: db})
	delay := 0
	run, err := svc.StartWantedSearch(ctx, WantedSearchRequest{Scope: "all", TargetDelay: &delay})
	if err != nil {
		t.Fatal(err)
	}
	if run.Selected <= 25 {
		t.Fatalf("selected = %d, want the 25 added and the fixture's own", run.Selected)
	}

	jobsRun := 0
	for {
		run, err = svc.WantedSearch(ctx, run.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status == "completed" {
			break
		}
		job, err := db.ClaimJob(ctx, "test", nil, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if job.Priority != domain.JobPriorityInteractive+1 {
			t.Fatalf("wanted continuation lost bulk priority: %+v", job)
		}
		if err := svc.handleWantedSearchChunk(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err := db.CompleteJob(ctx, job.ID); err != nil {
			t.Fatal(err)
		}
		jobsRun++
		if err := svc.ReconcileWantedSearches(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if jobsRun != run.Selected || run.Processed != run.Selected || run.Searched != run.Selected {
		t.Fatalf("run = %+v jobs = %d; want exactly one job per target", run, jobsRun)
	}
}

func TestOverlappingWantedRunsShareGrabAuthorityAndKeepIndependentResults(t *testing.T) {
	client := &fakeClient{}
	svc, db, itemID := autoSetup(t, []ports.Release{rel("Test.Movie.2024.1080p.WEB-DL.x264-GRP", 50)}, client)
	svc.WithWantedSearchQueue(wantedDBQueue{db: db})
	ctx := t.Context()

	bulk, err := svc.StartWantedSearch(ctx, WantedSearchRequest{Scope: "all"})
	if err != nil {
		t.Fatal(err)
	}
	direct, err := svc.StartWantedSearch(ctx, WantedSearchRequest{Scope: "group", MediaItemID: itemID})
	if err != nil {
		t.Fatal(err)
	}
	directJob, err := db.ClaimInteractiveJob(ctx, "direct", nil, time.Minute)
	if err != nil || directJob.DedupeKey != "wanted.search:"+direct.RunID {
		t.Fatalf("reserved worker claimed %+v, %v; want direct request", directJob, err)
	}
	bulkJob, err := db.ClaimJob(ctx, "general", nil, time.Minute)
	if err != nil || bulkJob.DedupeKey != "wanted.search:"+bulk.RunID {
		t.Fatalf("general worker claimed %+v, %v; want bulk request", bulkJob, err)
	}

	start := make(chan struct{})
	finished := make(chan error, 2)
	for _, job := range []domain.Job{directJob, bulkJob} {
		go func() {
			<-start
			finished <- svc.handleWantedSearchChunk(ctx, job)
		}()
	}
	close(start)
	for range 2 {
		if err = <-finished; err != nil {
			t.Error(err)
		}
	}
	if len(client.added) != 1 {
		t.Fatalf("overlapping runs admitted %d grabs, want one", len(client.added))
	}
	grabbed := 0
	for _, id := range []string{direct.RunID, bulk.RunID} {
		rows, err := svc.WantedSearchResults(ctx, id, 10, 0)
		if err != nil || len(rows) != 1 {
			t.Fatalf("run %s results = %+v, %v; want independent outcome", id, rows, err)
		}
		if rows[0].Grabbed != "" {
			grabbed++
		}
	}
	if grabbed != 1 {
		t.Fatalf("run outcomes report %d grabs, want one", grabbed)
	}
}

func TestWantedSearchQueuedCancellationCompletesWithoutStarting(t *testing.T) {
	svc, db, _ := autoSetup(t, nil, &fakeClient{})
	svc.WithWantedSearchQueue(wantedDBQueue{db: db})
	ctx := context.Background()
	run, err := svc.StartWantedSearch(ctx, WantedSearchRequest{Scope: "all"})
	if err != nil {
		t.Fatal(err)
	}
	run, err = svc.CancelWantedSearch(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "cancelled" || !run.StartedAt.IsZero() || run.Processed != run.Selected || run.Skipped != run.Selected {
		t.Fatalf("cancelled run = %+v", run)
	}
}

func wantedRunAfterFirstChunk(t *testing.T) (*Service, *sqlite.DB, sqlite.WantedSearchRun) {
	t.Helper()
	svc, db, _ := autoSetup(t, nil, &fakeClient{})
	ctx := context.Background()
	if _, err := db.CreateMediaItem(ctx, domain.MediaItem{
		Kind: domain.KindMovie, Title: "Second Movie", SortTitle: "second movie",
		Year: 2025, IDs: domain.ExternalIDs{TMDB: 987654}, Monitored: true, Path: t.TempDir(),
	}); err != nil {
		t.Fatal(err)
	}
	svc.WithWantedSearchQueue(wantedDBQueue{db: db})
	delay := 0
	run, err := svc.StartWantedSearch(ctx, WantedSearchRequest{Scope: "all", TargetDelay: &delay})
	if err != nil {
		t.Fatal(err)
	}
	job, err := db.ClaimJob(ctx, "test", nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.handleWantedSearchChunk(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteJob(ctx, job.ID); err != nil {
		t.Fatal(err)
	}
	stored, err := db.GetWantedSearch(ctx, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Cursor != 1 || stored.Selected != 2 {
		t.Fatalf("fixture run = %+v, want first of two targets committed", stored)
	}
	return svc, db, stored
}

func enqueueUnlinkedWantedChunk(t *testing.T, db *sqlite.DB, run sqlite.WantedSearchRun) int64 {
	t.Helper()
	id, err := db.EnqueueJob(context.Background(), domain.Job{
		Kind:     WantedSearchJobKind,
		Payload:  fmt.Sprintf(`{"runId":%q,"ordinal":%d}`, run.RunID, run.Cursor),
		Priority: 100, DedupeKey: "wanted.search:" + run.RunID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestWantedSearchRecoveryAdoptsAQueuedJobFromTheEnqueueLinkCrashWindow(t *testing.T) {
	svc, db, run := wantedRunAfterFirstChunk(t)
	orphanID := enqueueUnlinkedWantedChunk(t, db, run)
	if err := svc.ReconcileWantedSearches(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetWantedSearch(context.Background(), run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if got.JobID != orphanID || got.Cursor != run.Cursor {
		t.Fatalf("recovered run = %+v, want job %d at cursor %d", got, orphanID, run.Cursor)
	}
}

func TestWantedSearchCancellationWaitsForAnUnlinkedLeasedJob(t *testing.T) {
	svc, db, run := wantedRunAfterFirstChunk(t)
	orphanID := enqueueUnlinkedWantedChunk(t, db, run)
	job, err := db.ClaimJob(context.Background(), "test", nil, time.Minute)
	if err != nil || job.ID != orphanID {
		t.Fatalf("claim = %+v, %v; want orphan %d", job, err, orphanID)
	}
	if _, err := db.RequestWantedSearchCancel(context.Background(), run.RunID); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileWantedSearches(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetWantedSearch(context.Background(), run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status == "cancelled" {
		t.Fatal("run terminalised while its unlinked chunk was still leased")
	}
	if err := db.CompleteJob(context.Background(), orphanID); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileWantedSearches(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err = db.GetWantedSearch(context.Background(), run.RunID)
	if err != nil || got.Status != "cancelled" {
		t.Fatalf("drained cancellation = %+v, %v", got, err)
	}
}

func TestWantedSearchRecoveryInterruptsOnAnUnlinkedFailedJob(t *testing.T) {
	svc, db, run := wantedRunAfterFirstChunk(t)
	orphanID := enqueueUnlinkedWantedChunk(t, db, run)
	job, err := db.ClaimJob(context.Background(), "test", nil, time.Minute)
	if err != nil || job.ID != orphanID {
		t.Fatalf("claim = %+v, %v; want orphan %d", job, err, orphanID)
	}
	if err := db.FailJob(context.Background(), orphanID, "worker exhausted retries"); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileWantedSearches(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetWantedSearch(context.Background(), run.RunID)
	if err != nil || got.Status != "interrupted" || got.Error != "worker exhausted retries" {
		t.Fatalf("failed orphan reconciliation = %+v, %v", got, err)
	}
}

// Searching everything is the backlog pass on demand: with the download queue
// full it still searches what is missing, then says it waits with the upgrades.
// The same upgrade asked for by itself goes ahead.
func TestWantedSearchAllHoldsUpgradesForTheDownloadQueue(t *testing.T) {
	svc, db, itemID := autoSetup(t, nil, &fakeClient{})
	ctx := context.Background()
	svc.upgradeQueueLimit = 1
	var ids []int64
	for i := range 4 {
		id, err := db.CreateMediaItem(ctx, domain.MediaItem{Kind: domain.KindMovie, Title: fmt.Sprintf("A Wanted %02d", i),
			SortTitle: fmt.Sprintf("a wanted %02d", i), Year: 2000 + i, IDs: domain.ExternalIDs{TMDB: int64(8000 + i)}, Monitored: true})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	for _, id := range ids[:2] { // listed first, yet only upgrades
		fid, err := db.UpsertFile(ctx, id, 0, fmt.Sprintf("/library/%d/old.mkv", id), 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SetFileQualityFrom(ctx, fid, quality.Quality{Source: quality.SourceWEBDL, Resolution: 480}, mediainfo.ProvenanceProbe, mediainfo.ConfidenceHigh); err != nil {
			t.Fatal(err)
		}
	}
	busyQueue(t, db, itemID, 1)
	svc.WithWantedSearchQueue(wantedDBQueue{db: db})
	delay := 0
	run, err := svc.StartWantedSearch(ctx, WantedSearchRequest{Scope: "all", TargetDelay: &delay})
	if err != nil {
		t.Fatal(err)
	}
	step := func() error {
		t.Helper()
		if err := svc.ReconcileWantedSearches(ctx); err != nil {
			t.Fatal(err)
		}
		job, err := db.FindNewestJobByDedupe(ctx, "wanted.search:"+run.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.handleWantedSearchChunk(ctx, job); err != nil {
			return err
		}
		if err := db.CompleteJob(ctx, job.ID); err != nil {
			t.Fatal(err)
		}
		return svc.ReconcileWantedSearches(ctx)
	}
	for range run.Selected - 2 {
		if err := step(); err != nil {
			t.Fatalf("a missing title waited: %v", err)
		}
	}
	var deferred *sqlite.BudgetDeferred
	if err := step(); !errors.As(err, &deferred) {
		t.Fatalf("the upgrades did not wait: %v", err)
	}
	if run, err = svc.WantedSearch(ctx, run.RunID); err != nil || run.Waiting == "" || run.Processed != run.Selected-2 {
		t.Fatalf("run = %+v (%v), want the two upgrades waiting and saying so", run, err)
	}
	all := run
	if run, err = svc.StartWantedSearch(ctx, WantedSearchRequest{Scope: "group", MediaItemID: ids[0], TargetDelay: &delay}); err != nil {
		t.Fatal(err)
	}
	if err := step(); err != nil {
		t.Fatalf("a person's search of one title waited: %v", err)
	}
	if _, err := db.W.Exec(`UPDATE downloads SET state='imported'`); err != nil {
		t.Fatal(err)
	}
	run = all
	for range 2 {
		if err := step(); err != nil {
			t.Fatalf("the upgrades did not follow: %v", err)
		}
	}
	if run, err = svc.WantedSearch(ctx, run.RunID); err != nil || run.Status != "completed" || run.Waiting != "" {
		t.Fatalf("run = %+v (%v), want it completed", run, err)
	}
}
