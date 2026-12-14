package binge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/pjunod/monarr/internal/app/library"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// Errors the callers map to answers.
var (
	ErrNotFound    = errors.New("binge: no such plan or member")
	ErrForbidden   = errors.New("binge: not allowed for this person")
	ErrInvalid     = errors.New("binge: invalid request")
	ErrConflict    = errors.New("binge: the plan is not in a state that allows this")
	ErrUnavailable = errors.New("binge: the library cannot add the show right now")
)

// Service applies Cinema's plan events, the owner's decisions and the
// reconcile pass to stored plans, using the pure core for every rule.
type Service struct {
	db  *sqlite.DB
	lib *library.Service
	log *slog.Logger
	now func() time.Time
}

// New returns a Service. lib may be nil (tests): approving a plan for a show
// Curator does not have then answers ErrUnavailable.
func New(db *sqlite.DB, lib *library.Service, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: db, lib: lib, log: log, now: time.Now}
}

// Person is a verified Cinema identity (contract §4.8): the issuer is the
// connected Cinema's and the user id is the user's permanent wire UUID.
type Person struct {
	Issuer, UserID, Name string
	// Admin: Cinema asserts the person is a Cinema admin. Cinema is
	// authenticated by its API key, so this is trusted as far as the
	// identity itself is.
	Admin bool
}

// StartRequest is binge_start.
type StartRequest struct {
	Person
	ItemID      int64 // 0 when the show is not in the library
	TmdbID      int64
	From        Ep
	Invitations int
}

// Start creates a plan in pending_approval with its requester as the first
// active member, or answers the show's open plan when it already has one
// (the existing plan stands). A requester linked to an active Curator owner
// account is approving by asking (ADR 0033 §11), so the plan is approved at
// once under the defaults.
func (s *Service) Start(ctx context.Context, r StartRequest) (domain.BingePlan, error) {
	if r.Invitations < 0 || r.Invitations > 50 {
		return domain.BingePlan{}, fmt.Errorf("%w: invitations must be 0-50", ErrInvalid)
	}
	from := normalFrom(r.From)
	conn, err := s.db.CinemaConnection(ctx)
	if err != nil {
		return domain.BingePlan{}, err
	}
	pol := DefaultPolicy()
	now := s.now()
	plan := domain.BingePlan{
		MediaItemID: r.ItemID, TmdbID: r.TmdbID, State: StatePending, Waiting: WaitingApproval,
		Issuer: r.Issuer, ConnectionGeneration: conn.Generation, RequesterUserID: r.UserID,
		RequesterName: r.Name, Invitations: r.Invitations, Lookahead: pol.Lookahead, KeepAfter: pol.KeepAfter,
		WaitPlaybackSecs: int64(pol.WaitPlayback / time.Second), WaitMarkSecs: int64(pol.WaitMark / time.Second),
		PauseDays: pol.PauseDays, SkipDays: pol.SkipDays,
	}
	requester := domain.BingeMember{
		Issuer: r.Issuer, UserID: r.UserID, Name: r.Name, FromSeason: from.Season, FromEpisode: from.Episode,
		State: string(MemberActive), JoinedBy: "requester", JoinedAt: now, LastActivity: now,
	}
	plan, created, err := s.db.CreateBingePlan(ctx, plan, requester)
	if err != nil || !created {
		return plan, err
	}
	if approver, ok := s.ownerLinked(ctx, r.Person, conn); ok {
		if approved, err := s.approve(ctx, plan, ApproveInput{}, approver); err != nil {
			// The plan stands as a request; the owner sees it and can
			// approve it by hand once the show can be added.
			s.log.Warn("binge: could not approve an owner's plan at once", "plan", plan.ID, "err", err)
		} else {
			plan = approved
		}
	}
	return plan, nil
}

// ownerLinked reports whether the person is linked (ADR 0030 cinema_links)
// to an active Curator owner account on the current connection, and names
// the approver.
func (s *Service) ownerLinked(ctx context.Context, p Person, conn domain.CinemaConnection) (string, bool) {
	link, err := s.db.CinemaLinkForSubject(ctx, p.Issuer, p.UserID)
	if err != nil || link.ConnectionGeneration != conn.Generation {
		return "", false
	}
	acct, err := s.db.AccountByID(ctx, link.AccountID)
	if err != nil || acct.Role != "owner" || acct.Status != "active" {
		return "", false
	}
	if acct.DisplayName != "" {
		return acct.DisplayName, true
	}
	return acct.Username, true
}

