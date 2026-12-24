package acquisition

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// priorityRunner is a Runner whose queued jobs' priority can be read and
// changed (ports.JobPrioritizer), recording every request.
type priorityRunner struct {
	*fakeRunner
	pmu  sync.Mutex
	jobs map[ports.Handle]int
	gets int
	sets []int
	// refuse answers 404 to a change of a job still queued (Runner rolled
	// it back); down fails every request (unreachable).
	refuse bool
	down   error
}

func newPriorityRunner() *priorityRunner {
	return &priorityRunner{fakeRunner: newFakeRunner(), jobs: map[ports.Handle]int{}}
}

func (p *priorityRunner) AddWithOptions(ctx context.Context, url, cat string, o ports.AddOptions) (ports.Handle, error) {
	h, err := p.fakeRunner.AddWithOptions(ctx, url, cat, o)
	if err == nil {
		p.pmu.Lock()
		p.jobs[h] = o.Priority
		p.pmu.Unlock()
	}
	return h, err
}

func (p *priorityRunner) JobPriority(_ context.Context, h ports.Handle) (int, bool, error) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	p.gets++
	if p.down != nil {
		return 0, false, p.down
	}
	v, ok := p.jobs[h]
	return v, ok, nil
}

func (p *priorityRunner) SetJobPriority(_ context.Context, h ports.Handle, v int) (bool, error) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	p.sets = append(p.sets, v)
	if p.down != nil {
		return false, p.down
	}
	if _, ok := p.jobs[h]; !ok || p.refuse {
		return false, nil
	}
	p.jobs[h] = v
	return true, nil
}

func (p *priorityRunner) job(h ports.Handle) int {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	return p.jobs[h]
}

func (p *priorityRunner) counts() (int, int) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	return p.gets, len(p.sets)
}

func runnerPriority(t *testing.T, db *sqlite.DB, downloadID int64) sql.NullInt64 {
	t.Helper()
	var v sql.NullInt64
	if err := db.R.QueryRowContext(context.Background(), `SELECT runner_priority FROM binge_download_origins WHERE download_id=?`,
		downloadID).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func bingeGeneration(t *testing.T, db *sqlite.DB, downloadID int64) string {
	t.Helper()
	var g string
	if err := db.R.QueryRowContext(context.Background(), `SELECT generation FROM binge_download_origins WHERE download_id=?`,
		downloadID).Scan(&g); err != nil {
		t.Fatal(err)
	}
	return g
}

// queuedPlanGrab records a plan grab for a target and puts it in Runner's
// queue under handle at the priority it was admitted with.
func queuedPlanGrab(t *testing.T, db *sqlite.DB, runner *priorityRunner, plan, item int64, target sqlite.BingeTarget, handle string, priority int) int64 {
	t.Helper()
	ctx := context.Background()
	dl, err := db.InsertBingeDownload(ctx, sqlite.Download{MediaItemID: item, Season: 1, ReleaseTitle: "Test.Show.S01E0x", State: "downloading",
		Protocol: "torrent", Transfer: "t-" + handle, WantableIDs: []string{"episode"}, Intent: "automatic"}, plan, target.ID, 1, target.Episode, priority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W.ExecContext(ctx, `UPDATE downloads SET handle=?, client_id=1 WHERE id=?`, handle, dl.ID); err != nil {
		t.Fatal(err)
	}
	if runner != nil {
		runner.pmu.Lock()
		runner.jobs[ports.Handle(handle)] = priority
		runner.pmu.Unlock()
	}
	return dl.ID
}

// §9: a plan grab is admitted at its target's priority (100 for a member's
// next episode, else 50), through the worker and through any other
// automatic grab the plan owns; never 900; an ordinary grab keeps the
// show's own priority.
func TestPlanGrabsAreAdmittedAtTheirTargetsPriority(t *testing.T) {
	releases := []ports.Release{
		{Title: "Test.Show.S01E01.1080p.WEB-DL.x264-GRP", DownloadURL: "magnet:e1", Protocol: "torrent", Indexer: "idx", Seeders: 10, Size: 1 << 30},
		{Title: "Test.Show.S01E02.1080p.WEB-DL.x264-GRP", DownloadURL: "magnet:e2", Protocol: "torrent", Indexer: "idx", Seeders: 10, Size: 1 << 30},
	}
	runner := newPriorityRunner()
	svc, db, item := setup(t, releases, &runner.fakeClient)
	svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return runner }
	ctx := context.Background()
	plan := bingeShow(t, db, item, 0)

	e1 := addTarget(t, db, plan, item, 1)
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 1, sqlite.BingePriorityNext); err != nil {
		t.Fatal(err)
	}
	out, err := svc.AcquireBingeTarget(ctx, BingeTarget{ID: e1.ID, PlanID: plan, MediaItemID: item, Season: 1, Episode: 1, MaxBytes: -1,
		Priority: sqlite.BingePriorityNext})
	if err != nil || out.DownloadID == 0 {
		t.Fatalf("grabbed: %+v %v", out, err)
	}
	if got := runner.adds[0].Priority; got != 100 {
		t.Fatalf("the member's next episode is admitted at 100: %d", got)
	}
	if got := runnerPriority(t, db, out.DownloadID); !got.Valid || got.Int64 != 100 {
		t.Fatalf("the admitted priority is recorded as the one Curator set: %+v", got)
	}

	// A wanted pass or RSS grab the plan owns takes the target's priority.
	addTarget(t, db, plan, item, 2)
	id, err := svc.autoGrab(ctx, EpisodeWantableFor(t, svc, item, 2), releases[1], domain.MatchEvidence{})
	if err != nil {
		t.Fatal(err)
	}
	if got := runner.adds[1].Priority; got != 50 {
		t.Fatalf("the rest of the window is admitted at 50: %d", got)
	}
	if got := runnerPriority(t, db, id); got.Int64 != 50 {
		t.Fatalf("recorded: %+v", got)
	}

}

