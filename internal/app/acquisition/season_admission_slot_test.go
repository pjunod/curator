package acquisition

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// A started comparison that defers for a long time lets the admission slot
// go (ADR 0024 addendum, 2026-12-08). These tests run the comparisons the way
// the job runner does: claim, handle, and store the deferral on the row.

// admissionFixture is two series, each with a season comparison queued, and
// one indexer that is backed off for an hour.
func admissionFixture(t *testing.T) (*Service, *sqlite.DB, *fakeClient, int64) {
	t.Helper()
	ctx := context.Background()
	client := &fakeClient{}
	releases := []ports.Release{
		{Title: "Test.Show.S01E01.1080p.WEB-DL-ONE", DownloadURL: "one", Indexer: "idx", Protocol: "torrent", Size: 1000},
		{Title: "Test.Show.S01E02.1080p.WEB-DL-TWO", DownloadURL: "two", Indexer: "idx", Protocol: "torrent", Size: 1000},
	}
	svc, db, first := setup(t, releases, client)
	second, err := db.CreateMediaItem(ctx, domain.MediaItem{
		Kind: domain.KindSeries, Title: "Other Show", SortTitle: "other show", Year: 2021,
		IDs: domain.ExternalIDs{TMDB: 200}, Monitored: true, Path: t.TempDir(),
		Seasons: []domain.Season{{Number: 1, Monitored: true, Episodes: []domain.Episode{
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "Start", Monitored: true, AirDate: "2021-01-01"},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	providers, err := db.ListIndexers(ctx)
	if err != nil || len(providers) != 1 {
		t.Fatalf("indexer fixture=%+v err=%v", providers, err)
	}
	setRetryAt(t, db, providers[0].ID, time.Now().Add(time.Hour))
	if err = svc.enqueueSeason(ctx, first, 0, 1, "test", true); err != nil {
		t.Fatal(err)
	}
	if err = svc.enqueueSeason(ctx, second, 0, 1, "test", true); err != nil {
		t.Fatal(err)
	}
	return svc, db, client, providers[0].ID
}

// runStep claims the next due job, runs one step, and records the outcome on
// the row as the runner would. It returns the job and the step's error.
func runStep(t *testing.T, svc *Service, db *sqlite.DB) (domain.Job, error) {
	t.Helper()
	ctx := context.Background()
	job, err := db.ClaimJob(ctx, "admission-test", nil, time.Hour)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	stepErr := svc.handleSeasonSearch(ctx, job)
	var deferred *sqlite.BudgetDeferred
	switch {
	case stepErr == nil:
		err = db.CompleteJob(ctx, job.ID)
	case errors.As(stepErr, &deferred):
		err = db.DeferJob(ctx, job.ID, deferred.Reason, deferred.At)
	default:
		t.Fatalf("job %d step: %v", job.ID, stepErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	return job, stepErr
}

func checkpointOf(t *testing.T, db *sqlite.DB, id int64) seasonCheckpoint {
	t.Helper()
	job, err := db.GetJob(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var p seasonCheckpoint
	if err = json.Unmarshal([]byte(job.Payload), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func makeDue(t *testing.T, db *sqlite.DB, id int64) {
	t.Helper()
	if _, err := db.W.ExecContext(context.Background(), `UPDATE jobs SET run_after=0 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
}

// setRetryAt sets an indexer's back-off outright (SetIndexerRetryAt only
// moves it later).
func setRetryAt(t *testing.T, db *sqlite.DB, id int64, at time.Time) {
	t.Helper()
	if _, err := db.W.ExecContext(context.Background(), `UPDATE indexers SET retry_at=? WHERE id=?`, at.UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
}

func deferralReason(err error) string {
	var d *sqlite.BudgetDeferred
	if errors.As(err, &d) {
		return d.Reason
	}
	return ""
}

// Every indexer is backed off, so the first comparison can neither finish
// nor decide without it. It no longer holds the slot: the next season's
// comparison is admitted instead of queuing behind it for the hour.
func TestBackedOffComparisonDoesNotHoldTheAdmissionSlot(t *testing.T) {
	svc, db, _, _ := admissionFixture(t)

	first, err := runStep(t, svc, db)
	if reason := deferralReason(err); reason != "provider retry delay" {
		t.Fatalf("first comparison = %v, want a provider back-off", err)
	}
	held := checkpointOf(t, db, first.ID)
	if held.Started.IsZero() || !held.SlotReleased {
		t.Fatalf("long-deferred comparison still holds the slot: %+v", held)
	}

	second, err := runStep(t, svc, db)
	if second.ID == first.ID {
		t.Fatalf("claimed the deferred comparison again")
	}
	if reason := deferralReason(err); reason == "waiting for admitted season comparison" {
		t.Fatalf("second season queued behind a comparison that is waiting an hour")
	}
	if checkpointOf(t, db, second.ID).Started.IsZero() {
		t.Fatalf("second season was not admitted")
	}
}

// The comparison that let the slot go resumes with the evidence it had, and
// one admitted meanwhile is never run beside it: the resumer waits until the
// slot is free, then re-acquires it and finishes on its own checkpoint.
func TestReleasedComparisonResumesWithItsCheckpointAndNeverRunsBesideAnother(t *testing.T) {
	ctx := context.Background()
	svc, db, client, indexerID := admissionFixture(t)

	first, _ := runStep(t, svc, db)
	before := checkpointOf(t, db, first.ID)
	if !before.SlotReleased || len(before.Scopes) == 0 {
		t.Fatalf("first comparison checkpoint = %+v, want started, scoped and released", before)
	}

	// The second season is admitted and, for this test, still holds the slot
	// (as a comparison does while it runs or waits a short while).
	second, err := db.ClaimJob(ctx, "admission-test", nil, time.Hour)
	if err != nil || second.ID == first.ID {
		t.Fatalf("claim second: %+v %v", second, err)
	}
	holder := checkpointOf(t, db, second.ID)
	holder.Started, holder.Deadline, holder.Stage, holder.SlotReleased = time.Now(), time.Now().Add(24*time.Hour), "season", false
	raw, _ := json.Marshal(holder)
	if _, err = db.W.ExecContext(ctx, `UPDATE jobs SET payload=? WHERE id=?`, string(raw), second.ID); err != nil {
		t.Fatal(err)
	}

	// The indexer recovers and the first comparison's wake comes round. It
	// must not run while the second holds the slot.
	setRetryAt(t, db, indexerID, time.Time{})
	makeDue(t, db, first.ID)
	resumed, err := runStep(t, svc, db)
	if resumed.ID != first.ID || deferralReason(err) != "waiting for admitted season comparison" {
		t.Fatalf("resumed job %d = %v, want the first comparison waiting for the slot", resumed.ID, err)
	}
	if len(client.added) != 0 {
		t.Fatalf("resumed comparison ran beside the admitted one: %v", client.added)
	}
	waiting := checkpointOf(t, db, first.ID)
	if !waiting.SlotReleased || !waiting.Started.Equal(before.Started) || len(waiting.Scopes) != len(before.Scopes) {
		t.Fatalf("waiting lost the checkpoint: before %+v after %+v", before, waiting)
	}

	// The holder finishes; the first comparison re-acquires the slot and
	// completes on the checkpoint it started with.
	if err = db.CompleteJob(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	makeDue(t, db, first.ID)
	resumed, err = runStep(t, svc, db)
	if resumed.ID != first.ID || err != nil {
		t.Fatalf("resumed job %d = %v, want the first comparison to finish", resumed.ID, err)
	}
	after := checkpointOf(t, db, first.ID)
	if after.SlotReleased || !after.Started.Equal(before.Started) || after.Revision != before.Revision {
		t.Fatalf("resumed comparison did not keep its checkpoint: before %+v after %+v", before, after)
	}
	if len(client.added) != 2 {
		t.Fatalf("resumed comparison grabs = %v, want both singles", client.added)
	}
}

// Short waits keep the slot, so a comparison about to go on is not overtaken.
func TestShortDeferralKeepsTheAdmissionSlot(t *testing.T) {
	svc, db, _, indexerID := admissionFixture(t)
	setRetryAt(t, db, indexerID, time.Now().Add(time.Minute))
	first, err := runStep(t, svc, db)
	if deferralReason(err) != "provider retry delay" {
		t.Fatalf("first comparison = %v, want a short provider back-off", err)
	}
	if p := checkpointOf(t, db, first.ID); p.Started.IsZero() || p.SlotReleased {
		t.Fatalf("short wait released the slot: %+v", p)
	}
	_, err = runStep(t, svc, db)
	if deferralReason(err) != "waiting for admitted season comparison" {
		t.Fatalf("second season = %v, want it to wait behind the holder", err)
	}
}

// addSeries queues one more season comparison, for another series.
func addSeries(t *testing.T, svc *Service, db *sqlite.DB, tmdb int) {
	t.Helper()
	ctx := context.Background()
	id, err := db.CreateMediaItem(ctx, domain.MediaItem{
		Kind: domain.KindSeries, Title: "Show " + strconv.Itoa(tmdb), SortTitle: "show " + strconv.Itoa(tmdb), Year: 2022,
		IDs: domain.ExternalIDs{TMDB: int64(tmdb)}, Monitored: true, Path: t.TempDir(),
		Seasons: []domain.Season{{Number: 1, Monitored: true, Episodes: []domain.Episode{
			{SeasonNumber: 1, EpisodeNumber: 1, Title: "Start", Monitored: true, AirDate: "2022-01-01"},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = svc.enqueueSeason(ctx, id, 0, 1, "test", true); err != nil {
		t.Fatal(err)
	}
}

// Workers that find the slot free at the same moment cannot both take it:
// the claim is one conditional write, so exactly one wins.
func TestConcurrentAdmissionsTakeTheSlotOnce(t *testing.T) {
	ctx := context.Background()
	svc, db, _, _ := admissionFixture(t)
	for i := 0; i < 6; i++ {
		addSeries(t, svc, db, 300+i)
	}
	var jobs []domain.Job
	for i := 0; i < 8; i++ {
		j, err := db.ClaimJob(ctx, "worker-"+strconv.Itoa(i), nil, time.Hour)
		if err != nil {
			t.Fatalf("claim %d: %v", i, err)
		}
		jobs = append(jobs, j)
	}
	var ready, start sync.WaitGroup
	ready.Add(len(jobs))
	start.Add(1)
	results := make(chan bool, len(jobs))
	errs := make(chan error, len(jobs))
	for _, j := range jobs {
		go func(j domain.Job) {
			var p seasonCheckpoint
			_ = json.Unmarshal([]byte(j.Payload), &p)
			taken, err := db.SeasonSlotTaken(ctx, j.ID, p.Manual, false)
			if err != nil || taken {
				errs <- fmt.Errorf("job %d saw the slot taken before anyone claimed it: %v", j.ID, err)
			}
			ready.Done()
			start.Wait()
			p.Started, p.Deadline, p.Stage = time.Now(), time.Now().Add(24*time.Hour), "season"
			ok, err := svc.claimSeasonSlot(ctx, j, p, false)
			if err != nil {
				errs <- err
			}
			results <- ok
		}(j)
	}
	ready.Wait()
	start.Done()
	won := 0
	for range jobs {
		if <-results {
			won++
		}
	}
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if won != 1 {
		t.Fatalf("%d comparisons took the slot at once, want 1", won)
	}
}

// A released comparison that is ready and kept out only by the slot waits
// in line ahead of seasons not yet started, so the holder finishing hands
// the slot to it rather than to a newcomer.
func TestReadyReleasedComparisonGoesBeforeNewOnes(t *testing.T) {
	ctx := context.Background()
	svc, db, _, indexerID := admissionFixture(t)
	addSeries(t, svc, db, 400)

	first, _ := runStep(t, svc, db) // backed off for an hour: releases
	if !checkpointOf(t, db, first.ID).SlotReleased {
		t.Fatalf("first comparison kept the slot")
	}
	second, err := db.ClaimJob(ctx, "holder", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	p := checkpointOf(t, db, second.ID)
	p.Started, p.Deadline, p.Stage = time.Now(), time.Now().Add(24*time.Hour), "season"
	if ok, err := svc.claimSeasonSlot(ctx, second, p, false); err != nil || !ok {
		t.Fatalf("second claim = %v %v", ok, err)
	}

	setRetryAt(t, db, indexerID, time.Time{})
	makeDue(t, db, first.ID)
	resumed, err := runStep(t, svc, db)
	if resumed.ID != first.ID || deferralReason(err) != waitingForSlot {
		t.Fatalf("resumed job %d = %v, want the first comparison waiting for the slot", resumed.ID, err)
	}
	if !checkpointOf(t, db, first.ID).SlotWaiting {
		t.Fatalf("ready comparison not marked waiting")
	}

	// The holder finishes. The third season, never started, must not take
	// the slot from the comparison waiting for it.
	if err = db.CompleteJob(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	var third int64
	if err = db.R.QueryRowContext(ctx, `SELECT id FROM jobs WHERE kind=? AND state='queued' AND id NOT IN (?,?)`, SeasonSearchJobKind, first.ID, second.ID).Scan(&third); err != nil {
		t.Fatal(err)
	}
	if taken, err := db.SeasonSlotTaken(ctx, third, false, false); err != nil || !taken {
		t.Fatalf("new season may overtake the waiting comparison: taken=%v err=%v", taken, err)
	}
	if taken, err := db.SeasonSlotTaken(ctx, first.ID, false, true); err != nil || taken {
		t.Fatalf("waiting comparison kept out after the holder finished: taken=%v err=%v", taken, err)
	}
}

// Short waits in a row without progress count as one long wait: the holder
// lets the slot go instead of keeping it for hours a minute at a time.
func TestRepeatedShortWaitsReleaseTheAdmissionSlot(t *testing.T) {
	ctx := context.Background()
	svc, db, _, indexerID := admissionFixture(t)
	setRetryAt(t, db, indexerID, time.Now().Add(time.Minute))
	first, err := runStep(t, svc, db)
	if deferralReason(err) != "provider retry delay" {
		t.Fatalf("first comparison = %v, want a short provider back-off", err)
	}
	p := checkpointOf(t, db, first.ID)
	if p.SlotReleased || p.WaitingSince.IsZero() {
		t.Fatalf("first short wait = %+v, want the slot kept and the wait timed", p)
	}

	// It has been waiting, a minute at a time, for longer than the limit.
	p.WaitingSince = time.Now().Add(-slotReleaseAfter - time.Minute)
	raw, _ := json.Marshal(p)
	if _, err = db.W.ExecContext(ctx, `UPDATE jobs SET payload=?, run_after=0 WHERE id=?`, string(raw), first.ID); err != nil {
		t.Fatal(err)
	}
	if again, err := runStep(t, svc, db); again.ID != first.ID || deferralReason(err) != "provider retry delay" {
		t.Fatalf("second step job %d = %v", again.ID, err)
	}
	if !checkpointOf(t, db, first.ID).SlotReleased {
		t.Fatalf("comparison kept the slot through repeated short waits")
	}
	if _, err = runStep(t, svc, db); deferralReason(err) == waitingForSlot {
		t.Fatalf("second season still queued behind the waiting comparison")
	}
}