func normalFrom(e Ep) Ep {
	if e.Season < 1 || e.Episode < 1 {
		return Ep{Season: 1, Episode: 1}
	}
	return e
}

// planFor reads an open-or-not plan and checks it belongs to the person's
// Cinema (ADR 0033 §1).
func (s *Service) planFor(ctx context.Context, id int64, issuer string) (domain.BingePlan, error) {
	plan, err := s.db.GetBingePlan(ctx, id)
	if errors.Is(err, sqlite.ErrNotFound) {
		return plan, ErrNotFound
	}
	if err != nil {
		return plan, err
	}
	if plan.Issuer != issuer {
		return plan, ErrForbidden
	}
	return plan, nil
}

func (s *Service) member(ctx context.Context, planID int64, p Person) (domain.BingeMember, bool, error) {
	members, err := s.db.BingeMembers(ctx, planID)
	if err != nil {
		return domain.BingeMember{}, false, err
	}
	for _, m := range members {
		if m.Issuer == p.Issuer && m.UserID == p.UserID {
			return m, true, nil
		}
	}
	return domain.BingeMember{PlanID: planID, Issuer: p.Issuer, UserID: p.UserID, Name: p.Name}, false, nil
}

// JoinRequest is binge_join.
type JoinRequest struct {
	Person
	PlanID     int64
	Invitation string
	From       *Ep
}

// Join applies binge_join (ADR 0033 §2, §4):
//
//   - an active or pending member: nothing changes (idempotent);
//   - a paused member: active again at once, at a new `from` if given;
//   - an invitation the approval still allows: an active member;
//   - anyone else: a pending join awaiting the owner.
func (s *Service) Join(ctx context.Context, r JoinRequest) (domain.BingePlan, error) {
	plan, err := s.planFor(ctx, r.PlanID, r.Issuer)
	if err != nil || !Open(plan.State) {
		return plan, err
	}
	m, _, err := s.member(ctx, plan.ID, r.Person)
	if err != nil {
		return plan, err
	}
	now := s.now()
	if r.Name != "" {
		m.Name = r.Name
	}
	if r.From != nil {
		from := normalFrom(*r.From)
		m.FromSeason, m.FromEpisode = from.Season, from.Episode
	} else if m.FromSeason == 0 {
		m.FromSeason, m.FromEpisode = 1, 1
	}
	switch MemberState(m.State) {
	case MemberActive:
		return plan, nil
	case MemberPaused:
		resume(&m, now)
		err = s.db.SaveBingeMember(ctx, m)
	case MemberPending:
		if r.Invitation == "" {
			return plan, nil
		}
		fallthrough
	default:
		m.JoinedAt, m.LastActivity, m.LeftAt = now, now, time.Time{}
		accepted := false
		if r.Invitation != "" {
			m.Invitation = r.Invitation
			if accepted, err = s.db.AcceptBingeInvitation(ctx, m); err != nil {
				return plan, err
			}
		}
		if !accepted {
			m.State, m.JoinedBy, m.Invitation = string(MemberPending), "approved", ""
			err = s.db.SaveBingeMember(ctx, m)
		}
	}
	if err != nil {
		return plan, err
	}
	return s.reconcileByID(ctx, plan.ID)
}

// resume makes a paused member active with a fresh pause clock: picking up
// is activity (§4).
func resume(m *domain.BingeMember, now time.Time) {
	m.State = string(MemberActive)
	m.LastActivity, m.ClockAccumulated, m.ClockRunningSince = now, 0, time.Time{}
}