// §9: a plan grab is never admitted at force, even for a show whose own
// priority is force; an ordinary grab of that show keeps it.
func TestPlanGrabsAreNeverForced(t *testing.T) {
	releases := []ports.Release{
		{Title: "Test.Show.S01E01.1080p.WEB-DL.x264-GRP", DownloadURL: "magnet:e1", Protocol: "torrent", Indexer: "idx", Seeders: 10, Size: 1 << 30},
	}
	runner := newPriorityRunner()
	svc, db, item := setup(t, releases, &runner.fakeClient)
	svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return runner }
	ctx := context.Background()
	if _, err := db.W.ExecContext(ctx, `UPDATE media_items SET download_priority=900 WHERE id=?`, item); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Grab(ctx, GrabRequest{MediaItemID: item, Season: 1, Episode: 2, Title: "Test.Show.S01E02.720p.WEB-DL.x264-OTHER",
		DownloadURL: "magnet:other", Indexer: "idx", Protocol: "torrent", Size: 1 << 30}); err != nil {
		t.Fatal(err)
	}
	if got := runner.adds[0].Priority; got != 900 {
		t.Fatalf("an ordinary grab keeps the show's own priority: %d", got)
	}
	plan := bingeShow(t, db, item, 0)
	e1 := addTarget(t, db, plan, item, 1)
	out, err := svc.AcquireBingeTarget(ctx, BingeTarget{ID: e1.ID, PlanID: plan, MediaItemID: item, Season: 1, Episode: 1, MaxBytes: -1,
		Priority: 900})
	if err != nil || out.DownloadID == 0 {
		t.Fatalf("grabbed: %+v %v", out, err)
	}
	if got := runner.adds[1].Priority; got != 50 {
		t.Fatalf("a plan grab is never forced: %d", got)
	}
}

