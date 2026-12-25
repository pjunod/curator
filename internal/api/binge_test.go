package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apigen "github.com/pjunod/monarr/internal/api/gen"
	"github.com/pjunod/monarr/internal/app/binge"
	"github.com/pjunod/monarr/internal/app/library"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/bus"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

const (
	bingeIssuer = "4f0a0000-0000-4000-8000-000000000001"
	samID       = "77b20000-0000-4000-8000-000000000001"
	miaID       = "5d900000-0000-4000-8000-000000000001"
	paulID      = "9c1e0000-0000-4000-8000-000000000001"
)

// bingeShow is a six-episode show that has aired, with E1 on disk, plus a
// special that a plan must never count.
func bingeShow(t *testing.T, db *sqlite.DB) int64 {
	t.Helper()
	eps := []domain.Episode{}
	for e := 1; e <= 6; e++ {
		eps = append(eps, domain.Episode{SeasonNumber: 1, EpisodeNumber: e, AirDate: "2025-01-0" + fmt.Sprint(e)})
	}
	id, err := db.CreateMediaItem(t.Context(), domain.MediaItem{
		Kind: domain.KindSeries, Title: "Severance", Year: 2022, Monitored: true,
		IDs: domain.ExternalIDs{TMDB: 95396, IMDB: "tt11280740"},
		Seasons: []domain.Season{
			{Number: 0, Episodes: []domain.Episode{{SeasonNumber: 0, EpisodeNumber: 1, AirDate: "2025-01-01"}}},
			{Number: 1, Episodes: eps},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	item, err := db.GetMediaItemFull(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	var e1 int64
	for _, s := range item.Seasons {
		for _, e := range s.Episodes {
			if s.Number == 1 && e.EpisodeNumber == 1 {
				e1 = e.ID
			}
		}
	}
	res, err := db.W.ExecContext(t.Context(), `INSERT INTO media_files(media_item_id,path,size,added_at) VALUES(?,?,?,?)`,
		id, "/tv/Severance/S01E01.mkv", int64(2)<<30, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	fid, _ := res.LastInsertId()
	if _, err := db.W.ExecContext(t.Context(), `INSERT INTO media_file_episodes(media_file_id,episode_id) VALUES(?,?)`, fid, e1); err != nil {
		t.Fatal(err)
	}
	return id
}

func planEvent(event, userID, user string, extra map[string]any) map[string]any {
	body := map[string]any{"event": event, "issuer": bingeIssuer, "user_id": userID, "user": user,
		"at": time.Now().Unix(), "seq": 1}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func startEvent(userID, user string, invitations int) map[string]any {
	return planEvent("binge_start", userID, user, map[string]any{
		"kind": "show", "tmdb": 95396, "from": map[string]int{"season": 1, "episode": 1}, "invitations": invitations,
	})
}

func planID(t *testing.T, out map[string]any) int64 {
	t.Helper()
	id, ok := out["plan_id"].(float64)
	if !ok {
		t.Fatalf("no plan_id: %v", out)
	}
	return int64(id)
}

// ownerCall invokes an owner handler and decodes the plan it answers.
func ownerCall(t *testing.T, h func(http.ResponseWriter, *http.Request), body any) (int, binge.PlanView) {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	req := httptest.NewRequest("POST", "/api/v1/binge/plans/1", bytes.NewReader(raw))
	rr := httptest.NewRecorder()
	h(rr, req)
	var v binge.PlanView
	_ = json.Unmarshal(rr.Body.Bytes(), &v)
	return rr.Code, v
}

// Plan events act on people, and members never match by name, so an
// identity Curator cannot verify is refused rather than kept by username.
func TestBingeEventsNeedAVerifiedIdentity(t *testing.T) {
	srv, db := watchServer(t)
	bingeShow(t, db)
	if code, out := postWatched(t, srv, startEvent(samID, "sam", 1)); code != http.StatusForbidden {
		t.Fatalf("no Cinema connection: %d %v", code, out)
	}
	connectCinema(t, db, bingeIssuer)
	foreign := startEvent(samID, "sam", 1)
	foreign["issuer"] = "aaaa0000-0000-4000-8000-000000000001"
	if code, out := postWatched(t, srv, foreign); code != http.StatusForbidden {
		t.Fatalf("foreign issuer: %d %v", code, out)
	}
	anonymous := startEvent("", "sam", 1)
	delete(anonymous, "user_id")
	if code, out := postWatched(t, srv, anonymous); code != http.StatusForbidden {
		t.Fatalf("no user_id: %d %v", code, out)
	}
	// An event this build does not know stays matched:false without state.
	if code, out := postWatched(t, srv, map[string]any{"event": "binge_future", "kind": "show", "tmdb": 1}); code != 200 || out["state"] != nil {
		t.Fatalf("unknown event: %d %v", code, out)
	}
}

func TestBingePlanLifecycleOverTheWire(t *testing.T) {
	srv, db := watchServer(t)
	item := bingeShow(t, db)
	connectCinema(t, db, bingeIssuer)

	// Without a plan, the status read answers the start dialog's defaults.
	code, out := postWatched(t, srv, planEvent("binge_status", samID, "sam", map[string]any{"kind": "show", "tmdb": 95396}))
	if code != 200 || out["state"] != "none" || out["defaults"] == nil {
		t.Fatalf("status without plan: %d %v", code, out)
	}

	code, out = postWatched(t, srv, startEvent(samID, "sam", 1))
	if code != 200 || out["state"] != binge.StatePending {
		t.Fatalf("start: %d %v", code, out)
	}
	id := planID(t, out)
	// A second start for the show answers the plan that stands.
	if _, again := postWatched(t, srv, startEvent(paulID, "paul", 0)); planID(t, again) != id {
		t.Fatalf("second start made another plan: %v", again)
	}

	// The owner approves under the defaults: a budget from the show's
	// median episode (2 GiB) × (3 + 1 + 2).
	code, view := ownerCall(t, func(w http.ResponseWriter, r *http.Request) { srv.ApproveBingePlan(w, r, id) }, nil)
	if code != 200 || view.State != binge.StateActive || view.BudgetBytes != 12<<30 || view.ApprovedBy != "Owner" {
		t.Fatalf("approve: %d %+v", code, view.BingePlan)
	}
	if view.Lead == nil || *view.Lead != (binge.Ep{Season: 1, Episode: 1}) || len(view.Window) != 3 {
		t.Fatalf("window: lead %v window %v", view.Lead, view.Window)
	}

	// An invitation the approval allows makes an active member; a second
	// one is a join awaiting the owner.
	code, out = postWatched(t, srv, planEvent("binge_join", miaID, "mia", map[string]any{"plan_id": id, "invitation": "inv_1"}))
	if code != 200 || out["state"] != binge.StateActive {
		t.Fatalf("join: %d %v", code, out)
	}
	postWatched(t, srv, planEvent("binge_join", paulID, "paul", map[string]any{"plan_id": id, "invitation": "inv_2"}))
	members := map[string]string{}
	var paulMember int64
	plan, _ := srv.bingeService().Get(t.Context(), id)
	for _, m := range plan.Members {
		members[m.UserID] = m.State
		if m.UserID == paulID {
			paulMember = m.ID
		}
	}
	if members[samID] != "active" || members[miaID] != "active" || members[paulID] != "pending" {
		t.Fatalf("members = %v", members)
	}
	code, view = ownerCall(t, func(w http.ResponseWriter, r *http.Request) { srv.ApproveBingeMember(w, r, id, paulMember) }, nil)
	if code != 200 {
		t.Fatalf("approve member: %d", code)
	}

	// Members see members; anyone else sees the state and the episodes.
	_, out = postWatched(t, srv, planEvent("binge_status", miaID, "mia", map[string]any{"kind": "show", "tmdb": 95396}))
	if out["members"] == nil || out["state"] != binge.StateActive {
		t.Fatalf("member's status: %v", out)
	}
	// Every regular episode has a state: E1 on disk, the window's missing
	// episodes admitted (searching), the rest outside it; specials never
	// appear.
	eps, _ := out["episodes"].([]any)
	states := []string{}
	for _, e := range eps {
		states = append(states, e.(map[string]any)["state"].(string))
	}
	if fmt.Sprint(states) != "[ready searching searching not_in_window not_in_window not_in_window]" {
		t.Fatalf("episodes: %v", eps)
	}
	_, out = postWatched(t, srv, planEvent("binge_status", "stranger", "x", map[string]any{"kind": "show", "tmdb": 95396}))
	if out["members"] != nil || out["episodes"] == nil {
		t.Fatalf("stranger's status: %v", out)
	}
	_, out = postWatched(t, srv, planEvent("binge_status", "admin-1", "admin", map[string]any{"kind": "show", "tmdb": 95396, "admin": true}))
	if members, _ := out["members"].([]any); len(members) != 3 {
		t.Fatalf("a Cinema admin sees members and positions: %v", out)
	}
	_, out = postWatched(t, srv, planEvent("binge_status", miaID, "mia", nil))
	if out["state"] != "ok" {
		t.Fatalf("the list form carries state ok: %v", out)
	}
	if plans, _ := out["plans"].([]any); len(plans) != 1 {
		t.Fatalf("mia's plans: %v", out)
	}
	if shows, _ := out["plan_shows"].([]any); len(shows) != 1 || shows[0].(map[string]any)["imdb"] != "tt11280740" {
		t.Fatalf("plan_shows: %v", out)
	}

	// A non-member's hold is kept against the plan without a name.
	code, out = postWatched(t, srv, map[string]any{"event": "holder", "kind": "episode", "tmdb": 95396, "season": 1,
		"episode": 1, "holder_ref": "h_1", "finished": false, "issuer": bingeIssuer, "at": time.Now().Unix()})
	if code != 200 || out["state"] != binge.StateActive {
		t.Fatalf("holder: %d %v", code, out)
	}
	if holds, _ := db.BingeHolds(t.Context(), id); len(holds) != 1 {
		t.Fatalf("holds = %v", holds)
	}

	// Leaving is always allowed; only the requester may end it.
	if code, out = postWatched(t, srv, planEvent("binge_leave", paulID, "paul", map[string]any{"plan_id": id})); code != 200 {
		t.Fatalf("leave: %d %v", code, out)
	}
	if code, out = postWatched(t, srv, planEvent("binge_end", miaID, "mia", map[string]any{"plan_id": id})); code != http.StatusForbidden {
		t.Fatalf("end by a member: %d %v", code, out)
	}
	if code, out = postWatched(t, srv, planEvent("binge_end", "stranger", "x", map[string]any{"plan_id": id, "admin": false})); code != http.StatusForbidden {
		t.Fatalf("end by a non-admin stranger: %d %v", code, out)
	}
	code, out = postWatched(t, srv, planEvent("binge_end", samID, "sam", map[string]any{"plan_id": id}))
	if code != 200 || out["state"] != binge.StateEnded {
		t.Fatalf("end by the requester: %d %v", code, out)
	}
	// Repeating it changes nothing.
	if code, out = postWatched(t, srv, planEvent("binge_end", samID, "sam", map[string]any{"plan_id": id})); code != 200 || out["state"] != binge.StateEnded {
		t.Fatalf("repeat end: %d %v", code, out)
	}
	_ = item
}

func TestPausedMemberRejoinsAndPlayingWakesThem(t *testing.T) {
	srv, db := watchServer(t)
	item := bingeShow(t, db)
	connectCinema(t, db, bingeIssuer)
	_, out := postWatched(t, srv, startEvent(samID, "sam", 1))
	id := planID(t, out)
	ownerCall(t, func(w http.ResponseWriter, r *http.Request) { srv.ApproveBingePlan(w, r, id) }, nil)
	postWatched(t, srv, planEvent("binge_join", miaID, "mia", map[string]any{"plan_id": id, "invitation": "inv_1"}))
	pause := func(user string) {
		if _, err := db.W.ExecContext(t.Context(), `UPDATE binge_members SET state='paused', paused_at=?, last_activity_at=? WHERE user_id=?`,
			time.Now().Add(-time.Hour).UnixMilli(), time.Now().Add(-2*time.Hour).UnixMilli(), user); err != nil {
			t.Fatal(err)
		}
	}
	state := func(user string) string {
		members, _ := db.BingeMembers(t.Context(), id)
		for _, m := range members {
			if m.UserID == user {
				return m.State
			}
		}
		return ""
	}

	pause(miaID)
	code, out := postWatched(t, srv, planEvent("binge_join", miaID, "mia", map[string]any{"plan_id": id, "from": map[string]int{"season": 1, "episode": 3}}))
	if code != 200 || state(miaID) != "active" {
		t.Fatalf("pick up: %d %v %s", code, out, state(miaID))
	}

	pause(samID)
	watch := identityEvent("started", 1, 50)
	watch["user_id"], watch["user"] = samID, "sam"
	if code, out := postWatched(t, srv, watch); code != 200 || out["applied"] != true {
		t.Fatalf("watch: %d %v", code, out)
	}
	if state(samID) != "active" {
		t.Fatalf("playing the show must wake a paused member, got %s", state(samID))
	}

	// binge_sync: an entry older than the last seq applied is ignored.
	sync := func(seq int) map[string]any {
		return map[string]any{"event": "binge_sync", "plan_id": id, "issuer": bingeIssuer, "at": time.Now().Unix(),
			"members": []map[string]any{{"user_id": samID, "seq": seq, "watched": [][]int{{1, 1}}}}}
	}
	if code, out := postWatched(t, srv, sync(10)); code != 200 || out["applied"] != float64(0) {
		t.Fatalf("stale sync: %d %v", code, out)
	}
	if code, out := postWatched(t, srv, sync(60)); code != 200 || out["applied"] != float64(1) {
		t.Fatalf("fresh sync: %d %v", code, out)
	}
	if entries, _ := db.BingeSync(t.Context(), id); len(entries) != 1 || entries[0].ReceivedAt.IsZero() {
		t.Fatalf("snapshot entries = %+v", entries)
	}
	_ = item
}

// A requester linked to an active Curator owner is approving by asking.
func TestAnOwnersStartIsApprovedAtOnce(t *testing.T) {
	srv, db := watchServer(t)
	bingeShow(t, db)
	connectCinema(t, db, bingeIssuer)
	ctx := t.Context()
	res, err := db.W.ExecContext(ctx, `INSERT INTO household_accounts(username,display_name,password_hash,role,created_at) VALUES('paul','Paul','x','owner',0)`)
	if err != nil {
		t.Fatal(err)
	}
	acct, _ := res.LastInsertId()
	conn, _ := db.CinemaConnection(ctx)
	if _, err := db.W.ExecContext(ctx, `INSERT INTO cinema_links(account_id,issuer,subject,connection_generation) VALUES(?,?,?,?)`,
		acct, bingeIssuer, paulID, conn.Generation); err != nil {
		t.Fatal(err)
	}
	code, out := postWatched(t, srv, startEvent(paulID, "paul", 0))
	if code != 200 || out["state"] != binge.StateActive {
		t.Fatalf("owner's start: %d %v", code, out)
	}
	if plan, _ := db.GetBingePlan(ctx, planID(t, out)); plan.ApprovedBy != "Paul" || plan.BudgetBytes == 0 {
		t.Fatalf("plan = %+v", plan)
	}
}

// A Cinema admin may end a plan they are not in.
func TestACinemaAdminMayEndAPlan(t *testing.T) {
	srv, db := watchServer(t)
	bingeShow(t, db)
	connectCinema(t, db, bingeIssuer)
	_, out := postWatched(t, srv, startEvent(samID, "sam", 0))
	id := planID(t, out)
	code, out := postWatched(t, srv, planEvent("binge_end", paulID, "paul", map[string]any{"plan_id": id, "admin": true}))
	if code != 200 || out["state"] != binge.StateEnded {
		t.Fatalf("admin end: %d %v", code, out)
	}
	if plan, _ := db.GetBingePlan(t.Context(), id); plan.EndReason != binge.EndAdmin || plan.EndedBy != paulID {
		t.Fatalf("end reason = %q by %q: the admin's identity is recorded", plan.EndReason, plan.EndedBy)
	}
}

func TestOwnerDecisionsOnPlans(t *testing.T) {
	srv, db := watchServer(t)
	connectCinema(t, db, bingeIssuer)
	// A show Curator does not have: the plan names it by tmdb until approval.
	start := startEvent(samID, "sam", 0)
	start["tmdb"] = 4242
	code, out := postWatched(t, srv, start)
	if code != 200 || out["state"] != binge.StatePending {
		t.Fatalf("start: %d %v", code, out)
	}
	id := planID(t, out)
	if code, _ := ownerCall(t, func(w http.ResponseWriter, r *http.Request) { srv.ApproveBingePlan(w, r, id) }, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("approving without a library to add the show: %d", code)
	}
	if code, _ := ownerCall(t, func(w http.ResponseWriter, r *http.Request) { srv.UpdateBingePlan(w, r, id) }, map[string]any{"pauseDays": 5}); code != http.StatusBadRequest {
		t.Fatalf("pause days below 7: %d", code)
	}
	if code, v := ownerCall(t, func(w http.ResponseWriter, r *http.Request) { srv.UpdateBingePlan(w, r, id) }, map[string]any{"pauseDays": 30}); code != 200 || v.PauseDays != 30 {
		t.Fatalf("pause days 30: %d %+v", code, v.BingePlan)
	}
	if code, _ := ownerCall(t, func(w http.ResponseWriter, r *http.Request) { srv.DeclineBingePlan(w, r, id) }, map[string]any{"reason": " "}); code != http.StatusBadRequest {
		t.Fatalf("decline without a reason: %d", code)
	}
	code, v := ownerCall(t, func(w http.ResponseWriter, r *http.Request) { srv.DeclineBingePlan(w, r, id) }, map[string]any{"reason": "Disk is full"})
	if code != 200 || v.State != binge.StateDeclined || v.DeclinedReason != "Disk is full" {
		t.Fatalf("decline: %d %+v", code, v.BingePlan)
	}
	_, out = postWatched(t, srv, planEvent("binge_status", samID, "sam", map[string]any{"kind": "show", "tmdb": 4242}))
	if out["state"] != binge.StateDeclined || out["open"] != false || out["declined_reason"] != "Disk is full" {
		t.Fatalf("the person who asked is told why: %v", out)
	}
	if _, out = postWatched(t, srv, planEvent("binge_status", paulID, "paul", map[string]any{"kind": "show", "tmdb": 4242, "admin": true})); out["state"] != "none" {
		t.Fatalf("a declined plan is not open: %v", out)
	}
	if code, _ := ownerCall(t, func(w http.ResponseWriter, r *http.Request) { srv.EndBingePlan(w, r, id) }, nil); code != http.StatusConflict {
		t.Fatalf("ending a declined plan: %d", code)
	}
	if code, _ := ownerCall(t, func(w http.ResponseWriter, r *http.Request) { srv.GetBingePlan(w, r, 999) }, nil); code != http.StatusNotFound {
		t.Fatalf("unknown plan: %d", code)
	}
	req := httptest.NewRequest("GET", "/api/v1/binge/plans", nil)
	rr := httptest.NewRecorder()
	srv.ListBingePlans(rr, req)
	var list []binge.PlanView
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || len(list) != 1 {
		t.Fatalf("list: %v %s", err, rr.Body.String())
	}
}

// The owner turns binge on for a show; anyone in Cinema joins it at once.
func TestOwnerTurnsBingeOn(t *testing.T) {
	srv, db := watchServer(t)
	b := bus.New(nil)
	t.Cleanup(b.Close)
	srv.deps.Library = library.New(db, stubProvider{configured: true}, b, nil)
	item := bingeShow(t, db)
	if code, _ := ownerCall(t, srv.CreateBingePlan, map[string]any{"tmdbId": 95396}); code != http.StatusBadRequest {
		t.Fatalf("turning binge on with no Cinema connected: %d", code)
	}
	connectCinema(t, db, bingeIssuer)
	code, v := ownerCall(t, srv.CreateBingePlan, map[string]any{"tmdbId": 95396, "pauseDays": 30})
	if code != 200 || !v.OpenJoin || v.State != binge.StateDormant || v.Waiting != binge.WaitingJoin || v.PauseDays != 30 || len(v.Members) != 0 {
		t.Fatalf("turn on: %d %+v", code, v.BingePlan)
	}
	// binge_status without ids offers mia the open plan, and her
	// binge_join makes her a member with no owner decision.
	_, out := postWatched(t, srv, planEvent("binge_status", miaID, "mia", nil))
	if plans, _ := out["open_plans"].([]any); len(plans) != 1 || plans[0].(map[string]any)["open"] != true {
		t.Fatalf("open status: %v", out)
	}
	_, out = postWatched(t, srv, planEvent("binge_join", miaID, "mia", map[string]any{"plan_id": v.ID}))
	if out["state"] == binge.StateDormant || out["waiting"] == binge.WaitingJoin {
		t.Fatalf("open join: %v", out)
	}
	if code, _ := ownerCall(t, srv.CreateBingePlan, map[string]any{"tmdbId": 95396}); code != http.StatusConflict {
		t.Fatalf("turning binge on twice: %d", code)
	}
	// The owner removes her; her next join waits for them.
	members, _ := db.BingeMembers(t.Context(), v.ID)
	if len(members) != 1 {
		t.Fatalf("members = %+v", members)
	}
	rr0 := httptest.NewRecorder()
	srv.RemoveBingeMember(rr0, httptest.NewRequest("POST", "/", nil), v.ID, members[0].ID)
	if rr0.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", rr0.Code, rr0.Body.String())
	}
	rr0 = httptest.NewRecorder()
	srv.RemoveBingeMember(rr0, httptest.NewRequest("POST", "/", nil), v.ID, members[0].ID)
	if rr0.Code != http.StatusConflict {
		t.Fatalf("removing twice: %d", rr0.Code)
	}
	_, out = postWatched(t, srv, planEvent("binge_join", miaID, "mia", map[string]any{"plan_id": v.ID}))
	if m, _ := db.BingeMembers(t.Context(), v.ID); m[0].State != string(binge.MemberPending) {
		t.Fatalf("join after removal: %+v %v", m[0], out)
	}
	// The show Curator had is switched to the binge mode, and switching it
	// back out is turning binge off.
	if got, _ := db.GetMediaItemFull(t.Context(), item); got.Monitor != domain.MonitorBinge {
		t.Fatalf("monitor after turning binge on = %q", got.Monitor)
	}
	req := httptest.NewRequest("PATCH", "/api/v1/library/1", strings.NewReader(`{"monitor":"all"}`))
	rr := httptest.NewRecorder()
	srv.UpdateLibraryItem(rr, req, item)
	if rr.Code != http.StatusOK {
		t.Fatalf("mode change: %d %s", rr.Code, rr.Body.String())
	}
	if p, _ := db.GetBingePlan(t.Context(), v.ID); p.State != binge.StateEnded || p.EndReason != binge.EndOwner {
		t.Fatalf("after switching out of binge: %+v", p)
	}
}

// The owner sees what an approval or a start would freeze, and the budget
// estimate, before committing (ADR 0033 §11), and an open plan's view
// carries each episode's state and its holder count for the series panel.
func TestOwnerSeesDefaultsAndEpisodeStates(t *testing.T) {
	srv, db := watchServer(t)
	item := bingeShow(t, db)
	connectCinema(t, db, bingeIssuer)

	defaults := func(tmdb int64, profile *int64, plan ...int64) (int, binge.PlanDefaults) {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/v1/binge/defaults", nil)
		rr := httptest.NewRecorder()
		params := apigen.GetBingeDefaultsParams{TmdbId: tmdb, ProfileId: profile}
		if len(plan) > 0 {
			params.PlanId = &plan[0]
		}
		srv.GetBingeDefaults(rr, req, params)
		var d binge.PlanDefaults
		_ = json.Unmarshal(rr.Body.Bytes(), &d)
		return rr.Code, d
	}
	unknownProfile := int64(999)
	// The show's median episode (2 GiB) × (3 + 1 + 2), as the approval
	// would set it.
	code, d := defaults(95396, nil)
	if code != 200 || d.MediaItemID != item || d.BudgetEstimate != 12<<30 || d.EpisodeBytes != 2<<30 ||
		d.PauseDays != 21 || d.Lookahead != 3 || d.KeepAfter != 1 || d.ProfileID == 0 {
		t.Fatalf("defaults for a show in the library: %d %+v", code, d)
	}
	// A show Curator does not have takes the profile's typical size.
	if code, d = defaults(4242, nil); code != 200 || d.MediaItemID != 0 || d.BudgetEstimate <= 0 || d.RootFolderID != 0 {
		t.Fatalf("defaults for a show not in the library: %d %+v", code, d)
	}
	if code, _ = defaults(95396, &unknownProfile); code != http.StatusBadRequest {
		t.Fatalf("an unknown profile: %d", code)
	}
	if code, _ = defaults(0, nil); code != http.StatusBadRequest {
		t.Fatalf("no show: %d", code)
	}

	_, out := postWatched(t, srv, startEvent(samID, "sam", 0))
	id := planID(t, out)
	// An episode the owner offloaded inside Sam's window: the approval
	// preview names it before approving re-acquires it (§6).
	if _, err := db.W.ExecContext(t.Context(), `UPDATE episodes SET offloaded_at=1 WHERE media_item_id=? AND season_number=1 AND episode_number=2`, item); err != nil {
		t.Fatal(err)
	}
	if code, d = defaults(95396, nil, id); code != 200 || fmt.Sprint(d.Reacquire) != "[{1 2}]" {
		t.Fatalf("approval preview: %d %+v", code, d)
	}
	if code, _ = defaults(4242, nil, id); code != http.StatusBadRequest {
		t.Fatalf("a plan for another show: %d", code)
	}
	code, approved := ownerCall(t, func(w http.ResponseWriter, r *http.Request) { srv.ApproveBingePlan(w, r, id) }, nil)
	if code != 200 || fmt.Sprint(approved.Reacquire) != "[{1 2}]" || approved.Episodes != nil {
		t.Fatalf("approve: %d reacquire %v episodes %v", code, approved.Reacquire, approved.Episodes)
	}
	// The list leaves an active plan's episode states to the plan's own read.
	listReq := httptest.NewRequest("GET", "/api/v1/binge/plans", nil)
	listRR := httptest.NewRecorder()
	srv.ListBingePlans(listRR, listReq)
	var list []binge.PlanView
	if err := json.Unmarshal(listRR.Body.Bytes(), &list); err != nil || len(list) != 1 || list[0].Episodes != nil {
		t.Fatalf("list: %v %s", err, listRR.Body.String())
	}
	for _, ref := range []string{"h_1", "h_1", "h_2"} {
		postWatched(t, srv, map[string]any{"event": "holder", "kind": "episode", "tmdb": 95396, "season": 1,
			"episode": 1, "holder_ref": ref, "finished": false, "issuer": bingeIssuer, "at": time.Now().Unix()})
	}
	code, v := ownerCall(t, func(w http.ResponseWriter, r *http.Request) { srv.GetBingePlan(w, r, id) }, nil)
	states := []any{}
	for _, e := range v.Episodes {
		states = append(states, e["state"])
	}
	if code != 200 || v.Holders != 2 || fmt.Sprint(states) != "[ready searching searching not_in_window not_in_window not_in_window]" {
		t.Fatalf("plan view: %d holders %d episodes %v", code, v.Holders, v.Episodes)
	}
	// An ended plan carries no episode states.
	if code, v = ownerCall(t, func(w http.ResponseWriter, r *http.Request) { srv.EndBingePlan(w, r, id) }, nil); code != 200 || v.Episodes != nil {
		t.Fatalf("ended plan: %d %v", code, v.Episodes)
	}
}
