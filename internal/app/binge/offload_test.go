package binge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/app/acquisition"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// groupsOf renders season-1 groups as "1 2" (two offloads) or "1+2" (one
// offload of two episodes sharing a file).
func groupsOf(o Offloads) string {
	var gs []string
	for _, g := range o.Groups {
		var es []string
		for _, e := range g.Episodes {
			es = append(es, fmt.Sprint(e.Episode))
		}
		gs = append(gs, strings.Join(es, "+"))
	}
	return strings.Join(gs, " ")
}

func syncOf(o Offloads) string {
	var es []int
	for e := range o.Sync {
		es = append(es, e.Episode)
	}
	slices.Sort(es)
	return strings.Trim(fmt.Sprint(es), "[]")
}

func pfile(id int64, plan bool, eps ...Ep) PlanFile {
	return PlanFile{ID: id, Plan: plan, Episodes: eps}
}

func snapOf(at time.Time, eps ...Ep) Snapshot {
	s := Snapshot{ReceivedAt: at, Watched: map[Ep]bool{}}
	for _, e := range eps {
		s.Watched[e] = true
	}
	return s
}

// ADR 0033 §5: an episode goes only when the plan acquired every file of it,
// everyone required watched it, it is keep_after behind the trail, the wait
// passed, nobody holds it, a fresh snapshot agrees, and every episode on its
// files qualifies.
func TestOffloads(t *testing.T) {
	eps := season(1, 6)
	for i := range 4 {
		eps[i].Ready = true // E1-E4 on disk
	}
	files := []PlanFile{pfile(1, true, ep(1, 1)), pfile(2, true, ep(1, 2)), pfile(3, true, ep(1, 3)), pfile(4, true, ep(1, 4))}
	a := member("a", watched(day, through(1, 3)...)) // next E4, trail E3: E1 and E2 may go
	fresh := map[string]Snapshot{"a": snapOf(ago(10*time.Minute), through(1, 3)...)}

	marked := watched(day, through(1, 3)...)
	marked[ep(1, 2)] = Watch{Watched: ago(30 * time.Minute), Source: "mark"}
	rewatch := watched(day, through(1, 3)...)
	rewatch[ep(1, 1)] = Watch{Watched: ago(2 * day), Started: ago(time.Hour), Source: "playback"}
	paused := a
	paused.State = MemberPaused
	b := member("b", watched(day, through(1, 3)...))
	// c watched E1 and E3, and skipped E2.
	skipW := watched(day, ep(1, 1), ep(1, 3))
	skipW[ep(1, 2)] = Watch{Skipped: ago(2 * day)}
	c := member("c", skipW)
	skipSnap := snapOf(ago(time.Minute), ep(1, 1), ep(1, 3))
	skipSnap.Skipped = map[Ep]bool{ep(1, 2): true}
	// d never watched E2 and moved past it more than skip_days ago.
	d := member("d", watched(30*day, ep(1, 1), ep(1, 3)))
	resuming := snapOf(ago(time.Minute), through(1, 3)...)
	resuming.InProgress = map[Ep]bool{ep(1, 1): true}
	// gone was part-way through E1 when they left or were removed.
	gone := func(state MemberState, started, left time.Duration) Member {
		m := member("z", map[Ep]Watch{ep(1, 1): {Started: ago(started)}})
		m.State, m.LeftAt = state, ago(left)
		if state == MemberLeft {
			m.GoneAt = m.LeftAt
		}
		return m
	}
	finished := gone(MemberDeclined, 2*time.Hour, time.Hour)
	finished.Watches[ep(1, 1)] = Watch{Started: ago(2 * time.Hour), Watched: ago(time.Hour)}
	removedThenLeft := gone(MemberDeclined, 3*day, 2*day)
	removedThenLeft.GoneAt = ago(2 * time.Hour)
	askedBack := gone(MemberPending, time.Hour, time.Minute)
	askedBack.LeftAt, askedBack.GoneAt = time.Time{}, askedBack.LeftAt
	behind := member("b", watched(day, ep(1, 1)))
	// l joined at E3, having once begun E1.
	late := member("l", watched(day, ep(1, 3)))
	late.From = ep(1, 3)
	begun := snapOf(ago(time.Minute), ep(1, 3))
	begun.InProgress = map[Ep]bool{ep(1, 1): true}
	lostW := watched(30*day, ep(1, 1), ep(1, 3))
	lostW[ep(1, 2)] = Watch{Skipped: ago(40 * day)}
	lost := member("d", lostW)
	undoneW := watched(30*day, ep(1, 1), ep(1, 3))
	undoneW[ep(1, 2)] = Watch{Unwatched: ago(time.Hour)}
	undone := member("d", undoneW)

	tests := []struct {
		name    string
		members []Member
		files   []PlanFile
		holds   []Hold
		snaps   map[string]Snapshot
		want    string
		sync    string
		pending bool
	}{
		{name: "everything holds: E1 and E2 go, E3 is kept after the trail", members: []Member{a}, files: files, snaps: fresh, want: "1 2"},
		{name: "a member who has not watched holds the trail", members: []Member{a, behind}, files: files,
			snaps: map[string]Snapshot{"a": fresh["a"], "b": snapOf(ago(time.Minute), ep(1, 1))}},
		{name: "no snapshot: nothing goes", members: []Member{a}, files: files, sync: "1 2", pending: true},
		{name: "a stale snapshot: nothing goes", members: []Member{a}, files: files,
			snaps: map[string]Snapshot{"a": snapOf(ago(2*time.Hour), through(1, 3)...)}, sync: "1 2", pending: true},
		{name: "a snapshot that disagrees keeps that episode", members: []Member{a}, files: files,
			snaps: map[string]Snapshot{"a": snapOf(ago(time.Minute), ep(1, 1), ep(1, 3))}, want: "1", sync: "2", pending: true},
		{name: "one member's snapshot missing", members: []Member{a, b}, files: files, snaps: fresh, sync: "1 2", pending: true},
		{name: "the mark-watched wait has not passed", members: []Member{member("a", marked)}, files: files, snaps: fresh,
			want: "1", pending: true},
		{name: "a non-member's hold keeps it", members: []Member{a}, files: files, snaps: fresh,
			holds: []Hold{{Ref: "h", Ep: ep(1, 1), LastAt: ago(time.Hour)}}, want: "2", pending: true},
		{name: "a finished hold does not", members: []Member{a}, files: files, snaps: fresh,
			holds: []Hold{{Ref: "h", Ep: ep(1, 1), Finished: true, LastAt: ago(time.Hour)}}, want: "1 2"},
		{name: "a member's rewatch in progress keeps it", members: []Member{member("a", rewatch)}, files: files, snaps: fresh, want: "2"},
		{name: "the owner's file is never the plan's", members: []Member{a}, snaps: fresh, want: "2",
			files: []PlanFile{pfile(1, false, ep(1, 1)), pfile(2, true, ep(1, 2)), pfile(3, true, ep(1, 3))}},
		{name: "an owner copy beside the plan's file keeps the episode", members: []Member{a}, snaps: fresh, want: "2",
			files: append(slices.Clone(files), pfile(9, false, ep(1, 1)))},
		{name: "a multi-episode file goes whole", members: []Member{a}, snaps: fresh, want: "1+2",
			files: []PlanFile{pfile(12, true, ep(1, 1), ep(1, 2)), pfile(3, true, ep(1, 3))}},
		{name: "or not at all: E3 on it is kept after the trail", members: []Member{a}, snaps: fresh, want: "1",
			files: []PlanFile{pfile(1, true, ep(1, 1)), pfile(23, true, ep(1, 2), ep(1, 3))}},
		{name: "a special on the file keeps it", members: []Member{a}, snaps: fresh, want: "2",
			files: []PlanFile{pfile(1, true, ep(1, 1), Ep{}), pfile(2, true, ep(1, 2))}},
		{name: "a skip the snapshot lists lets it go", members: []Member{a, c}, files: files, want: "1 2",
			snaps: map[string]Snapshot{"a": fresh["a"], "c": skipSnap}},
		{name: "a skip taken back keeps it", members: []Member{a, c}, files: files, want: "1", sync: "2", pending: true,
			snaps: map[string]Snapshot{"a": fresh["a"], "c": snapOf(ago(time.Minute), ep(1, 1), ep(1, 3))}},
		{name: "a skip by time needs the later watch in the snapshot", members: []Member{a, d}, files: files, want: "1 2",
			snaps: map[string]Snapshot{"a": fresh["a"], "d": snapOf(ago(time.Minute), ep(1, 1), ep(1, 3))}},
		{name: "a skip by time whose later watch was taken back keeps it", members: []Member{a, d}, files: files, want: "1", sync: "2", pending: true,
			snaps: map[string]Snapshot{"a": fresh["a"], "d": snapOf(ago(time.Minute), ep(1, 1))}},
		{name: "a rewatch only the snapshot knows keeps it", members: []Member{a}, files: files, want: "2", sync: "1",
			snaps: map[string]Snapshot{"a": resuming}},
		{name: "one begun long ago and never finished, before their from, does not", members: []Member{a, late}, files: files, want: "1 2",
			snaps: map[string]Snapshot{"a": fresh["a"], "l": begun}},
		{name: "a skip no snapshot lists goes once it is due by time anyway", members: []Member{a, lost}, files: files, want: "1 2",
			snaps: map[string]Snapshot{"a": fresh["a"], "d": snapOf(ago(time.Minute), ep(1, 1), ep(1, 3))}},
		{name: "a skip taken back after skip_days waits again", members: []Member{a, undone}, files: files, pending: true,
			snaps: map[string]Snapshot{"a": fresh["a"], "d": snapOf(ago(time.Minute), ep(1, 1), ep(1, 3))}},
		{name: "someone who just left part-way through holds it", members: []Member{a, gone(MemberLeft, time.Hour, time.Minute)},
			files: files, snaps: fresh, want: "2", pending: true},
		{name: "until their own hold has had time to arrive", members: []Member{a, gone(MemberLeft, 3*time.Hour, 2*time.Hour)},
			files: files, snaps: fresh, want: "1 2"},
		{name: "someone the owner removed holds it while they are part-way through", members: []Member{a, gone(MemberDeclined, 3*day, 2*day)},
			files: files, snaps: fresh, want: "2", pending: true},
		{name: "until they leave in Cinema too", members: []Member{a, removedThenLeft}, files: files, snaps: fresh, want: "1 2"},
		{name: "asking to come back at once does not release it", members: []Member{a, askedBack},
			files: files, snaps: fresh, want: "2", pending: true},
		{name: "but not past 21 days", members: []Member{a, gone(MemberDeclined, 22*day, 21*day)}, files: files, snaps: fresh, want: "1 2"},
		{name: "nor once they finish", members: []Member{a, finished}, files: files, snaps: fresh, want: "1 2"},
		{name: "a plan with no active member offloads nothing", members: []Member{paused}, files: files, snaps: fresh},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Compute(input(eps, tt.members...)).Offloads(tt.files, tt.holds, tt.snaps)
			if groupsOf(got) != tt.want || syncOf(got) != tt.sync || got.Pending != tt.pending {
				t.Fatalf("groups %q sync %q pending %v; want %q %q %v", groupsOf(got), syncOf(got), got.Pending, tt.want, tt.sync, tt.pending)
			}
		})
	}
	whole := Compute(input(eps, a)).Offloads([]PlanFile{pfile(12, true, ep(1, 1), ep(1, 2))}, nil, fresh)
	if len(whole.Groups) != 1 || !slices.Equal(whole.Groups[0].Files, []int64{12}) {
		t.Fatalf("one offload of the shared file: %+v", whole.Groups)
	}
}

