package binge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/app/library"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/logging"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// ApproveInput is the owner's approval (ADR 0033 §11). Zero fields take the
// defaults: the show's root and profile (or the series default profile), 21
// pause days and the estimated budget.
type ApproveInput struct {
	RootFolderID int64
	ProfileID    int64
	BudgetBytes  int64
	PauseDays    int
}

func validPauseDays(d int) bool { return d >= 7 && d <= 90 }

// validate checks the approval's own values, including that a named root
// and profile exist.
func (s *Service) validate(ctx context.Context, in ApproveInput) error {
	if in.PauseDays != 0 && !validPauseDays(in.PauseDays) {
		return fmt.Errorf("%w: pause days must be 7-90", ErrInvalid)
	}
	if in.BudgetBytes < 0 || in.RootFolderID < 0 || in.ProfileID < 0 {
		return fmt.Errorf("%w: budget, root and profile cannot be negative", ErrInvalid)
	}
	if in.RootFolderID > 0 {
		if _, err := s.db.GetRootFolder(ctx, in.RootFolderID); err != nil {
			return fmt.Errorf("%w: no root folder %d", ErrInvalid, in.RootFolderID)
		}
	}
	if in.ProfileID > 0 {
		if _, err := s.db.GetProfile(ctx, in.ProfileID); err != nil {
			return fmt.Errorf("%w: no profile %d", ErrInvalid, in.ProfileID)
		}
	}
	return nil
}

func (s *Service) ownerPlan(ctx context.Context, id int64) (domain.BingePlan, error) {
	plan, err := s.db.GetBingePlan(ctx, id)
	if errors.Is(err, sqlite.ErrNotFound) {
		return plan, ErrNotFound
	}
	return plan, err
}

// Approve approves a pending plan, freezing its policy.
func (s *Service) Approve(ctx context.Context, id int64, in ApproveInput, approver string) (PlanView, error) {
	plan, err := s.approveOutside(ctx, id, in, approver)
	if err != nil {
		return PlanView{}, err
	}
	return s.view(ctx, plan, false)
}

var errNotPending = fmt.Errorf("%w: only a pending plan can be approved", ErrConflict)

// approveOutside approves a pending plan without holding its lock across
// the library: a show Curator does not have is added first (that can be a
// slow metadata fetch), then the plan is re-read under its lock and
// approved only if it is still pending. The caller holds no lock.
func (s *Service) approveOutside(ctx context.Context, id int64, in ApproveInput, approver string) (domain.BingePlan, error) {
	plan, err := s.ownerPlan(ctx, id)
	if err != nil {
		return plan, err
	}
	if plan.State != StatePending {
		return plan, errNotPending
	}
	if err := s.validate(ctx, in); err != nil {
		return plan, err
	}
	itemID, added := plan.MediaItemID, false
	if itemID == 0 {
		item, didAdd, err := s.addShow(ctx, plan.TmdbID, in)
		if err != nil {
			return plan, err
		}
		itemID, added = item.ID, didAdd
	}
	defer s.lock(id)()
	if plan, err = s.ownerPlan(ctx, id); err != nil {
		return plan, err
	}
	if plan.State != StatePending {
		return plan, errNotPending
	}
	if plan.MediaItemID == 0 {
		plan.MediaItemID, plan.AddedShow = itemID, added
	}
	return s.approveLocked(ctx, plan, in, approver)
}