// §9: as the window moves the plan's queued grabs follow their targets'
// priority, one request per change and none once settled; a priority a
// person set by hand is never overwritten; a client that cannot reorder its
// queue is left alone without an error.
func TestPlanGrabsFollowTheWindowWithoutOverwritingAPerson(t *testing.T) {
	runner := newPriorityRunner()
	svc, db, item := setup(t, nil, &runner.fakeClient)
	svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return runner }
	ctx := context.Background()
	plan := bingeShow(t, db, item, 0)
	e1 := addTarget(t, db, plan, item, 1)
	e2 := addTarget(t, db, plan, item, 2)
	d1 := queuedPlanGrab(t, db, runner, plan, item, e1, "101", 100)
	d2 := queuedPlanGrab(t, db, runner, plan, item, e2, "102", 50)
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 1, sqlite.BingePriorityNext); err != nil {
		t.Fatal(err)
	}

	// Settled: nothing is asked of Runner.
	if err := svc.ReconcileBingePriorities(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if gets, sets := runner.counts(); gets != 0 || sets != 0 {
		t.Fatalf("a settled plan costs no request: %d reads, %d writes", gets, sets)
	}

	// The member watched E1 and is now on E2: E2 runs first. E1's grab is
	// still in flight, so it goes back to 50 if its target still wants it.
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 2, sqlite.BingePriorityNext); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 1, sqlite.BingePriorityWindow); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileBingePriorities(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if runner.job("101") != 50 || runner.job("102") != 100 {
		t.Fatalf("the grabs follow the window: E1 %d, E2 %d", runner.job("101"), runner.job("102"))
	}
	if got := runnerPriority(t, db, d2); got.Int64 != 100 {
		t.Fatalf("the new priority is remembered: %+v", got)
	}
	_, sets := runner.counts()
	for range 3 {
		if err := svc.ReconcileBingePriorities(ctx, plan); err != nil {
			t.Fatal(err)
		}
	}
	if _, again := runner.counts(); again != sets {
		t.Fatalf("no repeated sends: %d then %d", sets, again)
	}

	// A person sets E2's job by hand; the plan then wants it at 50. Curator
	// sees Runner no longer reports what it set and leaves the job alone,
	// for good.
	runner.pmu.Lock()
	runner.jobs["102"] = -50
	runner.pmu.Unlock()
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 2, sqlite.BingePriorityWindow); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileBingePriorities(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if runner.job("102") != -50 {
		t.Fatalf("a hand-set priority is never overwritten: %d", runner.job("102"))
	}
	if got := runnerPriority(t, db, d2); got.Valid {
		t.Fatalf("the job is no longer Curator's to order: %+v", got)
	}
	gets, sets := runner.counts()
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 2, sqlite.BingePriorityNext); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileBingePriorities(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if g, s := runner.counts(); g != gets || s != sets {
		t.Fatalf("a released job is never asked about again: %d/%d then %d/%d", gets, sets, g, s)
	}

	// A download client that cannot reorder its queue: no request, no error.
	plain := &fakeClient{}
	svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return plain }
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 1, sqlite.BingePriorityNext); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileBingePriorities(ctx, plan); err != nil {
		t.Fatalf("an unsupported client is a no-op: %v", err)
	}
	if got := runnerPriority(t, db, d1); got.Int64 != 50 {
		t.Fatalf("nothing changed for an unsupported client: %+v", got)
	}
}