// planFile puts a file of the episode on disk carrying the plan's id (0: an
// owner's file) and returns its id.
func planFile(t *testing.T, db *sqlite.DB, item, plan int64, episode int) int64 {
	t.Helper()
	full, err := db.GetMediaItemFull(t.Context(), item)
	if err != nil {
		t.Fatal(err)
	}
	var epID int64
	for _, e := range full.Seasons[0].Episodes {
		if e.EpisodeNumber == episode {
			epID = e.ID
		}
	}
	var tag any
	if plan != 0 {
		tag = plan
	}
	res, err := db.W.ExecContext(t.Context(), `INSERT INTO media_files(media_item_id,path,size,added_at,binge_plan_id) VALUES(?,?,?,0,?)`,
		item, fmt.Sprintf("/tv/long/e%d.mkv", episode), int64(1)<<30, tag)
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := res.LastInsertId()
	if _, err := db.W.ExecContext(t.Context(), `INSERT INTO media_file_episodes(media_file_id,episode_id) VALUES(?,?)`, fid, epID); err != nil {
		t.Fatal(err)
	}
	return fid
}

// snapshot stores the user's binge_sync entry listing E1..En watched.
func (c *clockSvc) snapshot(t *testing.T, plan int64, user string, seq int64, n int) {
	t.Helper()
	var w [][2]int
	for e := 1; e <= n; e++ {
		w = append(w, [2]int{1, e})
	}
	if _, _, err := c.Sync(t.Context(), issuer, plan, []domain.BingeSyncEntry{{UserID: user, Seq: seq, Watched: w}}, c.at); err != nil {
		t.Fatal(err)
	}
}

