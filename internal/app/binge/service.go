package binge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/pjunod/monarr/internal/app/library"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/logging"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// Errors the callers map to answers.
var (
	ErrNotFound    = errors.New("binge: no such plan or member")
	ErrForbidden   = errors.New("binge: not allowed for this person")
	ErrInvalid     = errors.New("binge: invalid request")
	ErrConflict    = errors.New("binge: the plan is not in a state that allows this")
	ErrUnavailable = errors.New("binge: the library cannot add the show right now")
)

// ReconcileInterval is how often the reconcile pass runs (cmd/monarr).
const ReconcileInterval = time.Minute

// Service applies Cinema's plan events, the owner's decisions and the
// reconcile pass to stored plans, using the pure core for every rule.
//
// Every write to a plan goes through Service under that plan's lock, so a
// webhook event, an owner decision and the reconcile pass never interleave
// their read-decide-write on one plan.
type Service struct {
	db  *sqlite.DB
	lib *library.Service
	log *slog.Logger
	now func() time.Time
	// clockStep caps one pause-clock step (2× the reconcile interval), so
	// time Curator was down never counts toward a pause.
	clockStep time.Duration

	mu    sync.Mutex
	locks map[int64]*planLock
	// featureWait: per plan, until when a failed or unknown feature read
	// is not repeated (guarded by mu).
	featureWait map[int64]time.Time

	// Acquisition (acquire.go): the acquisition service, the maintenance
	// gate and the target worker's wake-up.
	acq       Acquirer
	features  FeatureReader
	admission ports.WorkAdmission
	wake      chan struct{}
	// pwake asks the priority worker (acquire.go) for a Runner priority
	// pass; the pass never runs under a plan lock.
	pwake chan struct{}
}

// planLock is one plan's lock and how many callers hold or wait for it; the
// entry goes when the last one releases, so the map holds only plans in use
// and a plan that has ended leaves nothing behind.
type planLock struct {
	sync.Mutex
	refs int
}

// New returns a Service. lib may be nil (tests): approving a plan for a show
// Curator does not have then answers ErrUnavailable.
func New(db *sqlite.DB, lib *library.Service, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{db: db, lib: lib, log: log, now: time.Now, clockStep: 2 * ReconcileInterval, locks: map[int64]*planLock{},
		wake: make(chan struct{}, 1), pwake: make(chan struct{}, 1)}
}

// lock takes the plan's lock and returns its release.
func (s *Service) lock(planID int64) func() {
	l, drop := s.lockRef(planID)
	l.Lock()
	return func() {
		l.Unlock()
		drop()
	}
}

// tryLock takes the plan's lock only if it is free at once.
func (s *Service) tryLock(planID int64) (func(), bool) {
	l, drop := s.lockRef(planID)
	if !l.TryLock() {
		drop()
		return nil, false
	}
	return func() {
		l.Unlock()
		drop()
	}, true
}

// lockRef counts a caller on the plan's lock entry and returns it with the
// release of that count.
func (s *Service) lockRef(planID int64) (*planLock, func()) {
	s.mu.Lock()
	l, ok := s.locks[planID]
	if !ok {
		l = &planLock{}
		s.locks[planID] = l
	}
	l.refs++
	s.mu.Unlock()
	return l, func() {
		s.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(s.locks, planID)
		}
		s.mu.Unlock()
	}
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