// Leave applies binge_leave: always allowed, at once, idempotent.
func (s *Service) Leave(ctx context.Context, p Person, planID int64) (domain.BingePlan, error) {
	plan, err := s.planFor(ctx, planID, p.Issuer)
	if err != nil || !Open(plan.State) {
		return plan, err
	}
	m, ok, err := s.member(ctx, plan.ID, p)
	if err != nil || !ok || m.State == string(MemberLeft) || m.State == string(MemberDeclined) {
		return plan, err
	}
	m.State, m.LeftAt, m.ClockRunningSince = string(MemberLeft), s.now(), time.Time{}
	if err := s.db.SaveBingeMember(ctx, m); err != nil {
		return plan, err
	}
	return s.reconcileByID(ctx, plan.ID)
}

// EndByPerson applies binge_end: from the requester or a Cinema admin
// (contract §4.8); anyone else is refused.
func (s *Service) EndByPerson(ctx context.Context, p Person, planID int64) (domain.BingePlan, error) {
	plan, err := s.planFor(ctx, planID, p.Issuer)
	if err != nil || !Open(plan.State) {
		return plan, err
	}
	if plan.RequesterUserID != p.UserID && !p.Admin {
		return plan, ErrForbidden
	}
	reason := EndRequester
	if plan.RequesterUserID != p.UserID {
		reason = EndAdmin
	}
	return s.end(ctx, plan, reason)
}

// Hold records a non-member's playback on the open plan for a show. It
// reports false when the show has no open plan.
func (s *Service) Hold(ctx context.Context, issuer string, itemID int64, h domain.BingeHold) (domain.BingePlan, bool, error) {
	plan, err := s.db.OpenBingePlanForShow(ctx, itemID, 0)
	if errors.Is(err, sqlite.ErrNotFound) {
		return plan, false, nil
	}
	if err != nil {
		return plan, false, err
	}
	if plan.Issuer != issuer {
		return plan, false, ErrForbidden
	}
	if h.Ref == "" || h.Season < 1 || h.Episode < 1 {
		return plan, false, fmt.Errorf("%w: holder needs holder_ref, season and episode", ErrInvalid)
	}
	h.PlanID = plan.ID
	return plan, true, s.db.SaveBingeHold(ctx, h)
}

// Sync stores a binge_sync snapshot (§10) and reports how many member
// entries were newer than what Curator had applied.
func (s *Service) Sync(ctx context.Context, issuer string, planID int64, entries []domain.BingeSyncEntry, at time.Time) (domain.BingePlan, int, error) {
	plan, err := s.planFor(ctx, planID, issuer)
	if err != nil || !Open(plan.State) {
		return plan, 0, err
	}
	n, err := s.db.ApplyBingeSync(ctx, plan.ID, plan.MediaItemID, issuer, entries, at)
	return plan, n, err
}