func episodeState(t *testing.T, c *clockSvc, item int64, episode int) (string, any) {
	t.Helper()
	st, err := c.ShowStatus(t.Context(), item, 0, Person{Issuer: issuer, UserID: "sam"})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range st["episodes"].([]map[string]any) {
		if e["season"] == 1 && e["episode"] == episode {
			return e["state"].(string), e["reason"]
		}
	}
	t.Fatalf("no S01E%02d in %v", episode, st["episodes"])
	return "", nil
}

// §5: the reconcile pass offloads the plan's own files behind the trail
// through the acquisition service, once; an owner's file is never offloaded
// by the plan; the episodes are recorded as the plan's acquisitions.
func TestReconcileOffloadsBehindTheTrail(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	f1 := planFile(t, db, item, plan.ID, 1)
	planFile(t, db, item, 0, 2) // the owner's
	for e := 3; e <= 4; e++ {
		planFile(t, db, item, plan.ID, e)
	}
	for e := int64(1); e <= 3; e++ {
		watch(t, c, item, "sam", e, e)
	}
	c.snapshot(t, plan.ID, "sam", 3, 3)
	c.reconcile(t, plan.ID)
	if len(acq.offloads) != 1 || !slices.Equal(acq.offloads[0].FileIDs, []int64{f1}) || acq.offloads[0].PlanID != plan.ID {
		t.Fatalf("only E1 goes (E2 is the owner's, E3 is kept after the trail): %+v", acq.offloads)
	}
	if !targetsOf(t, db, plan.ID)[Ep{Season: 1, Episode: 1}].Acquired {
		t.Fatal("E1 is recorded as the plan's, so a backfill re-acquires it")
	}
	if s, r := episodeState(t, c, item, 3); s != "kept" || r != KeepAfter {
		t.Fatalf("E3: %s %v", s, r)
	}
	c.reconcile(t, plan.ID)
	if len(acq.offloads) != 1 {
		t.Fatalf("idempotent: %+v", acq.offloads)
	}
}