func defaultPlan(issuer string, generation int64) domain.BingePlan {
	pol := DefaultPolicy()
	return domain.BingePlan{
		State: StatePending, Waiting: WaitingApproval, Issuer: issuer, ConnectionGeneration: generation,
		Lookahead: pol.Lookahead, KeepAfter: pol.KeepAfter,
		WaitPlaybackSecs: int64(pol.WaitPlayback / time.Second), WaitMarkSecs: int64(pol.WaitMark / time.Second),
		PauseDays: pol.PauseDays, SkipDays: pol.SkipDays,
	}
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
	now := s.now()
	plan := defaultPlan(r.Issuer, conn.Generation)
	plan.MediaItemID, plan.TmdbID, plan.Invitations = r.ItemID, r.TmdbID, r.Invitations
	plan.RequesterUserID, plan.RequesterName = r.UserID, r.Name
	requester := domain.BingeMember{
		Issuer: r.Issuer, UserID: r.UserID, Name: r.Name, FromSeason: from.Season, FromEpisode: from.Episode,
		JoinedBy: "requester", JoinedAt: now,
	}
	activate(&requester, now)
	plan, created, err := s.db.CreateBingePlan(ctx, plan, requester, nil)
	if err != nil || !created {
		return plan, err
	}
	approver, ok := s.ownerLinked(ctx, r.Person, conn)
	if !ok {
		return plan, nil
	}
	approved, err := s.approveOutside(ctx, plan.ID, ApproveInput{}, approver)
	if err != nil {
		// The plan stands as a request; the owner sees it and can approve
		// it by hand once the show can be added.
		s.log.Warn("binge: could not approve an owner's plan at once", "plan", plan.ID, "err", logging.SafeErr(err))
		return s.ownerPlan(ctx, plan.ID)
	}
	return approved, nil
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

// activate is the one way a member becomes active — requesting, accepting
// an invitation, an owner-approved join, rejoining after a pause or after
// leaving, and approval. Their pause clock starts from nothing and joining
// counts as activity, so time on an old clock can never pause them again.
func activate(m *domain.BingeMember, now time.Time) {
	m.State = string(MemberActive)
	m.LastActivity, m.ClockAccumulated, m.ClockTicked = now, 0, time.Time{}
	m.LeftAt, m.GoneAt = time.Time{}, time.Time{}
}

// planFor reads a plan and checks it belongs to the person's Cinema (ADR
// 0033 §1). The caller holds the plan's lock.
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
//   - an active member: nothing changes (idempotent);
//   - a paused member, or the requester rejoining their own plan after
//     leaving: active again at once, at a new `from` if given;
//   - someone the owner removed: a join awaiting the owner, whatever the
//     plan, invitation or not; only the owner lets them back (§2);
//   - anyone joining a plan the owner opened (OpenJoin): active at once.
//     Turning binge on is the owner's standing approval, of their backfill
//     too, within the owner-offloaded episodes frozen at opening (§2, §6);
//   - an invitation the approval still allows (or the person's own,
//     already accepted): an active member;
//   - anyone else, or a pending join repeated: a join awaiting the owner.
func (s *Service) Join(ctx context.Context, r JoinRequest) (domain.BingePlan, error) {
	defer s.lock(r.PlanID)()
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
	state := MemberState(m.State)
	switch {
	case state == MemberActive:
		return plan, nil
	case state == MemberPaused, state == MemberLeft && m.JoinedBy == "requester":
		if state == MemberLeft {
			m.JoinedAt = now // a new membership; a pause is the same one
		}
		activate(&m, now)
		err = s.db.SaveBingeMember(ctx, m)
	case removed(m) && state == MemberPending:
		return plan, nil // their request already waits for the owner
	case removed(m):
		// LeftAt stays set on the request: the owner's no stands, however
		// often they ask, until the owner approves.
		left := m.LeftAt
		if left.IsZero() {
			left = now
		}
		// Someone who never left in Cinema is still in the same membership
		// there, and their skips with it.
		if !m.GoneAt.IsZero() {
			m.JoinedAt = now
		}
		m.State, m.JoinedBy, m.LeftAt = string(MemberPending), "request", left
		err = s.db.SaveBingeMember(ctx, m)
	case plan.OpenJoin:
		m.JoinedBy, m.JoinedAt = "approved", now
		activate(&m, now)
		err = s.db.SaveBingeMember(ctx, m)
	case state == MemberPending && r.Invitation == "":
		return plan, nil
	default:
		accepted := false
		if r.Invitation != "" {
			invited := m
			invited.Invitation, invited.JoinedAt = r.Invitation, now
			activate(&invited, now)
			if accepted, err = s.db.AcceptBingeInvitation(ctx, invited); err != nil {
				return plan, err
			}
		}
		if !accepted {
			m.State, m.JoinedBy, m.JoinedAt, m.LeftAt = string(MemberPending), "request", now, time.Time{}
			err = s.db.SaveBingeMember(ctx, m)
		}
	}
	if err != nil {
		return plan, err
	}
	return s.reconcileLocked(ctx, plan.ID)
}

// removed reports whether the owner said no to the person: removed them,
// declined their join, or has yet to decide their request to come back.
// Only the owner lets them (back) in (ADR 0033 §2).
func removed(m domain.BingeMember) bool {
	return m.State == string(MemberDeclined) || m.State == string(MemberPending) && !m.LeftAt.IsZero()
}

// Leave applies binge_leave: always allowed, at once, idempotent.
func (s *Service) Leave(ctx context.Context, p Person, planID int64) (domain.BingePlan, error) {
	defer s.lock(planID)()
	plan, err := s.planFor(ctx, planID, p.Issuer)
	if err != nil || !Open(plan.State) {
		return plan, err
	}
	m, ok, err := s.member(ctx, plan.ID, p)
	if err != nil || !ok || m.State == string(MemberLeft) || m.State == string(MemberDeclined) && !m.GoneAt.IsZero() {
		return plan, err
	}
	now := s.now()
	m.GoneAt = now
	// The owner's no outlasts a leave: LeftAt and the state stay theirs.
	if m.State != string(MemberDeclined) {
		m.State, m.LeftAt, m.ClockTicked = string(MemberLeft), now, time.Time{}
	}
	if err := s.db.SaveBingeMember(ctx, m); err != nil {
		return plan, err
	}
	return s.reconcileLocked(ctx, plan.ID)
}

// requesterPresent reports whether the plan's requester is still in it: a
// requester who left keeps no requester privileges.
func requesterPresent(plan domain.BingePlan, members []domain.BingeMember, userID string) bool {
	if userID == "" || plan.RequesterUserID != userID {
		return false
	}
	for _, m := range members {
		if m.UserID == userID && m.JoinedBy == "requester" {
			return m.State == string(MemberActive) || m.State == string(MemberPaused)
		}
	}
	return false
}

// EndByPerson applies binge_end: from the requester while still in the
// plan, or a Cinema admin (contract §4.8); anyone else is refused.
func (s *Service) EndByPerson(ctx context.Context, p Person, planID int64) (domain.BingePlan, error) {
	defer s.lock(planID)()
	plan, err := s.planFor(ctx, planID, p.Issuer)
	if err != nil || !Open(plan.State) {
		return plan, err
	}
	members, err := s.db.BingeMembers(ctx, plan.ID)
	if err != nil {
		return plan, err
	}
	switch {
	case requesterPresent(plan, members, p.UserID):
		return s.end(ctx, plan, EndRequester, p.UserID)
	case p.Admin:
		return s.end(ctx, plan, EndAdmin, p.UserID)
	default:
		return plan, ErrForbidden
	}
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
	defer s.lock(plan.ID)()
	h.PlanID = plan.ID
	if err := s.db.SaveBingeHold(ctx, h); err != nil {
		return plan, true, err
	}
	// A new hold must stop a queued offload of its episode (§5).
	plan, err = s.reconcileLocked(ctx, plan.ID)
	return plan, true, err
}

// Sync stores a binge_sync snapshot (§10) for the plan's current members
// and reports how many entries were newer than what Curator had applied.
func (s *Service) Sync(ctx context.Context, issuer string, planID int64, entries []domain.BingeSyncEntry, at time.Time) (domain.BingePlan, int, error) {
	defer s.lock(planID)()
	plan, err := s.planFor(ctx, planID, issuer)
	if err != nil || !Open(plan.State) {
		return plan, 0, err
	}
	members, err := s.db.BingeMembers(ctx, plan.ID)
	if err != nil {
		return plan, 0, err
	}
	current := map[string]bool{}
	for _, m := range members {
		if m.Issuer == issuer && (m.State == string(MemberActive) || m.State == string(MemberPaused)) {
			current[m.UserID] = true
		}
	}
	n, err := s.db.ApplyBingeSync(ctx, plan.ID, plan.MediaItemID, issuer, current, entries, at)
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
	defer s.lock(plan.ID)()
	if _, ok, err := s.member(ctx, plan.ID, p); err != nil || !ok {
		return err
	}
	_, err = s.reconcileLocked(ctx, plan.ID)
	return err
}

// Reconcile is the minute pass (ADR 0033 §4, §7, §9): pause clocks,
// dormancy, caught_up and complete, the 90-day end and hold pruning, for
// every open plan, then the Runner priority of every plan's queued grabs.
// One plan's failure is logged and never stops the others.
func (s *Service) Reconcile(ctx context.Context) error {
	plans, err := s.db.OpenBingePlans(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, plan := range plans {
		unlock := s.lock(plan.ID)
		_, err := s.reconcileID(ctx, plan.ID, true)
		unlock()
		if err != nil {
			s.log.Warn("binge: reconcile failed", "plan", plan.ID, "err", logging.SafeErr(err))
			errs = append(errs, fmt.Errorf("plan %d: %w", plan.ID, err))
		}
	}
	// Runner priority for every plan's queued grabs at once (§9), ended
	// plans' included, so a reset that failed when a plan ended is retried.
	s.prioritize()
	return errors.Join(errs...)
}

// reconcileLocked re-reads and recomputes one plan; the caller holds its
// lock. A plan already over is returned as it is.
func (s *Service) reconcileLocked(ctx context.Context, id int64) (domain.BingePlan, error) {
	return s.reconcileID(ctx, id, false)
}

// reconcileID reconciles one plan under its lock. probe lets the pass read
// Cinema's features over the network (settle, §7): only the minute pass
// does, never a request from Cinema (a hold, a join, a watch).
func (s *Service) reconcileID(ctx context.Context, id int64, probe bool) (domain.BingePlan, error) {
	plan, err := s.db.GetBingePlan(ctx, id)
	if err != nil || !Open(plan.State) {
		return plan, err
	}
	return s.reconcile(ctx, plan, probe)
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
			State: MemberState(m.State), Watches: sinceJoining(watches[m.UserID], m.JoinedAt), LeftAt: m.LeftAt, GoneAt: m.GoneAt,
		})
	}
	ev.result = Compute(ev.in)
	return ev, nil
}