// TouchShow re-evaluates the open plan for a show after a member's watch
// event, so a paused member who plays it is active again without waiting
// for the next pass (§4). Non-members change nothing.
func (s *Service) TouchShow(ctx context.Context, itemID int64, p Person) error {
	plan, err := s.db.OpenBingePlanForShow(ctx, itemID, 0)
	if errors.Is(err, sqlite.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, ok, err := s.member(ctx, plan.ID, p); err != nil || !ok {
		return err
	}
	_, err = s.reconcileByID(ctx, plan.ID)
	return err
}

// Reconcile is the minute pass (ADR 0033 §4, §7): pause clocks, dormancy,
// caught_up and complete, and the 90-day end, for every open plan. One
// plan's failure is logged and never stops the others.
func (s *Service) Reconcile(ctx context.Context) error {
	plans, err := s.db.OpenBingePlans(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, plan := range plans {
		if _, err := s.reconcile(ctx, plan); err != nil {
			s.log.Warn("binge: reconcile failed", "plan", plan.ID, "err", err)
			errs = append(errs, fmt.Errorf("plan %d: %w", plan.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) reconcileByID(ctx context.Context, id int64) (domain.BingePlan, error) {
	plan, err := s.db.GetBingePlan(ctx, id)
	if err != nil {
		return plan, err
	}
	return s.reconcile(ctx, plan)
}

// evaluation is a plan with the facts the core read and its answer.
type evaluation struct {
	plan    domain.BingePlan
	members []domain.BingeMember
	item    domain.MediaItem
	in      Input
	result  Plan
}

func (s *Service) evaluate(ctx context.Context, plan domain.BingePlan) (evaluation, error) {
	ev := evaluation{plan: plan}
	var err error
	if ev.members, err = s.db.BingeMembers(ctx, plan.ID); err != nil {
		return ev, err
	}
	now := s.now()
	ev.in = Input{Now: now, Policy: policyOf(plan)}
	watches := map[string]map[Ep]Watch{}
	if plan.MediaItemID > 0 {
		if ev.item, err = s.db.GetMediaItemFull(ctx, plan.MediaItemID); err != nil {
			return ev, err
		}
		ev.in.Episodes = episodesOf(ev.item, now)
		ev.in.ShowEnded = ev.item.Ended || ev.item.Status == "Ended"
		rows, err := s.db.BingeWatches(ctx, plan.MediaItemID, plan.Issuer)
		if err != nil {
			return ev, err
		}
		for _, w := range rows {
			if watches[w.UserID] == nil {
				watches[w.UserID] = map[Ep]Watch{}
			}
			watches[w.UserID][Ep{Season: w.Season, Episode: w.Episode}] = Watch{
				Started: w.Started, Watched: w.Watched, Unwatched: w.Unwatched, Skipped: w.Skipped, Source: w.Source,
			}
		}
	}
	for _, m := range ev.members {
		ev.in.Members = append(ev.in.Members, Member{
			UserID: m.UserID, From: Ep{Season: m.FromSeason, Episode: m.FromEpisode},
			State: MemberState(m.State), Watches: watches[m.UserID],
		})
	}
	ev.result = Compute(ev.in)
	return ev, nil
}

func policyOf(p domain.BingePlan) Policy {
	return Policy{
		Lookahead: p.Lookahead, KeepAfter: p.KeepAfter, SkipDays: p.SkipDays, PauseDays: p.PauseDays,
		WaitPlayback: time.Duration(p.WaitPlaybackSecs) * time.Second,
		WaitMark:     time.Duration(p.WaitMarkSecs) * time.Second,
	}
}

// episodesOf converts a show's regular episodes. An episode aired when its
// date is today or earlier, or when a file proves it.
func episodesOf(item domain.MediaItem, now time.Time) []Episode {
	today := now.UTC().Format(time.DateOnly)
	var out []Episode
	for _, sn := range item.Seasons {
		if sn.Number < 1 {
			continue
		}
		for _, e := range sn.Episodes {
			ready := e.HasFile && !e.Offloaded()
			out = append(out, Episode{
				Ep:      Ep{Season: sn.Number, Episode: e.EpisodeNumber},
				AirDate: e.AirDate, Ready: ready, Offloaded: e.Offloaded(),
				Aired: ready || e.Offloaded() || (e.AirDate != "" && e.AirDate <= today),
			})
		}
	}
	return out
}

// reconcile recomputes one plan and stores what changed.
func (s *Service) reconcile(ctx context.Context, plan domain.BingePlan) (domain.BingePlan, error) {
	ev, err := s.evaluate(ctx, plan)
	if err != nil {
		return plan, err
	}
	if plan.State != StatePending && Open(plan.State) {
		changed, err := s.advanceMembers(ctx, ev)
		if err != nil {
			return plan, err
		}
		if changed {
			if ev, err = s.evaluate(ctx, plan); err != nil {
				return plan, err
			}
		}
	}
	active, paused := 0, 0
	for _, m := range ev.members {
		switch MemberState(m.State) {
		case MemberActive:
			active++
		case MemberPaused:
			paused++
		}
	}
	t := Lifecycle{
		State: plan.State, Active: active, Paused: paused, Complete: ev.result.Complete,
		CaughtUp: ev.result.CaughtUp, DormantSince: plan.DormantSince, Settled: s.offloadsSettled(ev), Now: ev.in.Now,
	}.Advance()
	if t.State == StateEnded && plan.State != StateEnded {
		return s.end(ctx, plan, t.EndReason)
	}
	next := plan
	next.State, next.DormantSince, next.DormantPrompt = t.State, t.DormantSince, t.Prompt
	next.Waiting, next.WaitingFor = WaitingNone, ""
	switch next.State {
	case StatePending:
		next.Waiting = WaitingApproval
	case StateActive, StateCaughtUp:
		next.Waiting, next.WaitingFor = ev.result.Waiting(Usage{
			Budget: plan.BudgetBytes, Used: s.planUsage(ev), Next: s.episodeEstimate(ctx, plan),
		})
		s.admit(ctx, ev)
	}
	s.offload(ctx, ev)
	if next == plan {
		return plan, nil
	}
	if err := s.db.SaveBingePlan(ctx, next); err != nil {
		return plan, err
	}
	return s.db.GetBingePlan(ctx, plan.ID)
}

// advanceMembers runs the pause rules (§4): a paused member who played the
// show since being paused is active again; an active member's clock runs
// while their next episode is ready, and they pause when it reaches the
// plan's pause days without activity.
func (s *Service) advanceMembers(ctx context.Context, ev evaluation) (bool, error) {
	now := ev.in.Now
	changed := false
	for _, m := range ev.members {
		pos, ok := ev.result.Positions[m.UserID]
		if !ok {
			continue
		}
		before := m
		activity := pos.LastActivity
		if m.LastActivity.After(activity) {
			activity = m.LastActivity
		}
		switch MemberState(m.State) {
		case MemberPaused:
			if pos.LastActivity.After(m.PausedAt) {
				resume(&m, pos.LastActivity)
			}
		case MemberActive:
			c := Clock{Accumulated: m.ClockAccumulated, RunningSince: m.ClockRunningSince, LastActivity: m.LastActivity}
			c = c.Advance(activity, ev.result.NeedsReady(m.UserID), now)
			m.ClockAccumulated, m.ClockRunningSince, m.LastActivity = c.Accumulated, c.RunningSince, c.LastActivity
			if c.Due(now, ev.plan.PauseDays) {
				m.State, m.PausedAt = string(MemberPaused), now
				m.ClockAccumulated, m.ClockRunningSince = c.Elapsed(now), time.Time{}
			}
		}
		if m == before {
			continue
		}
		if err := s.db.SaveBingeMember(ctx, m); err != nil {
			return changed, err
		}
		changed = changed || m.State != before.State
	}
	return changed, nil
}

// end ends a plan (§7). Grabs and offloads are phase 2b/2c's: onEnded is
// where they stop.
func (s *Service) end(ctx context.Context, plan domain.BingePlan, reason string) (domain.BingePlan, error) {
	plan.State, plan.EndReason, plan.EndedAt = StateEnded, reason, s.now()
	plan.Waiting, plan.WaitingFor, plan.DormantSince, plan.DormantPrompt = WaitingNone, "", time.Time{}, false
	if err := s.db.SaveBingePlan(ctx, plan); err != nil {
		return plan, err
	}
	s.onEnded(ctx, plan)
	s.log.Info("binge: plan ended", "plan", plan.ID, "reason", reason)
	return s.db.GetBingePlan(ctx, plan.ID)
}

// --- Acquisition and offload hooks. Phase 2a keeps the plan model, rules and
// wire; nothing here admits or deletes anything yet. ---

// admit is where phase 2b turns ev.result.Window into binge_targets, in
// admission order, within the budget and the store's floor. STUB (2b).
func (s *Service) admit(context.Context, evaluation) {}

// offload is where phase 2c offloads plan files behind the trail with
// Plan.Keep, the snapshot agreement and StartOffload. STUB (2c).
func (s *Service) offload(context.Context, evaluation) {}

// planUsage is the bytes of the plan's files on disk plus its grabs in
// flight (§6). Phase 2a acquires nothing, so no file carries a plan id and
// usage is 0. STUB (2b: media_files.binge_plan_id and binge_targets).
func (s *Service) planUsage(evaluation) int64 { return 0 }

// offloadsSettled reports whether no plan offload is still due, which lets a
// complete plan end (§7). Phase 2a starts no offloads. STUB (2c).
func (s *Service) offloadsSettled(evaluation) bool { return true }

// onEnded cancels plan grabs not yet imported and clears the plan id from
// its files (§7). STUB (2b).
func (s *Service) onEnded(context.Context, domain.BingePlan) {}