// §9, §7: when a plan ends, its grabs still running go back to the show's
// ordinary priority; one already back is not sent again.
func TestEndingAPlanReturnsItsGrabsToOrdinaryPriority(t *testing.T) {
	runner := newPriorityRunner()
	svc, db, item := setup(t, nil, &runner.fakeClient)
	svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return runner }
	ctx := context.Background()
	plan := bingeShow(t, db, item, 0)
	e1 := addTarget(t, db, plan, item, 1)
	d1 := queuedPlanGrab(t, db, runner, plan, item, e1, "201", 100)
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 1, sqlite.BingePriorityNext); err != nil {
		t.Fatal(err)
	}
	ordinary, err := svc.ordinaryPriority(ctx, item)
	if err != nil {
		t.Fatal(err)
	}
	if ordinary == 100 {
		t.Fatal("the fixture's ordinary priority must differ from the plan's")
	}
	if _, err := db.W.ExecContext(ctx, `UPDATE binge_plans SET state='ended' WHERE id=?`, plan); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EndBingeAcquisition(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileBingePriorities(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if got := runner.job("201"); got != ordinary {
		t.Fatalf("back to the show's ordinary priority %d: %d", ordinary, got)
	}
	if got := runnerPriority(t, db, d1); got.Int64 != int64(ordinary) {
		t.Fatalf("remembered: %+v", got)
	}
	_, sets := runner.counts()
	if err := svc.ReconcileBingePriorities(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if _, again := runner.counts(); again != sets {
		t.Fatalf("the minute pass sends nothing more for an ended plan: %d then %d", sets, again)
	}
}

// Review (MUST 2a): a change that reached Runner but whose record was lost
// is adopted on the next pass, never mistaken for a person's.
func TestALostRecordOfCuratorsOwnChangeIsAdopted(t *testing.T) {
	runner := newPriorityRunner()
	svc, db, item := setup(t, nil, &runner.fakeClient)
	svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return runner }
	ctx := context.Background()
	plan := bingeShow(t, db, item, 0)
	e1 := addTarget(t, db, plan, item, 1)
	d1 := queuedPlanGrab(t, db, runner, plan, item, e1, "301", 50)
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 1, sqlite.BingePriorityNext); err != nil {
		t.Fatal(err)
	}
	// The PUT landed; Curator's record still says 50, with 100 on its way.
	if ok, err := db.IntendBingeRunnerPriority(ctx, d1, bingeGeneration(t, db, d1), 50, 100); err != nil || !ok {
		t.Fatalf("intent: %v %v", ok, err)
	}
	runner.pmu.Lock()
	runner.jobs["301"] = 100
	runner.pmu.Unlock()
	if err := svc.ReconcileBingePriorities(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if got := runnerPriority(t, db, d1); !got.Valid || got.Int64 != 100 {
		t.Fatalf("Curator's own value is adopted, not released: %+v", got)
	}
	if _, sets := runner.counts(); sets != 0 {
		t.Fatalf("nothing more is sent: %d", sets)
	}
}

// §9: a person may set a job to the very priority Curator wants next. That is
// still theirs: Curator had no change on its way, so it lets the job go and
// the window's next move does not overwrite it.
func TestAHandSetPriorityEqualToTheWantedOneIsNotAdopted(t *testing.T) {
	runner := newPriorityRunner()
	svc, db, item := setup(t, nil, &runner.fakeClient)
	svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return runner }
	ctx := context.Background()
	plan := bingeShow(t, db, item, 0)
	e1 := addTarget(t, db, plan, item, 1)
	d1 := queuedPlanGrab(t, db, runner, plan, item, e1, "302", 50)
	runner.pmu.Lock()
	runner.jobs["302"] = 100
	runner.pmu.Unlock()
	for _, p := range []int{sqlite.BingePriorityNext, sqlite.BingePriorityWindow} {
		if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 1, p); err != nil {
			t.Fatal(err)
		}
		if err := svc.ReconcileBingePriorities(ctx, plan); err != nil {
			t.Fatal(err)
		}
	}
	if got := runner.job("302"); got != 100 {
		t.Fatalf("a hand-set priority is never overwritten: %d", got)
	}
	if got := runnerPriority(t, db, d1); got.Valid {
		t.Fatalf("the job is no longer Curator's to order: %+v", got)
	}
}