// sinceJoining returns the watches without the skips made before the person
// joined. A skip belongs to one membership of one plan in Cinema, which drops
// it when they leave and never lists an older one again, so nothing could
// ever confirm it here. Cinema's times are whole seconds.
func sinceJoining(watches map[Ep]Watch, joined time.Time) map[Ep]Watch {
	joined = joined.Truncate(time.Second)
	out := maps.Clone(watches)
	for e, w := range out {
		if w.Skipped.Before(joined) {
			w.Skipped = time.Time{}
			out[e] = w
		}
	}
	return out
}

func policyOf(p domain.BingePlan) Policy {
	return Policy{
		Lookahead: p.Lookahead, KeepAfter: p.KeepAfter, SkipDays: p.SkipDays, PauseDays: p.PauseDays,
		WaitPlayback: time.Duration(p.WaitPlaybackSecs) * time.Second,
		WaitMark:     time.Duration(p.WaitMarkSecs) * time.Second,
	}
}

// episodesOf converts a show's regular episodes. An episode aired when its
// date is today or earlier, or when a file proves it. Noted, not changed:
// "today" is the UTC date, so a late-evening episode west of UTC counts as
// aired a few hours before its local date.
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

// reconcile recomputes one plan and stores what changed. The caller holds
// the plan's lock.
func (s *Service) reconcile(ctx context.Context, plan domain.BingePlan, probe bool) (domain.BingePlan, error) {
	ev, err := s.evaluate(ctx, plan)
	if err != nil {
		return plan, err
	}
	if plan.State != StatePending {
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
	if err := s.db.PruneBingeHolds(ctx, plan.ID, ev.in.Now.Add(-HoldFor)); err != nil {
		return plan, err
	}
	off, err := s.offloadState(ctx, ev)
	if err != nil {
		return plan, err
	}
	settled, unavailable, err := s.offloadsSettled(ctx, ev, off, probe)
	if err != nil {
		return plan, err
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
	next := plan
	if active > 0 && next.AcceptedAt.IsZero() {
		next.AcceptedAt = ev.in.Now
	}
	t := Lifecycle{
		State: plan.State, Active: active, Paused: paused, Open: plan.OpenJoin, Accepted: !next.AcceptedAt.IsZero(),
		Complete: ev.result.Complete,
		CaughtUp: ev.result.CaughtUp, DormantSince: plan.DormantSince, Settled: settled,
		OffloadUnavailable: unavailable, Now: ev.in.Now,
	}.Advance()
	if t.State == StateEnded {
		return s.end(ctx, plan, t.EndReason, "")
	}
	next.State, next.DormantSince, next.DormantPrompt = t.State, t.DormantSince, t.Prompt
	next.Waiting, next.WaitingFor = WaitingNone, nil
	switch {
	case next.State == StatePending:
		next.Waiting = WaitingApproval
	case next.State == StateDormant && plan.OpenJoin && active+paused == 0:
		next.Waiting = WaitingJoin
	}
	if next.State != StatePending {
		// Admit while active or caught_up; in any other open state the pass
		// only retires what the window no longer covers (§7: dormant and
		// complete admit nothing).
		admitting := next.State == StateActive || next.State == StateCaughtUp
		adm, err := s.admit(ctx, ev, admitting)
		if err != nil {
			return plan, err
		}
		if admitting {
			next.Waiting, next.WaitingFor = adm.waiting, adm.waitingFor
		}
	}
	if !probe {
		// A watch, a join or a hold moved the plan: its grabs' Runner
		// priority follows at once (§9: each time a member's next episode
		// changes); the minute pass asks too.
		s.prioritize()
	}
	if !offloading(next.State) {
		off = Offloads{}
	}
	s.cancelStaleOffloads(ctx, ev, off)
	s.offload(ctx, ev, off)
	if samePlan(next, plan) {
		return plan, nil
	}
	if err := s.db.SaveBingePlan(ctx, next); err != nil {
		return plan, err
	}
	return s.db.GetBingePlan(ctx, plan.ID)
}

func samePlan(a, b domain.BingePlan) bool {
	if !slices.Equal(a.WaitingFor, b.WaitingFor) {
		return false
	}
	a.WaitingFor, b.WaitingFor = nil, nil
	return reflect.DeepEqual(a, b)
}

// advanceMembers runs the pause rules (§4): a paused member with activity
// newer than their last recorded activity is active again; an active
// member's clock runs while their next episode is ready, and they pause
// when it reaches the plan's pause days.
func (s *Service) advanceMembers(ctx context.Context, ev evaluation) (bool, error) {
	now := ev.in.Now
	changed := false
	for _, m := range ev.members {
		pos, ok := ev.result.Positions[m.UserID]
		if !ok {
			continue
		}
		before := m
		switch MemberState(m.State) {
		case MemberPaused:
			if pos.LastActivity.After(m.LastActivity) {
				activate(&m, pos.LastActivity)
			}
		case MemberActive:
			c := Clock{Accumulated: m.ClockAccumulated, Ticked: m.ClockTicked, LastActivity: m.LastActivity}
			c = c.Advance(pos.LastActivity, ev.result.NeedsReady(m.UserID), now, s.clockStep)
			m.ClockAccumulated, m.ClockTicked, m.LastActivity = c.Accumulated, c.Ticked, c.LastActivity
			if c.Due(ev.plan.PauseDays) {
				m.State, m.PausedAt, m.ClockTicked = string(MemberPaused), now, time.Time{}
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

// end ends a plan (§7): onEnded cancels its grabs not yet downloaded and its
// offloads not yet started, and clears the plan id from its files. The
// caller holds the plan's lock.
func (s *Service) end(ctx context.Context, plan domain.BingePlan, reason, by string) (domain.BingePlan, error) {
	plan.State, plan.EndReason, plan.EndedBy, plan.EndedAt = StateEnded, reason, by, s.now()
	plan.Waiting, plan.WaitingFor, plan.DormantSince, plan.DormantPrompt = WaitingNone, nil, time.Time{}, false
	if err := s.db.SaveBingePlan(ctx, plan); err != nil {
		return plan, err
	}
	s.onEnded(ctx, plan)
	s.log.Info("binge: plan ended", "plan", plan.ID, "reason", reason, "by", logging.Safe(by))
	return s.db.GetBingePlan(ctx, plan.ID)
}

func epSet(pairs [][2]int) map[Ep]bool {
	out := make(map[Ep]bool, len(pairs))
	for _, p := range pairs {
		out[Ep{Season: p[0], Episode: p[1]}] = true
	}
	return out
}

// Snapshots reads the plan's binge_sync entries in the core's form, for
// Plan.SnapshotAgrees (Offloads requires it).
func (s *Service) Snapshots(ctx context.Context, planID int64) (map[string]Snapshot, error) {
	entries, err := s.db.BingeSync(ctx, planID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Snapshot, len(entries))
	for _, e := range entries {
		out[e.UserID] = Snapshot{
			ReceivedAt: e.ReceivedAt, Watched: epSet(e.Watched), Skipped: epSet(e.Skipped), InProgress: epSet(e.InProgress),
		}
	}
	return out, nil
}