// approveLocked freezes the policy and makes the plan active (the reconcile
// that follows settles caught_up, dormant or complete, and admits the first
// targets). The plan's show is already in the library: addShow adds a
// missing one beforehand in the `binge` monitor mode, so nothing but the
// plan will ever want its episodes; a show already there keeps its mode and
// the plan admits only the window's missing episodes (§8). The approval
// lists the owner-offloaded episodes inside a member's window, which it
// re-acquires (§6). The caller holds the plan's lock and has validated in.
func (s *Service) approveLocked(ctx context.Context, plan domain.BingePlan, in ApproveInput, approver string) (domain.BingePlan, error) {
	item, err := s.db.GetMediaItemFull(ctx, plan.MediaItemID)
	if err != nil {
		return plan, err
	}
	plan.RootFolderID = firstNonZero(in.RootFolderID, item.RootFolderID)
	plan.ProfileID = firstNonZero(in.ProfileID, item.QualityProfileID, s.db.DefaultProfileID(ctx, domain.KindSeries))
	if in.PauseDays != 0 {
		plan.PauseDays = in.PauseDays
	}
	plan.BudgetBytes = in.BudgetBytes
	if plan.BudgetBytes == 0 {
		plan.BudgetBytes = s.Estimate(ctx, plan)
	}
	now := s.now()
	plan.State, plan.Waiting, plan.ApprovedBy, plan.ApprovedAt = StateActive, WaitingNone, approver, now
	if err := s.db.SaveBingePlan(ctx, plan); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return plan, fmt.Errorf("%w: the show already has an open plan", ErrConflict)
		}
		return plan, err
	}
	// Approval is where the plan's clocks start: nothing waited before it.
	members, err := s.db.BingeMembers(ctx, plan.ID)
	if err != nil {
		return plan, err
	}
	for _, m := range members {
		if m.State == string(MemberActive) {
			activate(&m, now)
			if err := s.db.SaveBingeMember(ctx, m); err != nil {
				return plan, err
			}
		}
	}
	if err := s.listOwnerOffloaded(ctx, plan); err != nil {
		return plan, err
	}
	s.log.Info("binge: plan approved", "plan", plan.ID, "item", plan.MediaItemID, "by", logging.Safe(approver), "budget", logging.SafeInt(plan.BudgetBytes))
	return s.reconcileLocked(ctx, plan.ID)
}

