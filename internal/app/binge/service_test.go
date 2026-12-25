package binge

import (
	"errors"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/infra/sqlite/sqlitetest"
)

const issuer = "4f0a0000-0000-4000-8000-000000000001"

type clockSvc struct {
	*Service
	at time.Time
}

func newService(t *testing.T) (*clockSvc, *sqlite.DB) {
	t.Helper()
	db, err := sqlite.Open(sqlitetest.Dir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W.ExecContext(t.Context(), `INSERT INTO cinema_connection(id,base_url,issuer,client_id,client_secret,redirect) VALUES(1,'http://cinema',?,'c','secret','http://curator/cb')`, issuer); err != nil {
		t.Fatal(err)
	}
	c := &clockSvc{Service: New(db, nil, nil), at: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	c.now = func() time.Time { return c.at }
	// The tests jump days between passes; the downtime cap is tested in
	// the core.
	c.clockStep = 0
	return c, db
}

// show creates an ended three-episode show with E1 and E2 on disk.
func show(t *testing.T, db *sqlite.DB, ended bool) int64 {
	t.Helper()
	status := "Returning Series"
	if ended {
		status = "Ended"
	}
	id, err := db.CreateMediaItem(t.Context(), domain.MediaItem{
		Kind: domain.KindSeries, Title: "Show", Status: status, Ended: ended, IDs: domain.ExternalIDs{TMDB: 7},
		Seasons: []domain.Season{{Number: 1, Episodes: []domain.Episode{
			{SeasonNumber: 1, EpisodeNumber: 1, AirDate: "2025-01-01"},
			{SeasonNumber: 1, EpisodeNumber: 2, AirDate: "2025-01-08"},
			{SeasonNumber: 1, EpisodeNumber: 3, AirDate: "2025-01-15"},
		}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	item, _ := db.GetMediaItemFull(t.Context(), id)
	for _, e := range item.Seasons[0].Episodes {
		if e.EpisodeNumber > 2 {
			continue
		}
		res, err := db.W.ExecContext(t.Context(), `INSERT INTO media_files(media_item_id,path,size,added_at) VALUES(?,?,?,0)`,
			id, "/tv/show/"+e.Title+string(rune('0'+e.EpisodeNumber)), int64(1)<<30)
		if err != nil {
			t.Fatal(err)
		}
		fid, _ := res.LastInsertId()
		if _, err := db.W.ExecContext(t.Context(), `INSERT INTO media_file_episodes(media_file_id,episode_id) VALUES(?,?)`, fid, e.ID); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func (c *clockSvc) approved(t *testing.T, item int64) domain.BingePlan {
	t.Helper()
	plan, err := c.Start(t.Context(), StartRequest{Person: Person{Issuer: issuer, UserID: "sam", Name: "sam"}, ItemID: item, TmdbID: 7})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Approve(t.Context(), plan.ID, ApproveInput{}, "Paul"); err != nil {
		t.Fatal(err)
	}
	return plan
}

func (c *clockSvc) reconcile(t *testing.T, id int64) (domain.BingePlan, domain.BingeMember) {
	t.Helper()
	if err := c.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	plan, err := c.db.GetBingePlan(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	members, _ := c.db.BingeMembers(t.Context(), id)
	return plan, members[0]
}

// §4: the pause clock runs only while the member's next episode is ready,
// a paused plan is dormant, the owner is prompted at 30 days and the plan
// ends at 90; its files stay.
func TestPauseDormancyAndTheNinetyDayEnd(t *testing.T) {
	c, db := newService(t)
	plan := c.approved(t, show(t, db, false))
	day := 24 * time.Hour

	c.at = c.at.Add(20 * day)
	p, m := c.reconcile(t, plan.ID)
	if p.State != StateActive || m.State != "active" {
		t.Fatalf("20 days: %s %s", p.State, m.State)
	}
	if v, _ := c.Get(t.Context(), plan.ID); v.Members[0].PausesAt == nil {
		t.Fatal("a running clock has a pause date")
	}
	c.at = c.at.Add(day + time.Minute)
	p, m = c.reconcile(t, plan.ID)
	// The same pass sees no active member left: dormant.
	if m.State != "paused" || p.State != StateDormant || p.DormantSince.IsZero() {
		t.Fatalf("21 days on the clock pauses the member: %s / plan %s", m.State, p.State)
	}
	c.at = c.at.Add(31 * day)
	if p, _ = c.reconcile(t, plan.ID); !p.DormantPrompt || p.State != StateDormant {
		t.Fatalf("30 days dormant prompts: %+v", p)
	}
	c.at = c.at.Add(60 * day)
	if p, _ = c.reconcile(t, plan.ID); p.State != StateEnded || p.EndReason != EndDormant {
		t.Fatalf("90 days dormant ends: %s %s", p.State, p.EndReason)
	}
}

// A slow download never pauses anyone: with nothing ready the clock stops.
func TestNothingReadyNeverPauses(t *testing.T) {
	c, db := newService(t)
	item := show(t, db, false)
	if _, err := db.W.ExecContext(t.Context(), `DELETE FROM media_file_episodes`); err != nil {
		t.Fatal(err)
	}
	plan := c.approved(t, item)
	c.at = c.at.Add(60 * 24 * time.Hour)
	if _, m := c.reconcile(t, plan.ID); m.State != "active" {
		t.Fatalf("paused with nothing ready: %s", m.State)
	}
}

// §7: complete when the show has ended and everyone has watched the last
// episode; ended once offloads settle.
func TestCompleteThenEnded(t *testing.T) {
	c, db := newService(t)
	item := show(t, db, true)
	plan := c.approved(t, item)
	for e := 1; e <= 3; e++ {
		if _, err := db.ApplyPlurxWatchEvent(t.Context(), sqlite.PlurxWatchEvent{
			Kind: sqlite.WatchWatched, MediaItemID: item, Issuer: issuer, UserID: "sam", Season: 1, Episode: int64(e),
			At: c.at, Seq: int64(e), Source: "playback",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if p, _ := c.reconcile(t, plan.ID); p.State != StateComplete {
		t.Fatalf("complete: %s", p.State)
	}
	if p, _ := c.reconcile(t, plan.ID); p.State != StateEnded || p.EndReason != EndComplete {
		t.Fatalf("ended after complete: %s %s", p.State, p.EndReason)
	}
}

// A plan whose last member leaves ends.
func TestLastMemberLeavingEndsThePlan(t *testing.T) {
	c, db := newService(t)
	plan := c.approved(t, show(t, db, false))
	p, err := c.Leave(t.Context(), Person{Issuer: issuer, UserID: "sam"}, plan.ID)
	if err != nil || p.State != StateEnded || p.EndReason != EndNoMembers {
		t.Fatalf("%v %s %s", err, p.State, p.EndReason)
	}
}

func TestEstimateFallsBackToTheProfile(t *testing.T) {
	c, _ := newService(t)
	plan := domain.BingePlan{Lookahead: 3, KeepAfter: 1}
	got := c.Estimate(t.Context(), plan)
	if got <= 0 || got%gib != 0 {
		t.Fatalf("estimate = %d, want whole GiB", got)
	}
}

func member0(t *testing.T, db *sqlite.DB, planID int64, user string) domain.BingeMember {
	t.Helper()
	members, err := db.BingeMembers(t.Context(), planID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range members {
		if m.UserID == user {
			return m
		}
	}
	t.Fatalf("no member %s", user)
	return domain.BingeMember{}
}

// Review finding: every way back to active starts a fresh clock, so
// leaving with 20 days on the clock and rejoining never re-pauses at once.
func TestRejoiningStartsAFreshClock(t *testing.T) {
	c, db := newService(t)
	item := show(t, db, false)
	plan, err := c.Start(t.Context(), StartRequest{Person: Person{Issuer: issuer, UserID: "sam"}, ItemID: item, TmdbID: 7, Invitations: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Approve(t.Context(), plan.ID, ApproveInput{}, "Paul"); err != nil {
		t.Fatal(err)
	}
	mia := Person{Issuer: issuer, UserID: "mia"}
	if _, err := c.Join(t.Context(), JoinRequest{Person: mia, PlanID: plan.ID, Invitation: "inv_1"}); err != nil {
		t.Fatal(err)
	}
	m := member0(t, db, plan.ID, "mia")
	m.ClockAccumulated = 20 * 24 * time.Hour
	if err := db.SaveBingeMember(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Leave(t.Context(), mia, plan.ID); err != nil {
		t.Fatal(err)
	}
	// Rejoining with the same invitation takes no further slot.
	if _, err := c.Join(t.Context(), JoinRequest{Person: mia, PlanID: plan.ID, Invitation: "inv_1"}); err != nil {
		t.Fatal(err)
	}
	if p, _ := db.GetBingePlan(t.Context(), plan.ID); p.InvitationsUsed != 1 {
		t.Fatalf("invitations used = %d", p.InvitationsUsed)
	}
	c.at = c.at.Add(2 * 24 * time.Hour)
	if _, m := c.reconcile(t, plan.ID); member0(t, db, plan.ID, "mia").State != "active" || m.UserID != "sam" {
		t.Fatalf("rejoined member re-paused: %s", member0(t, db, plan.ID, "mia").State)
	}
	if got := member0(t, db, plan.ID, "mia").ClockAccumulated; got > 3*24*time.Hour {
		t.Fatalf("old clock carried over: %v", got)
	}
}

// A paused member's activity newer than their last recorded activity wakes
// them, even when it was delivered after they were paused.
func TestLateActivityWakesAPausedMember(t *testing.T) {
	c, db := newService(t)
	item := show(t, db, false)
	plan := c.approved(t, item)
	m := member0(t, db, plan.ID, "sam")
	m.State, m.PausedAt, m.LastActivity = "paused", c.at, c.at.Add(-48*time.Hour)
	if err := db.SaveBingeMember(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ApplyPlurxWatchEvent(t.Context(), sqlite.PlurxWatchEvent{Kind: sqlite.WatchStarted, MediaItemID: item,
		Issuer: issuer, UserID: "sam", Season: 1, Episode: 1, At: c.at.Add(-24 * time.Hour), Seq: 5}); err != nil {
		t.Fatal(err)
	}
	if err := c.TouchShow(t.Context(), item, Person{Issuer: issuer, UserID: "sam"}); err != nil {
		t.Fatal(err)
	}
	if got := member0(t, db, plan.ID, "sam"); got.State != "active" || got.ClockAccumulated != 0 {
		t.Fatalf("member = %+v", got)
	}
}

// A requester who left keeps no requester privileges, but may rejoin their
// own plan without the owner. A pending join is filed as a request.
func TestRequesterWhoLeft(t *testing.T) {
	c, db := newService(t)
	item := show(t, db, false)
	plan, _ := c.Start(t.Context(), StartRequest{Person: Person{Issuer: issuer, UserID: "sam"}, ItemID: item, TmdbID: 7})
	if _, err := c.Approve(t.Context(), plan.ID, ApproveInput{}, "Paul"); err != nil {
		t.Fatal(err)
	}
	mia := Person{Issuer: issuer, UserID: "mia"}
	if _, err := c.Join(t.Context(), JoinRequest{Person: mia, PlanID: plan.ID}); err != nil {
		t.Fatal(err)
	}
	if m := member0(t, db, plan.ID, "mia"); m.State != "pending" || m.JoinedBy != "request" {
		t.Fatalf("pending join = %+v", m)
	}
	pv, _ := c.Get(t.Context(), plan.ID)
	for _, m := range pv.Members {
		if m.UserID == "mia" {
			if _, err := c.DecideMember(t.Context(), plan.ID, m.ID, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	sam := Person{Issuer: issuer, UserID: "sam"}
	if _, err := c.Leave(t.Context(), sam, plan.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.EndByPerson(t.Context(), sam, plan.ID); err != ErrForbidden {
		t.Fatalf("a requester who left ended the plan: %v", err)
	}
	if _, err := c.Join(t.Context(), JoinRequest{Person: sam, PlanID: plan.ID}); err != nil {
		t.Fatal(err)
	}
	if m := member0(t, db, plan.ID, "sam"); m.State != "active" {
		t.Fatalf("requester rejoining: %s", m.State)
	}
	if p, err := c.EndByPerson(t.Context(), sam, plan.ID); err != nil || p.EndReason != EndRequester {
		t.Fatalf("requester back in may end it: %v %s", err, p.EndReason)
	}
}

// A plan that ended is never written again, even by a stale writer.
func TestEndedPlanIsNeverRewritten(t *testing.T) {
	c, db := newService(t)
	plan := c.approved(t, show(t, db, false))
	stale, _ := db.GetBingePlan(t.Context(), plan.ID)
	if _, err := c.End(t.Context(), plan.ID); err != nil {
		t.Fatal(err)
	}
	stale.State = StateActive
	if err := db.SaveBingePlan(t.Context(), stale); err != sqlite.ErrBingePlanClosed {
		t.Fatalf("stale write = %v", err)
	}
	if p, _ := db.GetBingePlan(t.Context(), plan.ID); p.State != StateEnded {
		t.Fatalf("state = %s", p.State)
	}
}

// Holds: an older delivery never flips finished; reconcile prunes finished
// and lapsed holds.
func TestHoldsOrderingAndPruning(t *testing.T) {
	c, db := newService(t)
	item := show(t, db, false)
	plan := c.approved(t, item)
	hold := func(ref string, finished bool, at time.Time) {
		if _, _, err := c.Hold(t.Context(), issuer, item, domain.BingeHold{Ref: ref, Season: 1, Episode: 1, Finished: finished, LastAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	hold("h1", false, c.at)
	hold("h1", true, c.at.Add(-time.Hour)) // late "finished" from before the newer progress
	hold("h2", true, c.at)
	hold("h3", false, c.at.Add(-22*24*time.Hour))
	holds, _ := db.BingeHolds(t.Context(), plan.ID)
	for _, h := range holds {
		if h.Ref == "h1" && h.Finished {
			t.Fatal("an older finished closed a newer hold")
		}
	}
	c.reconcile(t, plan.ID)
	holds, _ = db.BingeHolds(t.Context(), plan.ID)
	if len(holds) != 1 || holds[0].Ref != "h1" {
		t.Fatalf("holds after prune = %+v", holds)
	}
}

// Only current members' snapshot entries are kept, each with its own
// received time.
func TestSyncKeepsCurrentMembersOnly(t *testing.T) {
	c, db := newService(t)
	plan := c.approved(t, show(t, db, false))
	_, n, err := c.Sync(t.Context(), issuer, plan.ID, []domain.BingeSyncEntry{
		{UserID: "sam", Seq: 1, Watched: [][2]int{{1, 1}}}, {UserID: "stranger", Seq: 1},
	}, c.at)
	if err != nil || n != 1 {
		t.Fatalf("applied %d %v", n, err)
	}
	snaps, err := c.Snapshots(t.Context(), plan.ID)
	if err != nil || len(snaps) != 1 || snaps["sam"].ReceivedAt.IsZero() || !snaps["sam"].Watched[Ep{1, 1}] {
		t.Fatalf("snapshots = %+v %v", snaps, err)
	}
}

func TestApprovalValidatesRootAndProfile(t *testing.T) {
	c, db := newService(t)
	plan, _ := c.Start(t.Context(), StartRequest{Person: Person{Issuer: issuer, UserID: "sam"}, ItemID: show(t, db, false), TmdbID: 7})
	for _, in := range []ApproveInput{{RootFolderID: 999}, {ProfileID: 999}} {
		if _, err := c.Approve(t.Context(), plan.ID, in, "Paul"); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: %v", in, err)
		}
	}
}

func TestOpenPlanAnyoneJoins(t *testing.T) {
	c, db := newService(t)
	item := show(t, db, false)
	v, err := c.Open(t.Context(), OpenInput{TmdbID: 7}, "Paul")
	// Turning binge on names nobody: an approved plan with no requester and
	// no members, dormant and waiting for a join, with no dormancy clock.
	if err != nil || !v.OpenJoin || v.MediaItemID != item || v.State != StateDormant || v.Waiting != WaitingJoin ||
		!v.DormantSince.IsZero() || v.ApprovedBy != "Paul" || v.RequesterUserID != "" || len(v.Members) != 0 {
		t.Fatalf("open: %+v %v", v.BingePlan, err)
	}
	c.at = c.at.Add(200 * 24 * time.Hour)
	if err := c.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p, _ := db.GetBingePlan(t.Context(), v.ID); p.State != StateDormant || p.Waiting != WaitingJoin {
		t.Fatalf("open plan after 200 days: %+v", p)
	}
	// Cinema offers it to someone who is not in it, marked open.
	st, err := c.PersonStatus(t.Context(), Person{Issuer: issuer, UserID: "mia"})
	plans, _ := st["plans"].([]map[string]any)
	joinable, _ := st["open_plans"].([]map[string]any)
	if err != nil || len(plans) != 0 || len(joinable) != 1 || joinable[0]["open"] != true || joinable[0]["requested_by"] != nil {
		t.Fatalf("open plan status: %+v %v", st, err)
	}
	// Her join is active at once: no owner decision, no invitation.
	plan, err := c.Join(t.Context(), JoinRequest{Person: Person{Issuer: issuer, UserID: "mia", Name: "Mia"}, PlanID: v.ID})
	if err != nil || plan.State != StateActive || plan.Waiting != WaitingNone || plan.AcceptedAt.IsZero() {
		t.Fatalf("open join: %+v %v", plan, err)
	}
	members, _ := db.BingeMembers(t.Context(), v.ID)
	if len(members) != 1 || members[0].State != string(MemberActive) || members[0].JoinedBy != "approved" {
		t.Fatalf("members = %+v", members)
	}
	// Everyone leaving does not end it: it waits for the next join.
	plan, err = c.Leave(t.Context(), Person{Issuer: issuer, UserID: "mia"}, v.ID)
	if err != nil || plan.State != StateDormant || plan.Waiting != WaitingJoin || !plan.DormantSince.IsZero() {
		t.Fatalf("after the last member left: %+v %v", plan, err)
	}
	if _, err := c.Open(t.Context(), OpenInput{TmdbID: 7}, "Paul"); !errors.Is(err, ErrConflict) {
		t.Fatalf("second plan for the show: %v", err)
	}
	// Switching the show out of binge is turning it off.
	// Only a change away from binge counts: another mode edit, or one
	// into binge, leaves the plan alone.
	if err := c.ModeChanged(t.Context(), item, "all", "binge"); err != nil {
		t.Fatal(err)
	}
	if err := c.ModeChanged(t.Context(), item, "all", "future"); err != nil {
		t.Fatal(err)
	}
	if p, _ := db.GetBingePlan(t.Context(), v.ID); !Open(p.State) {
		t.Fatalf("a mode edit that never left binge ended the plan: %+v", p)
	}
	if err := c.ModeChanged(t.Context(), item, "binge", "all"); err != nil {
		t.Fatal(err)
	}
	if p, _ := db.GetBingePlan(t.Context(), v.ID); p.State != StateEnded || p.EndReason != EndOwner {
		t.Fatalf("after switching out of binge: %+v", p)
	}
}

// A mode change leaves a plan Cinema asked for alone: it never depended on
// the show's mode.
func TestModeChangeLeavesRequestedPlans(t *testing.T) {
	c, db := newService(t)
	item := show(t, db, false)
	plan := c.approved(t, item)
	if err := c.ModeChanged(t.Context(), item, "binge", "all"); err != nil {
		t.Fatal(err)
	}
	if p, _ := db.GetBingePlan(t.Context(), plan.ID); !Open(p.State) {
		t.Fatalf("a requested plan ended on a mode change: %+v", p)
	}
}

// A show that cannot be added leaves no plan behind, so the owner can retry
// once it can be (R3).
func TestOpenWithoutTheShowLeavesNoPlan(t *testing.T) {
	c, db := newService(t)
	in := OpenInput{TmdbID: 7}
	if _, err := c.Open(t.Context(), in, "Paul"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("no library: %v", err)
	}
	if plans, err := db.ListBingePlans(t.Context()); err != nil || len(plans) != 0 {
		t.Fatalf("a failed open left %+v %v", plans, err)
	}
	show(t, db, false)
	if _, err := c.Open(t.Context(), in, "Paul"); err != nil {
		t.Fatalf("retry: %v", err)
	}
}

// The per-plan lock map holds only plans in use: an ended plan leaves no
// entry behind.
func TestPlanLocksArePruned(t *testing.T) {
	c, db := newService(t)
	plan := c.approved(t, show(t, db, false))
	if _, err := c.End(t.Context(), plan.ID); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.locks) != 0 {
		t.Fatalf("locks = %v", c.locks)
	}
}

// Approving re-reads the plan under its lock after adding the show: a plan
// declined meanwhile is not approved (R2).
func TestApproveRechecksUnderTheLock(t *testing.T) {
	c, db := newService(t)
	plan, _ := c.Start(t.Context(), StartRequest{Person: Person{Issuer: issuer, UserID: "sam"}, ItemID: show(t, db, false), TmdbID: 7})
	release := c.lock(plan.ID)
	done := make(chan error, 1)
	go func() { _, err := c.Approve(t.Context(), plan.ID, ApproveInput{}, "Paul"); done <- err }()
	// Approve has read the plan as pending and now waits for the lock.
	for {
		c.mu.Lock()
		refs := c.locks[plan.ID].refs
		c.mu.Unlock()
		if refs == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cur, _ := db.GetBingePlan(t.Context(), plan.ID)
	cur.State, cur.DeclinedReason, cur.Waiting = StateDeclined, "no", WaitingNone
	if err := db.SaveBingePlan(t.Context(), cur); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; !errors.Is(err, ErrConflict) {
		t.Fatalf("approve after a decline: %v", err)
	}
}

// §2: the owner removes a member at once; on a plan they opened, the
// removed person's next join waits for the owner, and a declined one
// stays out until the owner says yes.
func TestOwnerRemovesAMember(t *testing.T) {
	c, db := newService(t)
	show(t, db, false)
	v, err := c.Open(t.Context(), OpenInput{TmdbID: 7}, "Paul")
	if err != nil {
		t.Fatal(err)
	}
	mia := Person{Issuer: issuer, UserID: "mia", Name: "Mia"}
	sam := Person{Issuer: issuer, UserID: "sam", Name: "Sam"}
	for _, p := range []Person{mia, sam} {
		if _, err := c.Join(t.Context(), JoinRequest{Person: p, PlanID: v.ID}); err != nil {
			t.Fatal(err)
		}
	}
	memberID := func(user string) int64 {
		ms, _ := db.BingeMembers(t.Context(), v.ID)
		for _, m := range ms {
			if m.UserID == user {
				return m.ID
			}
		}
		t.Fatalf("no member %s", user)
		return 0
	}
	stateOf := func(user string) string {
		ms, _ := db.BingeMembers(t.Context(), v.ID)
		for _, m := range ms {
			if m.UserID == user {
				return m.State
			}
		}
		return ""
	}
	got, err := c.RemoveMember(t.Context(), v.ID, memberID("mia"))
	if err != nil || got.State != StateActive || stateOf("mia") != string(MemberDeclined) || stateOf("sam") != string(MemberActive) {
		t.Fatalf("remove: %+v %v", got.BingePlan, err)
	}
	if _, err := c.RemoveMember(t.Context(), v.ID, memberID("mia")); !errors.Is(err, ErrConflict) {
		t.Fatalf("removing twice: %v", err)
	}
	// Cinema no longer offers her the plan to join at once.
	st, _ := c.PersonStatus(t.Context(), mia)
	if joinable, _ := st["open_plans"].([]map[string]any); len(joinable) != 0 {
		t.Fatalf("a removed person is offered the open plan: %+v", st)
	}
	// Leaving does not undo the removal.
	if _, err := c.Leave(t.Context(), mia, v.ID); err != nil || stateOf("mia") != string(MemberDeclined) {
		t.Fatalf("leave after removal: %s %v", stateOf("mia"), err)
	}
	// Her join waits for the owner, though the plan is open to anyone, and
	// asking again, with an invitation or not, does not let her in.
	for _, inv := range []string{"", "", "inv-1"} {
		if _, err := c.Join(t.Context(), JoinRequest{Person: mia, PlanID: v.ID, Invitation: inv}); err != nil || stateOf("mia") != string(MemberPending) {
			t.Fatalf("join after removal (invitation %q): %s %v", inv, stateOf("mia"), err)
		}
	}
	st, _ = c.PersonStatus(t.Context(), mia)
	if joinable, _ := st["open_plans"].([]map[string]any); len(joinable) != 0 {
		t.Fatalf("a removed person's waiting request is offered the open plan: %+v", st)
	}
	if _, err := c.DecideMember(t.Context(), v.ID, memberID("mia"), false); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Join(t.Context(), JoinRequest{Person: mia, PlanID: v.ID}); err != nil || stateOf("mia") != string(MemberPending) {
		t.Fatalf("join after a declined rejoin: %s %v", stateOf("mia"), err)
	}
	if _, err := c.DecideMember(t.Context(), v.ID, memberID("mia"), true); err != nil || stateOf("mia") != string(MemberActive) {
		t.Fatalf("approved rejoin: %s %v", stateOf("mia"), err)
	}
	// Removing everyone leaves an open plan waiting, not ended.
	for _, u := range []string{"mia", "sam"} {
		if got, err = c.RemoveMember(t.Context(), v.ID, memberID(u)); err != nil {
			t.Fatal(err)
		}
	}
	if got.State != StateDormant || got.Waiting != WaitingJoin {
		t.Fatalf("open plan with everyone removed: %+v", got.BingePlan)
	}
}

// §2: removing the last member of a plan Cinema asked for ends it, as the
// owner's act.
func TestRemovingTheLastMemberEndsARequestedPlan(t *testing.T) {
	c, db := newService(t)
	item := show(t, db, false)
	plan := c.approved(t, item)
	ms, _ := db.BingeMembers(t.Context(), plan.ID)
	if len(ms) != 1 {
		t.Fatalf("members = %+v", ms)
	}
	got, err := c.RemoveMember(t.Context(), plan.ID, ms[0].ID)
	if err != nil || got.State != StateEnded || got.EndReason != EndOwner {
		t.Fatalf("remove the only member: %+v %v", got.BingePlan, err)
	}
}

// Contract §4.8: the person whose request the owner declined is told so, with
// the reason, for a week; nobody else is, and a newer plan replaces it.
func TestTheRequesterIsToldWhyTheirPlanWasDeclined(t *testing.T) {
	c, db := newService(t)
	item := show(t, db, false)
	sam := Person{Issuer: issuer, UserID: "sam", Name: "sam"}
	start := func() domain.BingePlan {
		t.Helper()
		plan, err := c.Start(t.Context(), StartRequest{Person: sam, ItemID: item, TmdbID: 7})
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	read := func(who Person) map[string]any {
		t.Helper()
		st, err := c.ShowStatus(t.Context(), item, 7, who)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	plan := start()
	if _, err := c.Decline(t.Context(), plan.ID, "No room until January"); err != nil {
		t.Fatal(err)
	}
	st := read(sam)
	if st["state"] != "declined" || st["declined_reason"] != "No room until January" || st["plan_id"] != plan.ID {
		t.Fatalf("the requester is told why: %v", st)
	}
	for name, who := range map[string]Person{
		"someone else":      {Issuer: issuer, UserID: "mia"},
		"an admin":          {Issuer: issuer, UserID: "paul", Admin: true},
		"an anonymous read": {Issuer: issuer},
		"another server":    {Issuer: "other", UserID: "sam"},
	} {
		if st := read(who); st["state"] != "none" || st["declined_reason"] != nil {
			t.Fatalf("%s sees no plan: %v", name, st)
		}
	}
	// The owner's own attempt whose approval failed is saved the same way.
	if own, _, err := db.CreateBingePlan(t.Context(), domain.BingePlan{MediaItemID: item, TmdbID: 7, Title: "Show",
		State: StatePending, Issuer: issuer, OpenJoin: true, Lookahead: 3, KeepAfter: 1, PauseDays: 21}, domain.BingeMember{}, nil); err != nil {
		t.Fatal(err)
	} else {
		own.State, own.EndedAt = StateDeclined, c.at
		if err := db.SaveBingePlan(t.Context(), own); err != nil {
			t.Fatal(err)
		}
	}
	if st := read(sam); st["state"] != "declined" || st["plan_id"] != plan.ID {
		t.Fatalf("the owner's own failed attempt does not hide the answer: %v", st)
	}
	declined := c.at
	c.at = declined.Add(7*24*time.Hour - time.Second)
	if st := read(sam); st["state"] != "declined" {
		t.Fatalf("still told within the week: %v", st)
	}
	c.at = declined.Add(7 * 24 * time.Hour)
	if st := read(sam); st["state"] != "none" {
		t.Fatalf("a week later the show has no plan: %v", st)
	}
	c.at = declined.Add(time.Hour)
	again := start()
	if st := read(sam); st["state"] != StatePending || st["plan_id"] != again.ID {
		t.Fatalf("a new request replaces the refusal: %v", st)
	}
	if _, err := c.End(t.Context(), again.ID); err != nil {
		t.Fatal(err)
	}
	if st := read(sam); st["state"] != "none" {
		t.Fatalf("the older refusal does not come back: %v", st)
	}
}
