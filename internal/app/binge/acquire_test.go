package binge

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/app/acquisition"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// fakeAcquirer stands in for the acquisition service: it records what the
// target worker asks and answers what the test set.
type fakeAcquirer struct {
	mu        sync.Mutex
	floor     bool
	asked     []acquisition.BingeTarget
	answer    func(acquisition.BingeTarget) (acquisition.BingeOutcome, error)
	cancelled []int64
	wanted    int
	// prioritized records each ReconcileBingePriorities plan id (0: all);
	// hang, when set, blocks each call until it is closed (an unreachable
	// Runner).
	prioritized []int64
	hang        chan struct{}
	// Offloads: each started one is stored as a queued Offload under its
	// request id, as StartOffload would.
	db          *sqlite.DB
	offloads    []acquisition.BingeOffload
	unavailable string // Cinema would drop the watch history
}

func (f *fakeAcquirer) OffloadBingeEpisodes(ctx context.Context, o acquisition.BingeOffload) (acquisition.BingeOffloadOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	base := acquisition.BingeOffloadRequestID(o)
	id := base
	if last, err := f.db.LatestOffloadRequestedAs(ctx, base); err == nil {
		if sqlite.OffloadOpen(last.State) || acquisition.BingeOffloadSettled(last) {
			return acquisition.BingeOffloadOutcome{Exists: true}, nil
		}
		id = fmt.Sprintf("%s:r%d", base, len(f.offloads)+1) // a retry (no backoff here)
	}
	if _, err := f.db.W.ExecContext(ctx, `INSERT INTO offload_operations(operation_id,request_id,fingerprint,state,media_item_id,scope,created_at,updated_at)
 VALUES(?,?,'fp','queued',?,'episode',?,0)`, id, id, o.ItemID, len(f.offloads)+1); err != nil {
		return acquisition.BingeOffloadOutcome{}, err
	}
	f.offloads = append(f.offloads, o)
	return acquisition.BingeOffloadOutcome{Started: true}, nil
}

func (f *fakeAcquirer) QueuedBingeOffloads(ctx context.Context, planID int64) ([]sqlite.OffloadOperation, error) {
	return f.db.QueuedOffloadsOnlyRequestedAs(ctx, acquisition.BingeOffloadRequestPrefix(planID), acquisition.BingeRequestPrefix)
}

func (f *fakeAcquirer) CancelBingeOffloads(ctx context.Context, prefix, reason string, review bool) (int64, error) {
	return f.db.CancelOffloadsOnlyRequestedAs(ctx, prefix, acquisition.BingeRequestPrefix, acquisition.BingeCancelReason+reason, review)
}

func (f *fakeAcquirer) BingeOffloadUnavailable(context.Context) (string, bool) {
	return f.unavailable, f.unavailable != ""
}

func (f *fakeAcquirer) AcquireBingeTarget(_ context.Context, t acquisition.BingeTarget) (acquisition.BingeOutcome, error) {
	f.mu.Lock()
	f.asked = append(f.asked, t)
	answer := f.answer
	f.mu.Unlock()
	if answer == nil {
		return acquisition.BingeOutcome{FullPass: true}, nil
	}
	return answer(t)
}
func (f *fakeAcquirer) CancelBingeDownloads(_ context.Context, planID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelled = append(f.cancelled, planID)
	return nil
}
func (f *fakeAcquirer) ReconcileBingePriorities(ctx context.Context, planID int64) error {
	f.mu.Lock()
	f.prioritized = append(f.prioritized, planID)
	hang := f.hang
	f.mu.Unlock()
	if hang != nil {
		select {
		case <-hang:
		case <-ctx.Done():
		}
	}
	return nil
}
func (f *fakeAcquirer) StoreBelowFloor(context.Context, int64) bool { return f.floor }
func (f *fakeAcquirer) InvalidateWanted() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.wanted++
}