// §5, §10: without a binge_sync snapshot under an hour old that agrees,
// nothing is offloaded, and binge_status says why (kept, sync).
func TestOffloadWaitsForAFreshSnapshot(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	for e := 1; e <= 3; e++ {
		planFile(t, db, item, plan.ID, e)
	}
	for e := int64(1); e <= 3; e++ {
		watch(t, c, item, "sam", e, e)
	}
	c.reconcile(t, plan.ID)
	if len(acq.offloads) != 0 {
		t.Fatalf("no snapshot: %+v", acq.offloads)
	}
	if s, r := episodeState(t, c, item, 1); s != "kept" || r != KeepSync {
		t.Fatalf("E1: %s %v", s, r)
	}
	c.snapshot(t, plan.ID, "sam", 3, 3)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE binge_sync SET received_at=?`, c.at.Add(-2*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	c.reconcile(t, plan.ID)
	if len(acq.offloads) != 0 {
		t.Fatalf("a stale snapshot: %+v", acq.offloads)
	}
	c.snapshot(t, plan.ID, "sam", 3, 3)
	c.reconcile(t, plan.ID)
	if len(acq.offloads) != 2 {
		t.Fatalf("a fresh snapshot: E1 and E2 go: %+v", acq.offloads)
	}
}

// §5: leaving releases what only that person still needed, but not the
// episode they are watching at that moment.
func TestLeavingPartWayThroughKeepsTheEpisode(t *testing.T) {
	for _, removed := range []bool{false, true} {
		c, db := newService(t)
		acq := withAcquirer(c)
		item, _ := longShow(t, db)
		plan := c.approveWith(t, item, 10)
		for e := 1; e <= 3; e++ {
			planFile(t, db, item, plan.ID, e)
		}
		mia := Person{Issuer: issuer, UserID: "mia", Name: "mia"}
		if _, err := db.W.ExecContext(t.Context(), `INSERT INTO binge_members(plan_id,issuer,user_id,display_name,state,joined_by,joined_at,updated_at)
 VALUES(?,?,?,?,'active','approved',0,0)`, plan.ID, issuer, mia.UserID, mia.Name); err != nil {
			t.Fatal(err)
		}
		for e := int64(1); e <= 3; e++ {
			watch(t, c, item, "sam", e, e)
		}
		if _, err := db.ApplyPlurxWatchEvent(t.Context(), sqlite.PlurxWatchEvent{Kind: sqlite.WatchStarted, MediaItemID: item,
			Issuer: issuer, UserID: mia.UserID, Season: 1, Episode: 1, At: c.at, Seq: 1}); err != nil {
			t.Fatal(err)
		}
		c.snapshot(t, plan.ID, "sam", 3, 3)
		if removed {
			ms, err := db.BingeMembers(t.Context(), plan.ID)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range ms {
				if m.UserID == mia.UserID {
					_, err = c.RemoveMember(t.Context(), plan.ID, m.ID)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
		} else if _, err := c.Leave(t.Context(), mia, plan.ID); err != nil {
			t.Fatal(err)
		}
		if len(acq.offloads) != 1 || acq.offloads[0].FileIDs[0] != 2 {
			t.Fatalf("removed=%v: only E2 goes, E1 is on mia's screen: %+v", removed, acq.offloads)
		}
		if s, r := episodeState(t, c, item, 1); s != "kept" || r != KeepHeld {
			t.Fatalf("removed=%v: E1 %s %v", removed, s, r)
		}
	}
}

// §5: undoing a skip reaches Curator as an `unwatched`, and the episode waits
// for that person again. A snapshot that merely does not list the skip is not
// an undo: Cinema lists only episodes it still has.
func TestASkipTakenBackHoldsTheEpisodeAgain(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	for e := 1; e <= 4; e++ {
		planFile(t, db, item, plan.ID, e)
	}
	for _, e := range []int64{1, 3, 4} {
		watch(t, c, item, "sam", e, e)
	}
	undo := false
	send := func(kind string, seq int64) {
		t.Helper()
		if _, err := db.ApplyPlurxWatchEvent(t.Context(), sqlite.PlurxWatchEvent{Kind: kind, MediaItemID: item, Issuer: issuer,
			UserID: "sam", Season: 1, Episode: 2, At: c.at, Seq: seq, SkipUndone: undo}); err != nil {
			t.Fatal(err)
		}
	}
	skipped := func() bool {
		t.Helper()
		ws, err := db.BingeWatches(t.Context(), item, issuer)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(ws, func(w sqlite.BingeWatch) bool { return w.Episode == 2 && !w.Skipped.IsZero() })
	}
	sync := func(seq int64) {
		t.Helper()
		if _, _, err := c.Sync(t.Context(), issuer, plan.ID, []domain.BingeSyncEntry{{UserID: "sam", Seq: seq,
			Watched: [][2]int{{1, 1}, {1, 3}, {1, 4}}}}, c.at); err != nil {
			t.Fatal(err)
		}
	}
	send(sqlite.WatchSkipped, 5)
	sync(5)
	if !skipped() {
		t.Fatal("a snapshot that does not list the skip is not an undo")
	}
	send(sqlite.WatchUnwatched, 6)
	if !skipped() {
		t.Fatal("an ordinary mark-unwatched leaves the skip, as Cinema does")
	}
	undo = true
	send(sqlite.WatchUnwatched, 7)
	if skipped() {
		t.Fatal("undoing the skip takes it back")
	}
	sync(7)
	c.reconcile(t, plan.ID)
	for _, o := range acq.offloads {
		if slices.Contains(o.FileIDs, 2) {
			t.Fatalf("E2 is wanted again: %+v", acq.offloads)
		}
	}
	send(sqlite.WatchSkipped, 8)
	if !skipped() {
		t.Fatal("it can be skipped again")
	}
}

// §3, §10: a skip belongs to one membership, as in Cinema. After leaving and
// rejoining, Cinema never lists the old one, so it must not count here
// either; nor does the plan end up waiting for a confirmation for ever. The
// owner's removal is not told to Cinema, where the membership goes on.
func TestASkipEndsWithItsMembership(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	sam := Person{Issuer: issuer, UserID: "sam", Name: "sam"}
	// Someone else, so the plan outlives sam's leave.
	if err := db.SaveBingeMember(t.Context(), domain.BingeMember{PlanID: plan.ID, Issuer: issuer, UserID: "mia", Name: "mia",
		State: string(MemberActive), JoinedBy: "approved", JoinedAt: c.at}); err != nil {
		t.Fatal(err)
	}
	c.at = c.at.Add(time.Minute)
	if _, err := db.ApplyPlurxWatchEvent(t.Context(), sqlite.PlurxWatchEvent{Kind: sqlite.WatchSkipped, MediaItemID: item, Issuer: issuer,
		UserID: "sam", Season: 1, Episode: 2, At: c.at, Seq: 1}); err != nil {
		t.Fatal(err)
	}
	skips := func() bool {
		t.Helper()
		p, err := db.GetBingePlan(t.Context(), plan.ID)
		if err != nil {
			t.Fatal(err)
		}
		ev, err := c.evaluate(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		return !ev.in.Members[0].Watches[ep(1, 2)].Skipped.IsZero()
	}
	if !skips() {
		t.Fatal("a skip made in this membership counts")
	}
	c.at = c.at.Add(time.Minute)
	if _, err := c.Leave(t.Context(), sam, plan.ID); err != nil {
		t.Fatal(err)
	}
	c.at = c.at.Add(time.Minute)
	if _, err := c.Join(t.Context(), JoinRequest{Person: sam, PlanID: plan.ID}); err != nil {
		t.Fatal(err)
	}
	if skips() {
		t.Fatal("a skip from before they left does not")
	}
}

// §2, §5: someone the owner removed can still leave in Cinema. The owner's no
// stands; Curator only learns that nobody will name their events any more.
func TestLeavingAfterARemovalKeepsTheOwnersNo(t *testing.T) {
	c, db := newService(t)
	withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	mia := Person{Issuer: issuer, UserID: "mia", Name: "mia"}
	if err := db.SaveBingeMember(t.Context(), domain.BingeMember{PlanID: plan.ID, Issuer: issuer, UserID: "mia", Name: "mia",
		State: string(MemberActive), JoinedBy: "approved", JoinedAt: c.at}); err != nil {
		t.Fatal(err)
	}
	m, _, err := c.member(t.Context(), plan.ID, mia)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.RemoveMember(t.Context(), plan.ID, m.ID); err != nil {
		t.Fatal(err)
	}
	removedAt := c.at
	c.at = c.at.Add(time.Hour)
	if _, err := c.Leave(t.Context(), mia, plan.ID); err != nil {
		t.Fatal(err)
	}
	if m, _, err = c.member(t.Context(), plan.ID, mia); err != nil {
		t.Fatal(err)
	}
	if m.State != string(MemberDeclined) || !m.LeftAt.Equal(removedAt) || !m.GoneAt.Equal(c.at) || !removed(m) {
		t.Fatalf("%+v", m)
	}
}

// §5, §7: a pending or dormant plan offloads nothing, and an ended plan
// stops its queued offloads and offloads nothing more.
func TestOnlyOpenActivePlansOffload(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item, _ := longShow(t, db)
	pending, err := c.Start(t.Context(), StartRequest{Person: Person{Issuer: issuer, UserID: "sam", Name: "sam"}, ItemID: item, TmdbID: 9})
	if err != nil {
		t.Fatal(err)
	}
	for e := 1; e <= 3; e++ {
		planFile(t, db, item, pending.ID, e)
	}
	for e := int64(1); e <= 3; e++ {
		watch(t, c, item, "sam", e, e)
	}
	c.snapshot(t, pending.ID, "sam", 3, 3)
	if p, _ := c.reconcile(t, pending.ID); p.State != StatePending || len(acq.offloads) != 0 {
		t.Fatalf("pending: %s %+v", p.State, acq.offloads)
	}

	if _, err := c.Approve(t.Context(), pending.ID, ApproveInput{BudgetBytes: 10 << 30}, "Paul"); err != nil {
		t.Fatal(err)
	}
	if len(acq.offloads) != 2 {
		t.Fatalf("approved and active: E1 and E2 go: %+v", acq.offloads)
	}
	acq.offloads = nil
	if _, err := db.W.ExecContext(t.Context(), `UPDATE binge_members SET state='paused', paused_at=? WHERE plan_id=?`, c.at.UnixMilli(), pending.ID); err != nil {
		t.Fatal(err)
	}
	if p, _ := c.reconcile(t, pending.ID); p.State != StateDormant || len(acq.offloads) != 0 {
		t.Fatalf("dormant: %s %+v", p.State, acq.offloads)
	}
	// The queued ones are cancelled by the plan: a dormant plan offloads
	// nothing, queued or not.
	queued, err := db.QueuedOffloadsOnlyRequestedAs(t.Context(), acquisition.BingeOffloadRequestPrefix(pending.ID), acquisition.BingeRequestPrefix)
	if err != nil || len(queued) != 0 {
		t.Fatalf("queued after dormancy: %+v %v", queued, err)
	}
}

// §7: ending a plan cancels its offloads not yet started; its files become
// ordinary library files the plan never offloads.
func TestEndingStopsQueuedPlanOffloads(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	for e := 1; e <= 3; e++ {
		planFile(t, db, item, plan.ID, e)
	}
	for e := int64(1); e <= 3; e++ {
		watch(t, c, item, "sam", e, e)
	}
	c.snapshot(t, plan.ID, "sam", 3, 3)
	c.reconcile(t, plan.ID)
	if len(acq.offloads) != 2 {
		t.Fatalf("E1 and E2 queued: %+v", acq.offloads)
	}
	if _, err := c.End(t.Context(), plan.ID); err != nil {
		t.Fatal(err)
	}
	for _, o := range acq.offloads {
		op, err := db.OffloadOperationByRequest(t.Context(), acquisition.BingeOffloadRequestID(o))
		if err != nil || op.State != "cancelled" {
			t.Fatalf("queued plan offload after the end: %+v %v", op, err)
		}
	}
	var tagged int
	if err := db.R.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM media_files WHERE binge_plan_id IS NOT NULL`).Scan(&tagged); err != nil || tagged != 0 {
		t.Fatalf("files untagged: %d %v", tagged, err)
	}
	c.reconcile(t, plan.ID)
	if len(acq.offloads) != 2 {
		t.Fatalf("an ended plan offloads nothing: %+v", acq.offloads)
	}
}