// §9: a change Runner never received leaves its intent behind. The next pass
// sees the old priority still in place, and sends it again.
func TestAnIntentWhoseChangeNeverLandedIsSentAgain(t *testing.T) {
	runner := newPriorityRunner()
	svc, db, item := setup(t, nil, &runner.fakeClient)
	svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return runner }
	ctx := context.Background()
	plan := bingeShow(t, db, item, 0)
	e1 := addTarget(t, db, plan, item, 1)
	d1 := queuedPlanGrab(t, db, runner, plan, item, e1, "303", 50)
	if _, err := db.IntendBingeRunnerPriority(ctx, d1, bingeGeneration(t, db, d1), 50, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 1, sqlite.BingePriorityNext); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileBingePriorities(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if runner.job("303") != 100 || runnerPriority(t, db, d1).Int64 != 100 {
		t.Fatalf("sent again: %d %+v", runner.job("303"), runnerPriority(t, db, d1))
	}
	var next sql.NullInt64
	if err := db.R.QueryRowContext(ctx, `SELECT runner_priority_next FROM binge_download_origins WHERE download_id=?`, d1).Scan(&next); err != nil || next.Valid {
		t.Fatalf("the intent is cleared once recorded: %+v %v", next, err)
	}
}

// §9: a change that landed but was not recorded is put right even when the
// window has moved back to the recorded priority meanwhile.
func TestALostRecordIsRepairedWhenTheWindowMovesBack(t *testing.T) {
	runner := newPriorityRunner()
	svc, db, item := setup(t, nil, &runner.fakeClient)
	svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return runner }
	ctx := context.Background()
	plan := bingeShow(t, db, item, 0)
	e1 := addTarget(t, db, plan, item, 1)
	d1 := queuedPlanGrab(t, db, runner, plan, item, e1, "304", 50)
	if _, err := db.IntendBingeRunnerPriority(ctx, d1, bingeGeneration(t, db, d1), 50, 100); err != nil {
		t.Fatal(err)
	}
	runner.pmu.Lock()
	runner.jobs["304"] = 100
	runner.pmu.Unlock()
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 1, sqlite.BingePriorityWindow); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileBingePriorities(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if got := runner.job("304"); got != 50 {
		t.Fatalf("back to the window's priority: %d", got)
	}
}

// Review (MUST 2b): Runner answers 404 when it refuses a change as well as
// when the job is gone. A refusal keeps the recorded priority and is retried;
// a gone job is left to the reducer. Neither records the wanted priority.
func TestARefusedChangeIsRetriedAndNotRecorded(t *testing.T) {
	runner := newPriorityRunner()
	svc, db, item := setup(t, nil, &runner.fakeClient)
	svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return runner }
	ctx := context.Background()
	plan := bingeShow(t, db, item, 0)
	e1 := addTarget(t, db, plan, item, 1)
	d1 := queuedPlanGrab(t, db, runner, plan, item, e1, "401", 50)
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 1, sqlite.BingePriorityNext); err != nil {
		t.Fatal(err)
	}
	runner.refuse = true
	if err := svc.ReconcileBingePriorities(ctx, plan); !errors.Is(err, errBingePriorityRefused) {
		t.Fatalf("a refusal is reported for the next pass: %v", err)
	}
	if got := runnerPriority(t, db, d1); got.Int64 != 50 {
		t.Fatalf("a refused change is not recorded: %+v", got)
	}
	var next sql.NullInt64
	if err := db.R.QueryRowContext(ctx, `SELECT runner_priority_next FROM binge_download_origins WHERE download_id=?`, d1).Scan(&next); err != nil || next.Valid {
		t.Fatalf("a refused intent is forgotten, or the same value set by hand would pass for Curator's: %+v %v", next, err)
	}
	runner.refuse = false
	if err := svc.ReconcileBingePriorities(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if runner.job("401") != 100 || runnerPriority(t, db, d1).Int64 != 100 {
		t.Fatalf("the next pass retries it: %d %+v", runner.job("401"), runnerPriority(t, db, d1))
	}
	// Gone from the queue: not an error, nothing recorded.
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 1, sqlite.BingePriorityWindow); err != nil {
		t.Fatal(err)
	}
	runner.pmu.Lock()
	delete(runner.jobs, "401")
	runner.pmu.Unlock()
	if err := svc.ReconcileBingePriorities(ctx, plan); err != nil {
		t.Fatalf("a job gone from the queue is not an error: %v", err)
	}
	if got := runnerPriority(t, db, d1); got.Int64 != 100 {
		t.Fatalf("nothing recorded for a gone job: %+v", got)
	}
}