// longShow creates a returning ten-episode season, all aired, nothing on
// disk, in a library root.
func longShow(t *testing.T, db *sqlite.DB) (int64, int64) {
	t.Helper()
	root, err := db.AddRootFolder(t.Context(), t.TempDir(), domain.KindMixed)
	if err != nil {
		t.Fatal(err)
	}
	var eps []domain.Episode
	for e := 1; e <= 10; e++ {
		eps = append(eps, domain.Episode{SeasonNumber: 1, EpisodeNumber: e, AirDate: fmt.Sprintf("2025-01-%02d", e)})
	}
	eps = append(eps, domain.Episode{SeasonNumber: 1, EpisodeNumber: 11, AirDate: "2099-01-01"})
	id, err := db.CreateMediaItem(t.Context(), domain.MediaItem{
		Kind: domain.KindSeries, Title: "Long", Status: "Returning Series", IDs: domain.ExternalIDs{TMDB: 9},
		RootFolderID: root.ID, QualityProfileID: 1, Monitored: true, Monitor: domain.MonitorBinge,
		Seasons: []domain.Season{{Number: 1, Episodes: eps}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return id, root.ID
}

func withAcquirer(c *clockSvc) *fakeAcquirer {
	f := &fakeAcquirer{db: c.db}
	c.SetAcquisition(f)
	return f
}

// approveWith approves sam's plan (from S1E1) with the budget in episodes.
func (c *clockSvc) approveWith(t *testing.T, item int64, episodes int64, extra ...Person) domain.BingePlan {
	t.Helper()
	return c.approveBudget(t, item, func(est int64) int64 { return episodes * est }, extra...)
}

// approveBudget approves sam's plan with the budget budget(estimate).
func (c *clockSvc) approveBudget(t *testing.T, item int64, budget func(int64) int64, extra ...Person) domain.BingePlan {
	t.Helper()
	plan, err := c.Start(t.Context(), StartRequest{Person: Person{Issuer: issuer, UserID: "sam", Name: "sam"}, ItemID: item, TmdbID: 9,
		Invitations: len(extra)})
	if err != nil {
		t.Fatal(err)
	}
	est := c.episodeEstimate(t.Context(), plan)
	if _, err := c.Approve(t.Context(), plan.ID, ApproveInput{BudgetBytes: budget(est)}, "Paul"); err != nil {
		t.Fatal(err)
	}
	for i, p := range extra {
		if _, err := c.Join(t.Context(), JoinRequest{Person: p, PlanID: plan.ID, Invitation: fmt.Sprintf("inv%d", i),
			From: &Ep{Season: 1, Episode: 5}}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.db.GetBingePlan(t.Context(), plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func targetsOf(t *testing.T, db *sqlite.DB, planID int64) map[Ep]sqlite.BingeTarget {
	t.Helper()
	ts, err := db.BingeTargets(t.Context(), planID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[Ep]sqlite.BingeTarget{}
	for _, x := range ts {
		out[Ep{Season: x.Season, Episode: x.Episode}] = x
	}
	return out
}

func live(ts map[Ep]sqlite.BingeTarget) []int {
	var out []int
	for e := 1; e <= 11; e++ {
		if x, ok := ts[Ep{Season: 1, Episode: e}]; ok && x.Live() {
			out = append(out, e)
		}
	}
	return out
}

func watch(t *testing.T, c *clockSvc, item int64, user string, episode int64, seq int64) {
	t.Helper()
	if _, err := c.db.ApplyPlurxWatchEvent(t.Context(), sqlite.PlurxWatchEvent{Kind: sqlite.WatchWatched, MediaItemID: item,
		Issuer: issuer, UserID: user, Season: 1, Episode: episode, At: c.at, Seq: seq, Source: "playback"}); err != nil {
		t.Fatal(err)
	}
}

// grab inserts a plan grab for a target the way acquisition's Grab does.
func grab(t *testing.T, db *sqlite.DB, plan domain.BingePlan, target sqlite.BingeTarget, episode int, size int64) sqlite.Download {
	t.Helper()
	want := fmt.Sprintf("episode:%d:%d:%d", plan.MediaItemID, target.Season, episode)
	if episode == 0 {
		want = fmt.Sprintf("season:%d:%d", plan.MediaItemID, target.Season)
	}
	dl, err := db.InsertBingeDownload(t.Context(), sqlite.Download{MediaItemID: plan.MediaItemID, WantableIDs: []string{want},
		Season: target.Season, ReleaseTitle: fmt.Sprintf("Long.S01E%02d.1080p.WEB-DL-G", target.Episode), Size: size,
		State: "downloading", Intent: "automatic"}, plan.ID, target.ID, target.Season, episode, target.Priority)
	if err != nil {
		t.Fatal(err)
	}
	return dl
}

// §3, §6: the window is admitted in the core's order while usage plus the
// next episode's expected size fits the budget; the rest waits for space.
func TestAdmissionFollowsTheWindowWithinTheBudget(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 2)
	if got := live(targetsOf(t, db, plan.ID)); fmt.Sprint(got) != "[1 2]" {
		t.Fatalf("budget of two admits E1 and E2 of the window E1-E3: %v", got)
	}
	if plan.Waiting != WaitingSpace {
		t.Fatalf("E3 waits for space: %q", plan.Waiting)
	}
	if acq.wanted == 0 {
		t.Fatal("new targets change what the show wants: the wanted index is invalidated")
	}
	// A larger budget is the owner's re-approval; the window fills.
	big := 5 * c.episodeEstimate(t.Context(), plan)
	if _, err := c.Update(t.Context(), plan.ID, UpdateInput{BudgetBytes: &big}); err != nil {
		t.Fatal(err)
	}
	p, _ := c.reconcile(t, plan.ID)
	if got := live(targetsOf(t, db, plan.ID)); fmt.Sprint(got) != "[1 2 3]" || p.Waiting != "" {
		t.Fatalf("the whole window, nothing waiting: %v %q", got, p.Waiting)
	}
}

// §6 (decided during build): at the budget only the next episode of the
// member the trail waits for is still admitted; the lead's next episode
// waits, so the lead stalls (§3) and never creeps past the budget.
func TestOnlyTheTrailsNextEpisodeIsAdmittedOverBudget(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	// Half an episode: nothing fits within the budget.
	plan := c.approveBudget(t, item, func(est int64) int64 { return est / 2 }, Person{Issuer: issuer, UserID: "alex", Name: "alex"})
	p, _ := c.reconcile(t, plan.ID)
	if got := live(targetsOf(t, db, plan.ID)); fmt.Sprint(got) != "[1]" {
		t.Fatalf("only sam's E1 (the trail's next), not alex's E5 (the lead's): %v", got)
	}
	if p.Waiting == "" {
		t.Fatal("the rest of the window waits")
	}
}

// §6: at the store's floor nothing is admitted, not even a next episode.
func TestTheFloorStopsEveryAdmission(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	acq.floor = true
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	if got := live(targetsOf(t, db, plan.ID)); len(got) != 0 || plan.Waiting != WaitingFloor {
		t.Fatalf("below the floor: %v %q", got, plan.Waiting)
	}
	acq.floor = false
	if p, _ := c.reconcile(t, plan.ID); p.Waiting != "" || fmt.Sprint(live(targetsOf(t, db, plan.ID))) != "[1 2 3]" {
		t.Fatalf("above the floor again: %q", p.Waiting)
	}
}

// §3: when the window moves on, targets behind it are retired, never
// cancelled; a grab in flight keeps going and counts toward the budget.
func TestRetiringKeepsTheGrabInFlight(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	ts := targetsOf(t, db, plan.ID)
	dl := grab(t, db, plan, ts[Ep{Season: 1, Episode: 1}], 1, 3<<30)
	watch(t, c, item, "sam", 1, 1)
	watch(t, c, item, "sam", 2, 2)
	c.reconcile(t, plan.ID)
	ts = targetsOf(t, db, plan.ID)
	e1 := ts[Ep{Season: 1, Episode: 1}]
	if e1.State != sqlite.BingeTargetRetired || e1.DownloadID != dl.ID {
		t.Fatalf("E1 retired with its grab: %+v", e1)
	}
	if got := live(ts); fmt.Sprint(got) != "[3 4 5]" {
		t.Fatalf("the window moved to E3-E5: %v", got)
	}
	got, _ := db.GetDownload(t.Context(), dl.ID)
	if got.State != "downloading" {
		t.Fatalf("the retired target's grab is not cancelled: %s", got.State)
	}
	v, err := c.Get(t.Context(), plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	if v.UsageBytes != 3<<30 {
		t.Fatalf("the grab in flight counts toward the budget: %d", v.UsageBytes)
	}
}

// §8: a failed grab is retried by its target with backoff, never sent to
// review; after the first full pass finds no episode release a pack may be
// tried, and one that never fits shows pack_over_budget.
func TestFailedGrabRetriesAndThePackRule(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item, _ := longShow(t, db)
	// The whole window fits, so the only thing it can wait for is a pack.
	plan := c.approveWith(t, item, 3)
	ts := targetsOf(t, db, plan.ID)
	dl := grab(t, db, plan, ts[Ep{Season: 1, Episode: 1}], 1, 1<<30)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE downloads SET state='failed', error='bad par2' WHERE id=?`, dl.ID); err != nil {
		t.Fatal(err)
	}
	c.reconcile(t, plan.ID)
	e1 := targetsOf(t, db, plan.ID)[Ep{Season: 1, Episode: 1}]
	if e1.State != sqlite.BingeTargetRetrying || e1.Attempts != 1 || e1.DownloadID != 0 || e1.LastError != "bad par2" ||
		!e1.NextAt.Equal(c.at.Add(5*time.Minute)) {
		t.Fatalf("failed grab: retry in 5 minutes: %+v", e1)
	}
	// Only E1 matters here; the other targets are not due for a day.
	if _, err := db.W.ExecContext(t.Context(), `UPDATE binge_targets SET next_at=? WHERE plan_id=? AND episode>1`,
		c.at.Add(24*time.Hour).UnixMilli(), plan.ID); err != nil {
		t.Fatal(err)
	}
	// Not due yet.
	if err := c.ProcessTargets(t.Context()); err != nil || len(acq.asked) != 0 {
		t.Fatalf("not due: %v %d", err, len(acq.asked))
	}
	c.at = c.at.Add(5 * time.Minute)
	acq.answer = func(acquisition.BingeTarget) (acquisition.BingeOutcome, error) {
		return acquisition.BingeOutcome{FullPass: true}, nil // nothing found
	}
	if err := c.ProcessTargets(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(acq.asked) != 1 || acq.asked[0].AllowPack {
		t.Fatalf("the first pass is exact episodes only: %+v", acq.asked)
	}
	e1 = targetsOf(t, db, plan.ID)[Ep{Season: 1, Episode: 1}]
	if !e1.EpisodeSearched || e1.State != sqlite.BingeTargetRetrying || e1.NextAt.After(c.at) {
		t.Fatalf("a full pass with nothing found allows a pack, at once: %+v", e1)
	}
	acq.answer = func(t acquisition.BingeTarget) (acquisition.BingeOutcome, error) {
		return acquisition.BingeOutcome{FullPass: true, PackOverBudget: true}, nil
	}
	if err := c.ProcessTargets(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(acq.asked) != 2 || !acq.asked[1].AllowPack || acq.asked[1].PackBudget < 0 {
		t.Fatalf("the pack pass carries the remaining budget: %+v", acq.asked)
	}
	if p, _ := c.reconcile(t, plan.ID); p.Waiting != WaitingPackOverBudget {
		t.Fatalf("no pack fits: %q", p.Waiting)
	}
}

// §7: ending a plan cancels its grabs not yet downloaded, retires its
// targets and clears its id from its files; the show stays binge and wants
// nothing more.
func TestEndingReleasesTargetsAndFiles(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	res, err := db.W.ExecContext(t.Context(), `INSERT INTO media_files(media_item_id,path,size,added_at,binge_plan_id) VALUES(?,?,?,0,?)`,
		item, "/tv/long/e1.mkv", 1<<30, plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := res.LastInsertId()
	if _, err := c.End(t.Context(), plan.ID); err != nil {
		t.Fatal(err)
	}
	if len(acq.cancelled) != 1 || acq.cancelled[0] != plan.ID {
		t.Fatalf("the plan's grabs are cancelled: %v", acq.cancelled)
	}
	if got := live(targetsOf(t, db, plan.ID)); len(got) != 0 {
		t.Fatalf("every target retired: %v", got)
	}
	var pid any
	if err := db.R.QueryRowContext(t.Context(), `SELECT binge_plan_id FROM media_files WHERE id=?`, fid).Scan(&pid); err != nil || pid != nil {
		t.Fatalf("plan id cleared: %v %v", pid, err)
	}
	if mode, _ := db.MediaItemMonitor(t.Context(), item); mode != domain.MonitorBinge {
		t.Fatalf("the show stays binge: %q", mode)
	}
	if got, _ := db.BingeEpisodes(t.Context(), item); len(got) != 0 {
		t.Fatalf("an ended plan admits nothing: %v", got)
	}
}

// §6, §11: an owner-offloaded episode inside a member's window is listed by
// the approval and re-acquired; one offloaded later, unlisted, is not.
func TestOwnerOffloadedEpisodesNeedTheApproval(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE episodes SET offloaded_at=1 WHERE media_item_id=? AND episode_number=2`, item); err != nil {
		t.Fatal(err)
	}
	plan := c.approveWith(t, item, 10)
	v, err := c.Get(t.Context(), plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(v.Reacquire) != "[{1 2}]" {
		t.Fatalf("the approval lists E2: %v", v.Reacquire)
	}
	if got := live(targetsOf(t, db, plan.ID)); fmt.Sprint(got) != "[1 2 3]" {
		t.Fatalf("E2 is re-acquired: %v", got)
	}
	// E4 offloaded by the owner after approval: never re-acquired by the plan.
	if _, err := db.W.ExecContext(t.Context(), `UPDATE episodes SET offloaded_at=1 WHERE media_item_id=? AND episode_number=4`, item); err != nil {
		t.Fatal(err)
	}
	watch(t, c, item, "sam", 1, 1)
	c.reconcile(t, plan.ID)
	if got := live(targetsOf(t, db, plan.ID)); fmt.Sprint(got) != "[2 3]" {
		t.Fatalf("unlisted E4 stays offloaded: %v", got)
	}
}

// §6 amended: opening a plan freezes the show's owner-offloaded episodes as
// approved; a joiner brings those back, never one offloaded after opening.
func TestOpeningFreezesOwnerOffloadedEpisodes(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE episodes SET offloaded_at=1 WHERE media_item_id=? AND episode_number=2`, item); err != nil {
		t.Fatal(err)
	}
	d, err := c.Defaults(t.Context(), 9, 0, 0)
	if err != nil || fmt.Sprint(d.Offloaded) != "[{1 2}]" {
		t.Fatalf("the turn-on dialog lists E2: %v %v", d.Offloaded, err)
	}
	v, err := c.Open(t.Context(), OpenInput{TmdbID: 9, ApproveInput: ApproveInput{BudgetBytes: 10 << 30}}, "Paul")
	if err != nil {
		t.Fatal(err)
	}
	// E4 offloaded by the owner after opening: not on the frozen list.
	if _, err := db.W.ExecContext(t.Context(), `UPDATE episodes SET offloaded_at=1 WHERE media_item_id=? AND episode_number=4`, item); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Join(t.Context(), JoinRequest{Person: Person{Issuer: issuer, UserID: "sam", Name: "sam"}, PlanID: v.ID}); err != nil {
		t.Fatal(err)
	}
	if got := live(targetsOf(t, db, v.ID)); fmt.Sprint(got) != "[1 2 3]" {
		t.Fatalf("E2 comes back with the join: %v", got)
	}
	watch(t, c, item, "sam", 1, 1)
	c.reconcile(t, v.ID)
	if got := live(targetsOf(t, db, v.ID)); fmt.Sprint(got) != "[2 3]" {
		t.Fatalf("E4, offloaded after opening, stays offloaded: %v", got)
	}
}

// Contract §4.8: every episode has a state once acquisition exists.
func TestStatusEpisodeStates(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	// E1 on disk.
	ep1, _ := db.GetMediaItemFull(t.Context(), item)
	res, err := db.W.ExecContext(t.Context(), `INSERT INTO media_files(media_item_id,path,size,added_at) VALUES(?,?,?,0)`, item, "/tv/long/e1.mkv", 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := res.LastInsertId()
	if _, err := db.W.ExecContext(t.Context(), `INSERT INTO media_file_episodes(media_file_id,episode_id) VALUES(?,?)`, fid, ep1.Seasons[0].Episodes[0].ID); err != nil {
		t.Fatal(err)
	}
	plan := c.approveWith(t, item, 1)
	status := func() map[int]string {
		t.Helper()
		st, err := c.ShowStatus(t.Context(), item, 0, Person{Issuer: issuer, UserID: "sam"})
		if err != nil {
			t.Fatal(err)
		}
		out := map[int]string{}
		for _, e := range st["episodes"].([]map[string]any) {
			out[e["episode"].(int)] = e["state"].(string)
			if out[e["episode"].(int)] == "downloading" && e["progress"].(float64) != 0.5 {
				t.Fatalf("downloading carries progress: %v", e)
			}
		}
		return out
	}
	if got := status(); got[2] != "searching" || got[3] != "waiting_space" {
		t.Fatalf("admitted E2 searches, E3 waits for space: %v", got)
	}
	ts := targetsOf(t, db, plan.ID)
	dl := grab(t, db, plan, ts[Ep{Season: 1, Episode: 2}], 2, 1<<30)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE downloads SET progress=0.5 WHERE id=?`, dl.ID); err != nil {
		t.Fatal(err)
	}
	c.reconcile(t, plan.ID)
	states := status()
	want := map[int]string{1: "ready", 2: "downloading", 3: "waiting_space", 4: "not_in_window", 11: "not_aired"}
	for e, s := range want {
		if states[e] != s {
			t.Fatalf("E%d: %q, want %q (all %v)", e, states[e], s, states)
		}
	}
}

// §8: a grab that imports carries the plan id onto the file, and a target
// whose episode is on disk is ready (and acquired when the file carries
// this plan's id).
func TestReadyTargetsAreAcquiredFromPlanFiles(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	full, _ := db.GetMediaItemFull(t.Context(), item)
	res, err := db.W.ExecContext(t.Context(), `INSERT INTO media_files(media_item_id,path,size,added_at,binge_plan_id) VALUES(?,?,?,0,?)`,
		item, "/tv/long/e1.mkv", 2<<30, plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := res.LastInsertId()
	if _, err := db.W.ExecContext(t.Context(), `INSERT INTO media_file_episodes(media_file_id,episode_id) VALUES(?,?)`, fid, full.Seasons[0].Episodes[0].ID); err != nil {
		t.Fatal(err)
	}
	c.reconcile(t, plan.ID)
	e1 := targetsOf(t, db, plan.ID)[Ep{Season: 1, Episode: 1}]
	if e1.State != sqlite.BingeTargetReady || !e1.Acquired {
		t.Fatalf("E1 ready and acquired: %+v", e1)
	}
	if v, _ := c.Get(t.Context(), plan.ID); v.UsageBytes != 2<<30 {
		t.Fatalf("usage counts the plan's files on disk: %d", v.UsageBytes)
	}
	if got, _ := db.BingeEpisodes(t.Context(), item); got[full.Seasons[0].Episodes[0].ID] != sqlite.BingeTargetReady {
		t.Fatalf("ready is no longer acquiring: %v", got)
	}
}

// Contract §4.8: Cinema's admin flag widens only binge_end and what
// binge_status shows; an admin's join is still a request the owner decides.
func TestTheAdminFlagDecidesNothingButEndAndVisibility(t *testing.T) {
	c, db := newService(t)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	joined, err := c.Join(t.Context(), JoinRequest{Person: Person{Issuer: issuer, UserID: "boss", Name: "boss", Admin: true}, PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}
	members, _ := db.BingeMembers(t.Context(), joined.ID)
	for _, m := range members {
		if m.UserID == "boss" && m.State != "pending" {
			t.Fatalf("an admin's join waits for the owner: %s", m.State)
		}
	}
}

// Review MUST 1: the trail's next episode is admitted even when the lead's
// lookahead, earlier in admission order, already filled the budget.
func TestTheTrailsNextEpisodeIsReachedAfterTheLeadFillsTheBudget(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	plan, err := c.Start(t.Context(), StartRequest{Person: Person{Issuer: issuer, UserID: "sam", Name: "sam"}, ItemID: item, TmdbID: 9, Invitations: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Join(t.Context(), JoinRequest{Person: Person{Issuer: issuer, UserID: "alex", Name: "alex"}, PlanID: plan.ID,
		Invitation: "inv0", From: &Ep{Season: 1, Episode: 5}}); err != nil {
		t.Fatal(err)
	}
	est := c.episodeEstimate(t.Context(), plan)
	if _, err := c.Approve(t.Context(), plan.ID, ApproveInput{BudgetBytes: 2 * est}, "Paul"); err != nil {
		t.Fatal(err)
	}
	got := live(targetsOf(t, db, plan.ID))
	t.Logf("admitted %v", got)
	if len(got) == 0 || got[0] != 1 {
		t.Fatalf("sam's E1 (the trail's next) is admitted whatever the lead took: %v", got)
	}
	if len(got) > 3 {
		t.Fatalf("the budget still bounds the rest: %v", got)
	}
}

// Review 4: each live target carries the largest exact-episode release it
// may grab: the budget's room, or twice the expected size when larger.
func TestTargetsCarryTheirReleaseCap(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 3)
	est := c.episodeEstimate(t.Context(), plan)
	for e, x := range targetsOf(t, db, plan.ID) {
		if x.Live() && x.MaxBytes != 2*est {
			t.Fatalf("%v: cap %d, want %d (room of one episode, raised to twice the estimate)", e, x.MaxBytes, 2*est)
		}
	}
	if got := episodeCap(10*est, 2*est, est); got != 8*est {
		t.Fatalf("room wins when larger: %d", got)
	}
	if got := episodeCap(est, 5*est, est); got != 2*est {
		t.Fatalf("over the budget: twice the estimate, never unbounded: %d", got)
	}
	if got := episodeCap(0, 5*est, est); got != -1 {
		t.Fatalf("no budget, no cap: %d", got)
	}
}

// Review 3: at the store's floor the worker waits as floor and spends no
// attempt; the plan says floor.
func TestTheWorkerWaitsAtTheFloorWithoutSpendingAttempts(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	acq.answer = func(acquisition.BingeTarget) (acquisition.BingeOutcome, error) {
		return acquisition.BingeOutcome{Floor: true, Reason: "below the floor"}, nil
	}
	if err := c.ProcessTargets(t.Context()); err != nil {
		t.Fatal(err)
	}
	e1 := targetsOf(t, db, plan.ID)[Ep{Season: 1, Episode: 1}]
	if e1.Waiting != WaitingFloor || e1.Attempts != 0 || !e1.NextAt.Equal(c.at.Add(floorWait)) {
		t.Fatalf("floor: %+v", e1)
	}
	if p, _ := c.reconcile(t, plan.ID); p.Waiting != WaitingFloor {
		t.Fatalf("plan waiting: %q", p.Waiting)
	}
	// The next search's finding replaces it.
	c.at = c.at.Add(floorWait)
	acq.answer = nil
	if err := c.ProcessTargets(t.Context()); err != nil {
		t.Fatal(err)
	}
	if e1 = targetsOf(t, db, plan.ID)[Ep{Season: 1, Episode: 1}]; e1.Waiting != "" {
		t.Fatalf("waiting reset: %q", e1.Waiting)
	}
}

// Review 5: a held or parked grab is still in flight (the planner's
// predicate), and a target found covered again and again backs off.
func TestHeldGrabsStayInFlightAndCoveredBacksOff(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	ts := targetsOf(t, db, plan.ID)
	dl := grab(t, db, plan, ts[Ep{Season: 1, Episode: 1}], 1, 1<<30)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE downloads SET state='held' WHERE id=?`, dl.ID); err != nil {
		t.Fatal(err)
	}
	c.reconcile(t, plan.ID)
	if e1 := targetsOf(t, db, plan.ID)[Ep{Season: 1, Episode: 1}]; e1.State != sqlite.BingeTargetDownloading || e1.DownloadID != dl.ID {
		t.Fatalf("a held grab keeps its target: %+v", e1)
	}
	acq.answer = func(acquisition.BingeTarget) (acquisition.BingeOutcome, error) {
		return acquisition.BingeOutcome{Covered: true}, nil
	}
	if err := c.ProcessTargets(t.Context()); err != nil {
		t.Fatal(err)
	}
	e2 := targetsOf(t, db, plan.ID)[Ep{Season: 1, Episode: 2}]
	if e2.Attempts != 1 || !e2.NextAt.Equal(c.at.Add(backoff(1))) {
		t.Fatalf("covered backs off: %+v", e2)
	}
}

// Review 6: a failed plan grab's release is blocklisted for the show; an
// import the library refused at the destination stops the target with
// library_blocked instead.
func TestFailedGrabsAreBlocklistedAndLibraryBlocksStopTheTarget(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	ts := targetsOf(t, db, plan.ID)
	bad := grab(t, db, plan, ts[Ep{Season: 1, Episode: 1}], 1, 1<<30)
	blocked := grab(t, db, plan, ts[Ep{Season: 1, Episode: 2}], 2, 1<<30)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE downloads SET state='failed', error='corrupt', source_guid='g1', source_indexer_id=1, runner_blames_release=1 WHERE id=?`, bad.ID); err != nil {
		t.Fatal(err)
	}
	// A client failure the release is not blamed for: retried, never
	// blocklisted.
	outage := grab(t, db, plan, ts[Ep{Season: 1, Episode: 3}], 3, 1<<30)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE downloads SET state='failed', error='client unreachable', source_guid='g3', source_indexer_id=1 WHERE id=?`, outage.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W.ExecContext(t.Context(), `UPDATE downloads SET state='failed', error=? WHERE id=?`,
		"publication import_failed: the library blocks the destination; nothing importable", blocked.ID); err != nil {
		t.Fatal(err)
	}
	p, _ := c.reconcile(t, plan.ID)
	if _, listed, err := db.ReleaseIdentityBlocklistReason(t.Context(), item, 1, "g1"); err != nil || !listed {
		t.Fatalf("the failed release is blocklisted: %v %v", listed, err)
	}
	if _, listed, err := db.ReleaseIdentityBlocklistReason(t.Context(), item, 1, "g3"); err != nil || listed {
		t.Fatalf("a client failure blocklists nothing: %v %v", listed, err)
	}
	if e3 := targetsOf(t, db, plan.ID)[Ep{Season: 1, Episode: 3}]; e3.State != sqlite.BingeTargetRetrying {
		t.Fatalf("E3 retries: %+v", e3)
	}
	if listed, _ := db.IsBlocklisted(t.Context(), blocked.ReleaseTitle, blocked.Indexer); listed {
		t.Fatal("a library-blocked import blocklists nothing")
	}
	ts = targetsOf(t, db, plan.ID)
	if e1 := ts[Ep{Season: 1, Episode: 1}]; e1.State != sqlite.BingeTargetRetrying || e1.Waiting != "" {
		t.Fatalf("E1 retries: %+v", e1)
	}
	e2 := ts[Ep{Season: 1, Episode: 2}]
	if e2.Waiting != WaitingLibraryBlocked || !e2.NextAt.Equal(c.at.Add(libraryBlockedWait)) {
		t.Fatalf("E2 stops: %+v", e2)
	}
	if p.Waiting != WaitingLibraryBlocked {
		t.Fatalf("plan waiting: %q", p.Waiting)
	}
}

// An import that found nothing importable (not library-blocked) blocklists
// the release even without an indexer identity, by title.
func TestAFailedImportBlocklistsByTitle(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	ts := targetsOf(t, db, plan.ID)
	dl := grab(t, db, plan, ts[Ep{Season: 1, Episode: 1}], 1, 1<<30)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE downloads SET state='failed', error=? WHERE id=?`,
		"publication import_failed: nothing importable: sample only", dl.ID); err != nil {
		t.Fatal(err)
	}
	c.reconcile(t, plan.ID)
	if listed, err := db.IsBlocklisted(t.Context(), dl.ReleaseTitle, dl.Indexer); err != nil || !listed {
		t.Fatalf("blocklisted by title: %v %v", listed, err)
	}
}

// A reconcile never rewrites a target the worker has claimed, so the
// worker's result write still applies.
func TestReconcileLeavesAClaimedTargetToTheWorker(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 3)
	e1 := targetsOf(t, db, plan.ID)[Ep{Season: 1, Episode: 1}]
	claimed, ok, err := db.ClaimBingeTarget(t.Context(), e1, c.at.Add(searchLease))
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	// The budget changes, so every other target's cap is rewritten.
	big := 9 * c.episodeEstimate(t.Context(), plan)
	if _, err := c.Update(t.Context(), plan.ID, UpdateInput{BudgetBytes: &big}); err != nil {
		t.Fatal(err)
	}
	c.reconcile(t, plan.ID)
	claimed.Attempts, claimed.EpisodeSearched = 1, true
	if ok, err := db.UpdateBingeTarget(t.Context(), claimed); err != nil || !ok {
		t.Fatalf("the worker's write still applies: %v %v", ok, err)
	}
}

// A file cut short can be a transfer that stopped: the plan's grab is tried
// again, and nothing is blocklisted.
func TestACutShortImportBlocklistsNothing(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	ts := targetsOf(t, db, plan.ID)
	dl := grab(t, db, plan, ts[Ep{Season: 1, Episode: 1}], 1, 1<<30)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE downloads SET state='failed', error=? WHERE id=?`,
		"publication import_failed: nothing importable: e1.mkv: "+mediainfo.TruncatedReasonPrefix+": 1 GB never arrived", dl.ID); err != nil {
		t.Fatal(err)
	}
	c.reconcile(t, plan.ID)
	if listed, err := db.IsBlocklisted(t.Context(), dl.ReleaseTitle, dl.Indexer); err != nil || listed {
		t.Fatalf("blocklisted: %v %v", listed, err)
	}
	if got := targetsOf(t, db, plan.ID)[Ep{Season: 1, Episode: 1}]; got.State != sqlite.BingeTargetRetrying {
		t.Fatalf("the target is tried again: %+v", got)
	}
}