// addShow finds or adds a plan's show and reports whether it added it. A
// show it adds is monitored in the `binge` mode (ADR 0033 §8): it wants
// exactly what its plan admits, and nothing at all until the plan does. It
// is called holding no plan lock.
func (s *Service) addShow(ctx context.Context, tmdbID int64, in ApproveInput) (domain.MediaItem, bool, error) {
	if id, err := s.db.FindItemByIDs(ctx, domain.KindSeries, tmdbID, ""); err == nil {
		return domain.MediaItem{ID: id}, false, nil
	}
	if s.lib == nil || tmdbID == 0 {
		return domain.MediaItem{}, false, ErrUnavailable
	}
	item, err := s.lib.Add(ctx, library.AddRequest{
		Kind: domain.KindSeries, TMDBID: tmdbID, RootFolderID: in.RootFolderID,
		QualityProfileID: in.ProfileID, Monitored: true, Monitor: domain.MonitorBinge,
	})
	if err != nil {
		return item, false, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return item, true, nil
}

func firstNonZero(vs ...int64) int64 {
	for _, v := range vs {
		if v != 0 {
			return v
		}
	}
	return 0
}

// OwnerMember is a member an owner names when starting a plan: a Cinema
// person seen in identified watch events.
type OwnerMember struct {
	UserID string
	Name   string
	From   Ep
}

// OwnerStartInput is a plan the owner starts in Curator (ADR 0033 phase 2).
type OwnerStartInput struct {
	TmdbID  int64
	Members []OwnerMember
	ApproveInput
}

// People lists the Cinema people Curator has seen in identified watch
// events from the connected Cinema: who an owner-started plan can name.
func (s *Service) People(ctx context.Context) ([]sqlite.CinemaPerson, error) {
	conn, err := s.db.CinemaConnection(ctx)
	if errors.Is(err, sqlite.ErrNotFound) || err == nil && conn.Issuer == "" {
		return []sqlite.CinemaPerson{}, nil
	}
	if err != nil {
		return nil, err
	}
	return s.db.CinemaPeople(ctx, conn.Issuer)
}

// OwnerStart starts a plan from Curator, approved by that act (§11). The
// first member named is the requester; members must be people Curator has
// seen from the connected Cinema, since membership is never invented. Each
// is invited, not active: the owner's word is not their consent (§2), so
// they count for nothing until their own binge_join accepts. The show is
// added before the plan exists, so a show that cannot be added leaves no
// plan behind and the owner can simply retry.
func (s *Service) OwnerStart(ctx context.Context, in OwnerStartInput, approver string) (PlanView, error) {
	if in.TmdbID <= 0 || len(in.Members) == 0 {
		return PlanView{}, fmt.Errorf("%w: a show's tmdb id and at least one member are required", ErrInvalid)
	}
	if err := s.validate(ctx, in.ApproveInput); err != nil {
		return PlanView{}, err
	}
	conn, err := s.db.CinemaConnection(ctx)
	if errors.Is(err, sqlite.ErrNotFound) || err == nil && conn.Issuer == "" {
		return PlanView{}, fmt.Errorf("%w: connect Cinema first; members are Cinema people", ErrInvalid)
	}
	if err != nil {
		return PlanView{}, err
	}
	people, err := s.db.CinemaPeople(ctx, conn.Issuer)
	if err != nil {
		return PlanView{}, err
	}
	known := map[string]string{}
	for _, p := range people {
		known[p.UserID] = p.Name
	}
	now := s.now()
	seen := map[string]bool{}
	var members []domain.BingeMember
	for i, om := range in.Members {
		name, ok := known[om.UserID]
		if !ok {
			return PlanView{}, fmt.Errorf("%w: %q is not a Cinema person Curator has seen", ErrInvalid, om.UserID)
		}
		if seen[om.UserID] {
			continue
		}
		seen[om.UserID] = true
		if om.Name != "" {
			name = om.Name
		}
		from := normalFrom(om.From)
		m := domain.BingeMember{Issuer: conn.Issuer, UserID: om.UserID, Name: name, FromSeason: from.Season,
			FromEpisode: from.Episode, JoinedBy: "approved", JoinedAt: now}
		if i == 0 {
			m.JoinedBy = "requester"
		}
		m.State = string(MemberInvited)
		members = append(members, m)
	}
	item, added, err := s.addShow(ctx, in.TmdbID, in.ApproveInput)
	if err != nil {
		return PlanView{}, err
	}
	plan := defaultPlan(conn.Issuer, conn.Generation)
	plan.TmdbID, plan.MediaItemID, plan.RequesterUserID, plan.RequesterName = in.TmdbID, item.ID, members[0].UserID, members[0].Name
	plan, created, err := s.db.CreateBingePlan(ctx, plan, members[0], members[1:])
	if err != nil {
		return PlanView{}, err
	}
	if !created {
		return PlanView{}, fmt.Errorf("%w: the show already has an open plan", ErrConflict)
	}
	plan.AddedShow = added
	approved, err := s.approveNew(ctx, plan, in.ApproveInput, approver)
	if err != nil {
		return PlanView{}, err
	}
	return s.view(ctx, approved, false)
}

// approveNew approves a plan OwnerStart has just created. Should that fail,
// the plan is declined rather than left pending, so the show is free for a
// retry.
func (s *Service) approveNew(ctx context.Context, plan domain.BingePlan, in ApproveInput, approver string) (domain.BingePlan, error) {
	defer s.lock(plan.ID)()
	approved, err := s.approveLocked(ctx, plan, in, approver)
	if err == nil {
		return approved, nil
	}
	if cur, gerr := s.db.GetBingePlan(ctx, plan.ID); gerr == nil && cur.State == StatePending {
		cur.State, cur.Waiting, cur.EndedAt = StateDeclined, WaitingNone, s.now()
		cur.DeclinedReason = "Curator could not approve the plan it started"
		if derr := s.db.SaveBingePlan(ctx, cur); derr != nil {
			s.log.Warn("binge: could not decline an owner-started plan after its approval failed", "plan", plan.ID, "err", logging.SafeErr(derr))
		}
	}
	return plan, err
}

// Decline refuses a pending plan with a reason Cinema shows.
func (s *Service) Decline(ctx context.Context, id int64, reason string) (PlanView, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 500 {
		return PlanView{}, fmt.Errorf("%w: a reason of 1-500 characters is required", ErrInvalid)
	}
	defer s.lock(id)()
	plan, err := s.ownerPlan(ctx, id)
	if err != nil {
		return PlanView{}, err
	}
	if plan.State != StatePending {
		return PlanView{}, fmt.Errorf("%w: only a pending plan can be declined", ErrConflict)
	}
	plan.State, plan.DeclinedReason, plan.Waiting, plan.EndedAt = StateDeclined, reason, WaitingNone, s.now()
	if err := s.db.SaveBingePlan(ctx, plan); err != nil {
		return PlanView{}, err
	}
	return s.view(ctx, plan, false)
}

// End ends an open plan at the owner's word.
func (s *Service) End(ctx context.Context, id int64) (PlanView, error) {
	defer s.lock(id)()
	plan, err := s.ownerPlan(ctx, id)
	if err != nil {
		return PlanView{}, err
	}
	if !Open(plan.State) {
		return PlanView{}, fmt.Errorf("%w: the plan is already over", ErrConflict)
	}
	if plan, err = s.end(ctx, plan, EndOwner, ""); err != nil {
		return PlanView{}, err
	}
	return s.view(ctx, plan, false)
}

// DecideMember approves or declines a pending join (ADR 0033 §2: a join
// that is not an accepted invitation needs the owner).
func (s *Service) DecideMember(ctx context.Context, planID, memberID int64, approve bool) (PlanView, error) {
	defer s.lock(planID)()
	plan, err := s.ownerPlan(ctx, planID)
	if err != nil {
		return PlanView{}, err
	}
	if !Open(plan.State) {
		return PlanView{}, fmt.Errorf("%w: the plan is over", ErrConflict)
	}
	members, err := s.db.BingeMembers(ctx, planID)
	if err != nil {
		return PlanView{}, err
	}
	for _, m := range members {
		if m.ID != memberID {
			continue
		}
		if m.State != string(MemberPending) {
			return PlanView{}, fmt.Errorf("%w: only a pending join can be decided", ErrConflict)
		}
		if approve {
			m.JoinedBy = "approved"
			activate(&m, s.now())
		} else {
			m.State = string(MemberDeclined)
		}
		if err := s.db.SaveBingeMember(ctx, m); err != nil {
			return PlanView{}, err
		}
		if approve && plan.State != StatePending {
			// The owner's OK for a join is the OK for its backfill (§2), the
			// owner-offloaded episodes in it included.
			if err := s.listOwnerOffloaded(ctx, plan); err != nil {
				return PlanView{}, err
			}
		}
		if plan, err = s.reconcileLocked(ctx, planID); err != nil {
			return PlanView{}, err
		}
		return s.view(ctx, plan, false)
	}
	return PlanView{}, ErrNotFound
}

// UpdateInput changes an open plan's pause days or budget. Both are the
// owner's own decisions, so this is their re-approval (§11).
type UpdateInput struct {
	PauseDays   *int
	BudgetBytes *int64
}

// Update applies an UpdateInput.
func (s *Service) Update(ctx context.Context, id int64, in UpdateInput) (PlanView, error) {
	defer s.lock(id)()
	plan, err := s.ownerPlan(ctx, id)
	if err != nil {
		return PlanView{}, err
	}
	if !Open(plan.State) {
		return PlanView{}, fmt.Errorf("%w: the plan is over", ErrConflict)
	}
	if in.PauseDays != nil {
		if !validPauseDays(*in.PauseDays) {
			return PlanView{}, fmt.Errorf("%w: pause days must be 7-90", ErrInvalid)
		}
		plan.PauseDays = *in.PauseDays
	}
	if in.BudgetBytes != nil {
		if *in.BudgetBytes <= 0 {
			return PlanView{}, fmt.Errorf("%w: the budget must be positive", ErrInvalid)
		}
		plan.BudgetBytes = *in.BudgetBytes
	}
	if err := s.db.SaveBingePlan(ctx, plan); err != nil {
		return PlanView{}, err
	}
	if plan, err = s.reconcileLocked(ctx, id); err != nil {
		return PlanView{}, err
	}
	return s.view(ctx, plan, false)
}

// gib rounds budgets up to whole GiB, the unit the owner reads them in.
const gib = int64(1) << 30

// Estimate is the default budget (§6): the median episode size of the show's
// files, or a typical size for the profile when it has none, times
// lookahead + keep_after + 2 (the extra one covers a release in flight),
// rounded up to a whole GiB.
func (s *Service) Estimate(ctx context.Context, plan domain.BingePlan) int64 {
	per := s.episodeEstimate(ctx, plan)
	total := per * int64(plan.Lookahead+plan.KeepAfter+2)
	return (total + gib - 1) / gib * gib
}

// episodeEstimate is the expected size of one episode.
func (s *Service) episodeEstimate(ctx context.Context, plan domain.BingePlan) int64 {
	if plan.MediaItemID > 0 {
		if median, err := s.db.MedianEpisodeBytes(ctx, plan.MediaItemID); err == nil && median > 0 {
			return median
		}
	}
	runtime := 45
	if plan.MediaItemID > 0 {
		if item, err := s.db.GetMediaItemFull(ctx, plan.MediaItemID); err == nil && item.Runtime > 0 {
			runtime = item.Runtime
		}
	}
	resolution := 1080
	profileID := plan.ProfileID
	if profileID == 0 {
		profileID = s.db.DefaultProfileID(ctx, domain.KindSeries)
	}
	if p, err := s.db.GetProfile(ctx, profileID); err == nil && p.Target.Resolution > 0 {
		resolution = p.Target.Resolution
	}
	return typicalBytesPerMinute(resolution) * int64(runtime)
}

// typicalBytesPerMinute is a typical episode bitrate for a profile's target
// resolution: a WEB-DL's size, which is what plans grab first. It is only the
// starting point of an estimate the owner sees and can change.
func typicalBytesPerMinute(resolution int) int64 {
	const mb = int64(1) << 20
	switch {
	case resolution >= 2160:
		return 180 * mb
	case resolution >= 1080:
		return 45 * mb
	case resolution >= 720:
		return 25 * mb
	default:
		return 12 * mb
	}
}

// MemberView is a member with their position.
type MemberView struct {
	domain.BingeMember
	Next     *Ep        `json:"next"`
	PausesAt *time.Time `json:"pausesAt"`
}

// PlanView is a plan as the owner reads it.
type PlanView struct {
	domain.BingePlan
	Members        []MemberView `json:"members"`
	Lead           *Ep          `json:"lead"`
	Trail          *Ep          `json:"trail"`
	Window         []Ep         `json:"window"`
	BudgetEstimate int64        `json:"budgetEstimate"`
	// UsageBytes is the plan's files on disk plus its grabs in flight (§6).
	UsageBytes int64 `json:"usageBytes"`
	// Reacquire is the owner-offloaded episodes the approval listed (§6).
	Reacquire []Ep `json:"reacquire"`
	// Episodes is each regular episode's state as binge_status gives it
	// (contract §4.8), with the members a kept episode waits for; Holders
	// counts the non-member holds that still hold. Only one open plan's read
	// (Get) has them, and the list for a complete plan, whose kept episodes
	// say why it is still open; when they cannot be read the view goes
	// without them.
	Episodes []map[string]any `json:"episodes,omitempty"`
	Holders  int              `json:"holders"`
}

// PlanDefaults is what the owner sees before approving or starting a plan
// for a show (§11: the settings and defaults are shown first): the root
// and profile the approval would freeze (root 0 when neither the owner nor
// the show names one), the policy defaults and the budget estimate (§6).
type PlanDefaults struct {
	MediaItemID    int64 `json:"mediaItemId"`
	RootFolderID   int64 `json:"rootFolderId"`
	ProfileID      int64 `json:"profileId"`
	PauseDays      int   `json:"pauseDays"`
	Lookahead      int   `json:"lookahead"`
	KeepAfter      int   `json:"keepAfter"`
	EpisodeBytes   int64 `json:"episodeBytes"`
	BudgetEstimate int64 `json:"budgetEstimate"`
	// Reacquire is, for a pending plan named by id, the owner-offloaded
	// episodes in its members' windows that approving it re-acquires (§6).
	Reacquire []Ep `json:"reacquire"`
}

// Defaults answers PlanDefaults for a show by its tmdb id, under the
// profile the owner picked (0 for the default), resolving them as an
// approval would. A planID names a pending plan of that show, whose
// approval preview then lists the episodes it would re-acquire.
func (s *Service) Defaults(ctx context.Context, tmdbID, profileID, planID int64) (PlanDefaults, error) {
	var pending domain.BingePlan
	if planID > 0 {
		var err error
		if pending, err = s.ownerPlan(ctx, planID); err != nil {
			return PlanDefaults{}, err
		}
		if tmdbID == 0 {
			tmdbID = pending.TmdbID
		}
		if pending.TmdbID != tmdbID {
			return PlanDefaults{}, fmt.Errorf("%w: the plan is for another show", ErrInvalid)
		}
	}
	if tmdbID <= 0 {
		return PlanDefaults{}, fmt.Errorf("%w: a show's tmdb id is required", ErrInvalid)
	}
	if err := s.validate(ctx, ApproveInput{ProfileID: profileID}); err != nil {
		return PlanDefaults{}, err
	}
	plan := defaultPlan("", 0)
	plan.TmdbID = tmdbID
	var itemProfile int64
	id, err := s.db.FindItemByIDs(ctx, domain.KindSeries, tmdbID, "")
	switch {
	case err == nil:
		item, err := s.db.GetMediaItemFull(ctx, id)
		if err != nil {
			return PlanDefaults{}, err
		}
		plan.MediaItemID, plan.RootFolderID, itemProfile = id, item.RootFolderID, item.QualityProfileID
	case !errors.Is(err, sqlite.ErrNotFound):
		return PlanDefaults{}, err
	}
	plan.ProfileID = firstNonZero(profileID, itemProfile, s.db.DefaultProfileID(ctx, domain.KindSeries))
	d := PlanDefaults{
		MediaItemID: plan.MediaItemID, RootFolderID: plan.RootFolderID, ProfileID: plan.ProfileID,
		PauseDays: plan.PauseDays, Lookahead: plan.Lookahead, KeepAfter: plan.KeepAfter,
		EpisodeBytes: s.episodeEstimate(ctx, plan), BudgetEstimate: s.Estimate(ctx, plan),
		Reacquire: []Ep{},
	}
	if planID > 0 && pending.State == StatePending {
		// Approval adds a missing show first, so the plan may not name it yet.
		if pending.MediaItemID == 0 {
			pending.MediaItemID = plan.MediaItemID
		}
		eps, err := s.ownerOffloadedInWindow(ctx, pending)
		if err != nil {
			return PlanDefaults{}, err
		}
		d.Reacquire = append(d.Reacquire, eps...)
	}
	return d, nil
}

func epPtr(e Ep) *Ep {
	if e.IsZero() {
		return nil
	}
	return &e
}

// List returns every plan for the owner.
func (s *Service) List(ctx context.Context) ([]PlanView, error) {
	plans, err := s.db.ListBingePlans(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]PlanView, 0, len(plans))
	for _, p := range plans {
		v, err := s.view(ctx, p, p.State == StateComplete)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// Get returns one plan for the owner.
func (s *Service) Get(ctx context.Context, id int64) (PlanView, error) {
	plan, err := s.ownerPlan(ctx, id)
	if err != nil {
		return PlanView{}, err
	}
	return s.view(ctx, plan, true)
}

// view is the plan as the owner reads it; episodes adds its episode states
// and holders, which cost a read of the show's files, downloads and holds.
func (s *Service) view(ctx context.Context, plan domain.BingePlan, episodes bool) (PlanView, error) {
	ev, err := s.evaluate(ctx, plan)
	if err != nil {
		return PlanView{}, err
	}
	v := PlanView{
		BingePlan: plan, Lead: epPtr(ev.result.Lead), Trail: epPtr(ev.result.Trail),
		Window: ev.result.Window, BudgetEstimate: s.Estimate(ctx, plan),
	}
	if v.Window == nil {
		v.Window = []Ep{}
	}
	if v.UsageBytes, err = s.planUsage(ctx, ev); err != nil {
		return PlanView{}, err
	}
	listed, err := s.db.BingeReacquire(ctx, plan.ID)
	if err != nil {
		return PlanView{}, err
	}
	v.Reacquire = []Ep{}
	for e := range listed {
		v.Reacquire = append(v.Reacquire, Ep{Season: e[0], Episode: e[1]})
	}
	slices.SortFunc(v.Reacquire, func(a, b Ep) int { return a.Compare(b) })
	if episodes && Open(plan.State) {
		eps, holders, err := s.episodeView(ctx, ev, true)
		if err != nil {
			// The plan itself was read (and may just have been changed);
			// its episode states are a detail the panel can do without.
			s.log.Warn("binge: episode states unavailable", "plan", plan.ID, "err", logging.SafeErr(err))
		} else {
			v.Episodes, v.Holders = eps, holders
		}
	}
	for _, m := range ev.members {
		mv := MemberView{BingeMember: m}
		if pos, ok := ev.result.Positions[m.UserID]; ok {
			mv.Next = epPtr(pos.Next)
		}
		if at, ok := pausesAt(m, plan); ok {
			mv.PausesAt = &at
		}
		v.Members = append(v.Members, mv)
	}
	return v, nil
}

func pausesAt(m domain.BingeMember, plan domain.BingePlan) (time.Time, bool) {
	if m.State != string(MemberActive) {
		return time.Time{}, false
	}
	c := Clock{Accumulated: m.ClockAccumulated, Ticked: m.ClockTicked}
	return c.PausesAt(plan.PauseDays)
}