// §7: complete becomes ended only once its last offload has settled.
func TestCompleteEndsOnceOffloadsSettle(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item := show(t, db, true)
	plan := c.approved(t, item)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE media_files SET binge_plan_id=? WHERE media_item_id=?`, plan.ID, item); err != nil {
		t.Fatal(err)
	}
	for e := int64(1); e <= 3; e++ {
		watch(t, c, item, "sam", e, e)
	}
	c.snapshot(t, plan.ID, "sam", 3, 3)
	if p, _ := c.reconcile(t, plan.ID); p.State != StateComplete || len(acq.offloads) != 2 {
		t.Fatalf("complete, E1 and E2 offloading (E3, the trail, is not on disk): %s %+v", p.State, acq.offloads)
	}
	if p, _ := c.reconcile(t, plan.ID); p.State != StateComplete {
		t.Fatalf("the offload is still open: %s", p.State)
	}
	if _, err := db.W.ExecContext(t.Context(), `UPDATE offload_operations SET state='complete'`); err != nil {
		t.Fatal(err)
	}
	if p, _ := c.reconcile(t, plan.ID); p.State != StateEnded || p.EndReason != EndComplete {
		t.Fatalf("settled: %s %s", p.State, p.EndReason)
	}
}

// sectionPlan is sam's approved plan on the long show with E1-E3 on disk
// carrying its id, E1-E3 watched and a fresh snapshot: E1 and E2 go.
func sectionPlan(t *testing.T) (*clockSvc, *sqlite.DB, *fakeAcquirer, int64, domain.BingePlan) {
	t.Helper()
	c, db := newService(t)
	acq := withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10)
	for e := 1; e <= 3; e++ {
		planFile(t, db, item, plan.ID, e)
	}
	for e := int64(1); e <= 3; e++ {
		watch(t, c, item, "sam", e, e)
	}
	c.snapshot(t, plan.ID, "sam", 3, 3)
	return c, db, acq, item, plan
}

// §5: a hold that arrives after an offload was queued cancels it (the hold
// event reconciles the plan), and the plan's last word before deleting
// (BingeOffloadDue) says no; once the hold finishes the episode goes under a
// new request.
func TestAHoldCancelsAQueuedOffload(t *testing.T) {
	c, db, acq, item, plan := sectionPlan(t)
	c.reconcile(t, plan.ID)
	if len(acq.offloads) != 2 {
		t.Fatalf("E1 and E2 queued: %+v", acq.offloads)
	}
	e1, e2 := acquisition.BingeOffloadRequestID(acq.offloads[0]), acquisition.BingeOffloadRequestID(acq.offloads[1])
	if _, _, err := c.Hold(t.Context(), issuer, item, domain.BingeHold{Ref: "h", Season: 1, Episode: 1, LastAt: c.at}); err != nil {
		t.Fatal(err)
	}
	if op, err := db.OffloadOperationByRequest(t.Context(), e1); err != nil || !acquisition.BingeCancelledByPlan(op) {
		t.Fatalf("E1's queued offload is cancelled by the plan: %+v %v", op, err)
	}
	if op, _ := db.OffloadOperationByRequest(t.Context(), e2); op.State != "queued" {
		t.Fatalf("E2's stays queued: %+v", op)
	}
	if due, err := c.BingeOffloadDue(t.Context(), plan.ID, e1); err != nil || due {
		t.Fatalf("E1 is held: %v %v", due, err)
	}
	if due, err := c.BingeOffloadDue(t.Context(), plan.ID, e2+":r1"); err != nil || !due {
		t.Fatalf("E2 (any attempt) still goes: %v %v", due, err)
	}
	if s, r := episodeState(t, c, item, 1); s != "kept" || r != KeepHeld {
		t.Fatalf("E1: %s %v", s, r)
	}
	if _, _, err := c.Hold(t.Context(), issuer, item, domain.BingeHold{Ref: "h", Season: 1, Episode: 1, Finished: true, LastAt: c.at.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if len(acq.offloads) != 3 || acquisition.BingeOffloadRequestID(acq.offloads[2]) != e1 {
		t.Fatalf("the finished hold lets E1 go again: %+v", acq.offloads)
	}
}

// §5: the plan's last word refuses while it is busy in a pass (the asker
// holds the title, so it never waits), and for a plan no longer offloading.
func TestBingeOffloadDueRefusesBusyAndEndedPlans(t *testing.T) {
	c, _, acq, _, plan := sectionPlan(t)
	c.reconcile(t, plan.ID)
	id := acquisition.BingeOffloadRequestID(acq.offloads[0])
	unlock := c.lock(plan.ID)
	if _, err := c.BingeOffloadDue(t.Context(), plan.ID, id); !errors.Is(err, acquisition.ErrBingePlanBusy) {
		t.Fatalf("busy: %v", err)
	}
	unlock()
	if _, err := c.End(t.Context(), plan.ID); err != nil {
		t.Fatal(err)
	}
	if due, err := c.BingeOffloadDue(t.Context(), plan.ID, id); err != nil || due {
		t.Fatalf("ended: %v %v", due, err)
	}
}

// A failure recording the episodes as the plan's is logged, and the pass
// still saves the plan; nothing is offloaded for that group.
func TestRecordingFailureDoesNotStopThePass(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item := show(t, db, true)
	plan := c.approved(t, item)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE media_files SET binge_plan_id=? WHERE media_item_id=?`, plan.ID, item); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W.ExecContext(t.Context(), `CREATE TRIGGER no_mark BEFORE INSERT ON binge_targets WHEN NEW.acquired = 1
 BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	for e := int64(1); e <= 3; e++ {
		watch(t, c, item, "sam", e, e)
	}
	c.snapshot(t, plan.ID, "sam", 3, 3)
	if p, _ := c.reconcile(t, plan.ID); p.State != StateComplete || len(acq.offloads) != 0 {
		t.Fatalf("saved as complete, nothing offloaded: %s %+v", p.State, acq.offloads)
	}
}

// §7: a failed plan offload is retried, so a complete plan does not end on
// it; when Cinema would drop the watch history, offloads are unavailable
// and a complete plan counts as settled and ends (decided during build).
func TestCompleteWaitsForFailedOffloadsButNotUnavailableOnes(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item := show(t, db, true)
	plan := c.approved(t, item)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE media_files SET binge_plan_id=? WHERE media_item_id=?`, plan.ID, item); err != nil {
		t.Fatal(err)
	}
	for e := int64(1); e <= 3; e++ {
		watch(t, c, item, "sam", e, e)
	}
	c.snapshot(t, plan.ID, "sam", 3, 3)
	c.reconcile(t, plan.ID)
	if _, err := db.W.ExecContext(t.Context(), `UPDATE offload_operations SET state='failed'`); err != nil {
		t.Fatal(err)
	}
	if p, _ := c.reconcile(t, plan.ID); p.State != StateComplete || len(acq.offloads) != 4 {
		t.Fatalf("failed offloads are retried, the plan stays complete: %s %d", p.State, len(acq.offloads))
	}
	acq.unavailable = "cinema does not advertise offload"
	if s, r := episodeState(t, c, item, 1); s != "kept" || r != KeepUnavailable {
		t.Fatalf("E1: %s %v", s, r)
	}

	// Only a fresh read of Cinema decides: without one, or when it fails, or
	// when Cinema now says it keeps the history, the plan keeps waiting.
	if p, _ := c.reconcile(t, plan.ID); p.State != StateComplete {
		t.Fatalf("no feature read wired: %s", p.State)
	}
	cinema := &fakeFeatures{}
	c.SetCinemaFeatures(cinema)
	if p, _ := c.reconcile(t, plan.ID); p.State != StateComplete || cinema.reads != 1 {
		t.Fatalf("the read failed: %s (%d reads)", p.State, cinema.reads)
	}
	// A failed read is not repeated for 10 minutes; the plan keeps waiting.
	cinema.known, cinema.lacking = true, []string{"cinema"}
	if p, _ := c.reconcile(t, plan.ID); p.State != StateComplete || cinema.reads != 1 {
		t.Fatalf("within 10 minutes of a failed read: %s (%d reads)", p.State, cinema.reads)
	}
	// A request from Cinema (a hold) never reads Cinema's features.
	c.at = c.at.Add(11 * time.Minute)
	if _, _, err := c.Hold(t.Context(), issuer, item, domain.BingeHold{Ref: "h", Season: 1, Episode: 1, Finished: true, LastAt: c.at}); err != nil {
		t.Fatal(err)
	}
	if p, _ := c.db.GetBingePlan(t.Context(), plan.ID); p.State != StateComplete || cinema.reads != 1 {
		t.Fatalf("a hold read the features: %s (%d reads)", p.State, cinema.reads)
	}
	cinema.lacking = nil
	if p, _ := c.reconcile(t, plan.ID); p.State != StateComplete || cinema.reads != 2 {
		t.Fatalf("read fresh, Cinema keeps the history: %s (%d reads)", p.State, cinema.reads)
	}

	// Read fresh and confirmed: the plan ends, saying why, in the owner's view.
	cinema.lacking = []string{"cinema"}
	if p, _ := c.reconcile(t, plan.ID); p.State != StateEnded || p.EndReason != EndOffloadUnavailable {
		t.Fatalf("unavailable offloads are settled: %s %s", p.State, p.EndReason)
	}
	if v, err := c.Get(t.Context(), plan.ID); err != nil || v.EndReason != EndOffloadUnavailable {
		t.Fatalf("the owner sees why it ended: %q %v", v.EndReason, err)
	}
}

// An active plan never asks: offloads unavailable keep it waiting (§7).
func TestActivePlanWaitsWhenOffloadsAreUnavailable(t *testing.T) {
	c, _, acq, _, plan := sectionPlan(t)
	acq.unavailable = "cinema does not advertise offload"
	cinema := &fakeFeatures{known: true, lacking: []string{"cinema"}}
	c.SetCinemaFeatures(cinema)
	if p, _ := c.reconcile(t, plan.ID); p.State == StateEnded || cinema.reads != 0 || len(acq.offloads) != 0 {
		t.Fatalf("active: %s, %d reads, %d offloads", p.State, cinema.reads, len(acq.offloads))
	}
}

// fakeFeatures is the fresh read of Cinema's features.
type fakeFeatures struct {
	known   bool
	lacking []string
	reads   int
}

func (f *fakeFeatures) LacksFeature(context.Context, string) ([]string, bool) {
	f.reads++
	return f.lacking, f.known
}
