package acquisition

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// fakeGate is the plan service's last word on a queued plan offload.
type fakeGate struct {
	mu    sync.Mutex
	due   bool
	asked []string
}

func (g *fakeGate) BingeOffloadDue(_ context.Context, _ int64, requestID string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asked = append(g.asked, requestID)
	return g.due, nil
}

func (g *fakeGate) set(due bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.due = due
}

// bingeFixture is a show with E1 and E2 on disk, E1's file carrying an open
// plan's id.
type bingeFixture struct {
	offloadFixture
	show       domain.MediaItem
	plan       int64
	ep1, ep2   int64
	fid1, fid2 int64
	path1      string
}

func newBingeFixture(t *testing.T) bingeFixture {
	t.Helper()
	f := bingeFixture{offloadFixture: newOffloadFixture(t)}
	f.show = mustItem(t, f.db, f.offloadFixture.show)
	f.ep1, f.ep2 = f.show.Seasons[0].Episodes[0].ID, f.show.Seasons[0].Episodes[1].ID
	f.path1 = filepath.Join(f.show.Path, "Season 1", "e1.mkv")
	f.fid1 = f.file(t, f.show.ID, f.path1, "one", "", f.ep1)
	f.fid2 = f.file(t, f.show.ID, filepath.Join(f.show.Path, "Season 1", "e2.mkv"), "two", "", f.ep2)
	f.plan = bingeShow(t, f.db, f.show.ID, 0)
	if _, err := f.db.W.ExecContext(context.Background(), `UPDATE media_files SET binge_plan_id=? WHERE id=?`, f.plan, f.fid1); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f bingeFixture) e1() BingeOffload {
	return BingeOffload{PlanID: f.plan, ItemID: f.show.ID, EpisodeID: f.ep1, Episodes: []int64{f.ep1}, FileIDs: []int64{f.fid1}}
}

func (f bingeFixture) op(t *testing.T, requestID string) sqlite.OffloadOperation {
	t.Helper()
	op, err := f.db.OffloadOperationByRequest(context.Background(), requestID)
	if err != nil {
		t.Fatal(err)
	}
	return op
}

// ADR 0033 §5: a plan offload is an ordinary episode-scope Offload of the
// plan's own files, started once per set of files; one that would delete a
// file the plan did not decide on starts nothing.
func TestOffloadBingeEpisodesStartsOnlyThePlansFiles(t *testing.T) {
	f := newBingeFixture(t)
	ctx := context.Background()
	f.svc.SetBingeOffloadGate(&fakeGate{due: true})

	// The plan names E2 with E1's file: the Offload of E2 would delete fid2.
	wrong := BingeOffload{PlanID: f.plan, ItemID: f.show.ID, EpisodeID: f.ep2, Episodes: []int64{f.ep2}, FileIDs: []int64{f.fid1}}
	res, err := f.svc.OffloadBingeEpisodes(ctx, wrong)
	if err != nil || res.Started || res.Waiting == "" {
		t.Fatalf("a file the plan did not decide on: %+v %v", res, err)
	}
	if _, err := f.db.OffloadOperationByRequest(ctx, BingeOffloadRequestID(wrong)); err == nil {
		t.Fatal("nothing is stored for a refused plan offload")
	}

	res, err = f.svc.OffloadBingeEpisodes(ctx, f.e1())
	if err != nil || !res.Started {
		t.Fatalf("the plan's own file: %+v %v", res, err)
	}
	op := f.op(t, BingeOffloadRequestID(f.e1()))
	if op.Scope != "episode" || op.FilesTotal != 1 {
		t.Fatalf("an episode-scope Offload of one file: %+v", op)
	}
	if st := f.wait(t, op.ID); st.State != "complete" {
		t.Fatalf("completes: %+v", st)
	}
	if got := mustItem(t, f.db, f.show.ID); !got.Seasons[0].Episodes[0].Offloaded() || got.Seasons[0].Episodes[1].Offloaded() {
		t.Fatal("E1 is offloaded, E2 is not")
	}
	// Idempotent: the same files never start a second Offload.
	if res, err := f.svc.OffloadBingeEpisodes(ctx, f.e1()); err != nil || res.Started || !res.Exists {
		t.Fatalf("again: %+v %v", res, err)
	}
}

// §5: a queued plan offload asks its plan again before deleting anything;
// one whose group no longer goes (a hold, a rewatch, an unwatched since it
// was queued) is cancelled with nothing deleted, and starts again under a
// new request once the group goes again.
func TestQueuedPlanOffloadAsksThePlanBeforeDeleting(t *testing.T) {
	f := newBingeFixture(t)
	ctx := context.Background()
	gate := &fakeGate{due: false}
	f.svc.SetBingeOffloadGate(gate)
	if res, err := f.svc.OffloadBingeEpisodes(ctx, f.e1()); err != nil || !res.Started {
		t.Fatalf("queued: %+v %v", res, err)
	}
	op := f.op(t, BingeOffloadRequestID(f.e1()))
	st := f.wait(t, op.ID)
	if st.State != "cancelled" {
		t.Fatalf("the plan no longer lets it go: %+v", st)
	}
	if got := f.op(t, op.RequestID); !BingeCancelledByPlan(got) || BingeOffloadSettled(got) {
		t.Fatalf("cancelled by the plan, so not settled: %+v", got)
	}
	if _, err := os.Stat(f.path1); err != nil {
		t.Fatalf("nothing is deleted: %v", err)
	}
	if got := mustItem(t, f.db, f.show.ID); got.Seasons[0].Episodes[0].Offloaded() {
		t.Fatal("E1 is not offloaded")
	}

	gate.set(true)
	res, err := f.svc.OffloadBingeEpisodes(ctx, f.e1())
	if err != nil || !res.Started {
		t.Fatalf("the group goes again: %+v %v", res, err)
	}
	again := f.op(t, BingeOffloadRequestID(f.e1())+":r1")
	if st := f.wait(t, again.ID); st.State != "complete" {
		t.Fatalf("the new request completes: %+v", st)
	}
	if _, err := os.Stat(f.path1); !os.IsNotExist(err) {
		t.Fatalf("E1's file is gone: %v", err)
	}
}

