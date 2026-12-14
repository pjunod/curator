package acquisition

import (
	"context"
	"path/filepath"
	"testing"
)

// ADR 0033 §5: a plan offload is an ordinary episode-scope Offload of the
// plan's own files, started once per set of files; one that would delete a
// file the plan did not decide on starts nothing.
func TestOffloadBingeEpisodesStartsOnlyThePlansFiles(t *testing.T) {
	f := newOffloadFixture(t)
	ctx := context.Background()
	show := mustItem(t, f.db, f.show)
	ep1, ep2 := show.Seasons[0].Episodes[0].ID, show.Seasons[0].Episodes[1].ID
	fid1 := f.file(t, show.ID, filepath.Join(show.Path, "Season 1", "e1.mkv"), "one", "", ep1)
	f.file(t, show.ID, filepath.Join(show.Path, "Season 1", "e2.mkv"), "two", "", ep2)
	plan := bingeShow(t, f.db, show.ID, 0)
	if _, err := f.db.W.ExecContext(ctx, `UPDATE media_files SET binge_plan_id=? WHERE id=?`, plan, fid1); err != nil {
		t.Fatal(err)
	}

	// The plan names E2 with E1's file: the Offload of E2 would delete fid2.
	wrong := BingeOffload{PlanID: plan, ItemID: show.ID, EpisodeID: ep2, Episodes: []int64{ep2}, FileIDs: []int64{fid1}}
	res, err := f.svc.OffloadBingeEpisodes(ctx, wrong)
	if err != nil || res.Started || res.Waiting == "" {
		t.Fatalf("a file the plan did not decide on: %+v %v", res, err)
	}
	if _, err := f.db.OffloadOperationByRequest(ctx, BingeOffloadRequestID(wrong)); err == nil {
		t.Fatal("nothing is stored for a refused plan offload")
	}

	o := BingeOffload{PlanID: plan, ItemID: show.ID, EpisodeID: ep1, Episodes: []int64{ep1}, FileIDs: []int64{fid1}}
	res, err = f.svc.OffloadBingeEpisodes(ctx, o)
	if err != nil || !res.Started {
		t.Fatalf("the plan's own file: %+v %v", res, err)
	}
	op, err := f.db.OffloadOperationByRequest(ctx, BingeOffloadRequestID(o))
	if err != nil || op.Scope != "episode" || op.FilesTotal != 1 {
		t.Fatalf("an episode-scope Offload of one file: %+v %v", op, err)
	}
	f.wait(t, op.ID)
	if got := mustItem(t, f.db, show.ID); !got.Seasons[0].Episodes[0].Offloaded() || got.Seasons[0].Episodes[1].Offloaded() {
		t.Fatal("E1 is offloaded, E2 is not")
	}

	// Idempotent: the same files never start a second Offload.
	if res, err := f.svc.OffloadBingeEpisodes(ctx, o); err != nil || res.Started || !res.Exists {
		t.Fatalf("again: %+v %v", res, err)
	}
	// Nothing queued is left to stop.
	if err := f.svc.StopQueuedBingeOffloads(ctx, plan); err != nil {
		t.Fatal(err)
	}
}

// The request id follows the plan and the files, in any order.
func TestBingeOffloadRequestID(t *testing.T) {
	a := BingeOffloadRequestID(BingeOffload{PlanID: 4, ItemID: 9, EpisodeID: 1, FileIDs: []int64{3, 2}})
	b := BingeOffloadRequestID(BingeOffload{PlanID: 4, ItemID: 9, EpisodeID: 1, FileIDs: []int64{2, 3}})
	c := BingeOffloadRequestID(BingeOffload{PlanID: 4, ItemID: 9, EpisodeID: 1, FileIDs: []int64{2, 4}})
	if a != b || a == c || a[:len(BingeOffloadRequestPrefix(4))] != BingeOffloadRequestPrefix(4) {
		t.Fatalf("ids: %s %s %s", a, b, c)
	}
}