// Review (S1): a season pack runs at the highest priority of the plan's
// live targets in its season.
func TestASeasonPackTakesItsSeasonsPriority(t *testing.T) {
	runner := newPriorityRunner()
	svc, db, item := setup(t, nil, &runner.fakeClient)
	svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return runner }
	ctx := context.Background()
	plan := bingeShow(t, db, item, 0)
	e1 := addTarget(t, db, plan, item, 1)
	addTarget(t, db, plan, item, 2)
	pack, err := db.InsertBingeDownload(ctx, sqlite.Download{MediaItemID: item, Season: 1, ReleaseTitle: "Test.Show.S01", State: "downloading",
		Protocol: "torrent", Transfer: "t-pack", WantableIDs: []string{"season"}, Intent: "automatic"}, plan, e1.ID, 1, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.W.ExecContext(ctx, `UPDATE downloads SET handle='501', client_id=1 WHERE id=?`, pack.ID); err != nil {
		t.Fatal(err)
	}
	runner.pmu.Lock()
	runner.jobs["501"] = 50
	runner.pmu.Unlock()
	// E2, which the pack covers but did not claim, becomes a member's next.
	if _, err := db.SetBingeTargetPriority(ctx, plan, 1, 2, sqlite.BingePriorityNext); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileBingePriorities(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if runner.job("501") != 100 {
		t.Fatalf("the pack runs at its season's highest priority: %d", runner.job("501"))
	}
}

// Review (MUST 1, S4): an unreachable client is asked once per pass, not
// once per job, and logged once.
func TestAnUnreachableClientIsAskedOncePerPass(t *testing.T) {
	runner := newPriorityRunner()
	svc, db, item := setup(t, nil, &runner.fakeClient)
	svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return runner }
	ctx := context.Background()
	plan := bingeShow(t, db, item, 0)
	for e := 1; e <= 2; e++ {
		tg := addTarget(t, db, plan, item, e)
		queuedPlanGrab(t, db, runner, plan, item, tg, fmt.Sprintf("60%d", e), 100)
	}
	runner.down = errors.New("connection refused")
	if err := svc.ReconcileBingePriorities(ctx, plan); err == nil {
		t.Fatal("the failure is reported")
	}
	if gets, sets := runner.counts(); gets != 1 || sets != 0 {
		t.Fatalf("one request to an unreachable client per pass: %d reads, %d writes", gets, sets)
	}
}

// Review (N1): a grab that left flight is no longer Curator's to order; the
// minute pass forgets it.
func TestFinishedGrabsAreForgotten(t *testing.T) {
	runner := newPriorityRunner()
	svc, db, item := setup(t, nil, &runner.fakeClient)
	svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return runner }
	ctx := context.Background()
	plan := bingeShow(t, db, item, 0)
	e1 := addTarget(t, db, plan, item, 1)
	d1 := queuedPlanGrab(t, db, runner, plan, item, e1, "701", 100)
	if _, err := db.W.ExecContext(ctx, `UPDATE downloads SET state='failed' WHERE id=?`, d1); err != nil {
		t.Fatal(err)
	}
	if err := svc.ReconcileBingePriorities(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if got := runnerPriority(t, db, d1); got.Valid {
		t.Fatalf("a finished grab's priority is forgotten: %+v", got)
	}
}