// §5: a plan offload resumed after a restart asks the plan too: without the
// plan service it waits, deleting nothing; once the plan answers no, it is
// cancelled.
func TestResumedPlanOffloadAsksThePlan(t *testing.T) {
	f := newBingeFixture(t)
	ctx := context.Background()
	if res, err := f.svc.OffloadBingeEpisodes(ctx, f.e1()); err != nil || !res.Started {
		t.Fatalf("queued: %+v %v", res, err)
	}
	op := f.op(t, BingeOffloadRequestID(f.e1()))
	deadline := time.Now().Add(10 * time.Second)
	for {
		cur := f.op(t, op.RequestID)
		if cur.State == "queued" && strings.Contains(cur.LastError, "binge plan") {
			break
		}
		if cur.State != "queued" || time.Now().After(deadline) {
			t.Fatalf("waits for its plan: %+v", cur)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The reason is written before the worker lets the operation and the title
	// go, and a resume pass skips an operation still being driven.
	f.svc.importWG.Wait()
	f.svc.SetBingeOffloadGate(&fakeGate{due: false})
	f.svc.driveOffloads(ctx) // the restart's resume pass
	if st := f.waitState(t, op.ID, "cancelled"); st.State != "cancelled" {
		t.Fatalf("resumed and re-checked: %+v", st)
	}
	if _, err := os.Stat(f.path1); err != nil {
		t.Fatalf("nothing is deleted: %v", err)
	}
}

// §5: a failed plan offload is not done for good: it is retried under a new
// request after a backoff.
func TestFailedPlanOffloadIsRetriedAfterABackoff(t *testing.T) {
	f := newBingeFixture(t)
	ctx := context.Background()
	f.svc.SetBingeOffloadGate(&fakeGate{due: true})
	base := BingeOffloadRequestID(f.e1())
	if _, err := f.db.W.ExecContext(ctx, `INSERT INTO offload_operations(operation_id,request_id,fingerprint,state,media_item_id,scope,created_at,updated_at)
 VALUES('of-x',?,'fp','failed',?,'episode',?,?)`, base, f.show.ID, time.Now().UnixMilli(), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if got := f.op(t, base); BingeOffloadSettled(got) {
		t.Fatal("a failed offload is not settled")
	}
	res, err := f.svc.OffloadBingeEpisodes(ctx, f.e1())
	if err != nil || res.Started || res.Exists || res.Waiting == "" {
		t.Fatalf("within the backoff: %+v %v", res, err)
	}
	if _, err := f.db.W.ExecContext(ctx, `UPDATE offload_operations SET updated_at=? WHERE operation_id='of-x'`,
		time.Now().Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if res, err := f.svc.OffloadBingeEpisodes(ctx, f.e1()); err != nil || !res.Started {
		t.Fatalf("after the backoff: %+v %v", res, err)
	}
	f.wait(t, f.op(t, base+":r1").ID)
}

// The request id follows the plan and the files, in any order; a retry's
// suffix strips back to the same base.
func TestBingeOffloadRequestID(t *testing.T) {
	a := BingeOffloadRequestID(BingeOffload{PlanID: 4, ItemID: 9, EpisodeID: 1, FileIDs: []int64{3, 2}})
	b := BingeOffloadRequestID(BingeOffload{PlanID: 4, ItemID: 9, EpisodeID: 1, FileIDs: []int64{2, 3}})
	c := BingeOffloadRequestID(BingeOffload{PlanID: 4, ItemID: 9, EpisodeID: 1, FileIDs: []int64{2, 4}})
	if a != b || a == c || !strings.HasPrefix(a, BingeOffloadRequestPrefix(4)) {
		t.Fatalf("ids: %s %s %s", a, b, c)
	}
	if BingeOffloadRequestBase(a+":r3") != a || BingeOffloadRequestBase(a) != a {
		t.Fatal("the attempt suffix strips back to the base")
	}
	// A hash that reads like the old "a<digits>" suffix stays whole.
	hexy := BingeOffloadRequestPrefix(4) + "9:e1:a123456789012345"
	if BingeOffloadRequestBase(hexy) != hexy || BingeOffloadRequestBase(bingeAttemptID(hexy, 2)) != hexy {
		t.Fatalf("a digit-heavy hash is not a retry suffix: %s", BingeOffloadRequestBase(hexy))
	}
	if base, n := splitBingeAttempt(bingeAttemptID(hexy, 2)); base != hexy || n != 2 {
		t.Fatalf("attempt: %s %d", base, n)
	}
	if id, ok := BingePlanOfRequest(a); !ok || id != 4 {
		t.Fatalf("plan of %s: %d %v", a, id, ok)
	}
	if _, ok := BingePlanOfRequest("after-watching:1:e2:x"); ok {
		t.Fatal("not a plan request")
	}
}
