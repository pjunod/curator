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

// OpenInput turns binge on for a show (ADR 0033 §2, §11): from Add media's
// Binge mode, by its tmdb id, or from the toggle on the show's page.
type OpenInput struct {
	TmdbID int64
	ApproveInput
}

// Open turns binge on for a show: an approved plan, approved by that act,
// with no requester and no members (OpenJoin). It waits, dormant and with
// no clock, until a user of the connected Cinema joins from Cinema, and any
// of them joins at once (§2). The show is added in the `binge` mode first
// when Curator does not have it, so a show that cannot be added leaves no
// plan behind and the owner can simply retry; a show Curator has is
// switched to `binge` once its plan stands, so it wants exactly what the
// plan admits (§8). Turning binge on for a show whose open plan Cinema
// asked for answers that plan as a conflict: approve it instead.
func (s *Service) Open(ctx context.Context, in OpenInput, approver string) (PlanView, error) {
	if in.TmdbID <= 0 {
		return PlanView{}, fmt.Errorf("%w: a show's tmdb id is required", ErrInvalid)
	}
	if err := s.validate(ctx, in.ApproveInput); err != nil {
		return PlanView{}, err
	}
	conn, err := s.db.CinemaConnection(ctx)
	if errors.Is(err, sqlite.ErrNotFound) || err == nil && conn.Issuer == "" {
		return PlanView{}, fmt.Errorf("%w: connect Cinema first; the people who binge join from Cinema", ErrInvalid)
	}
	if err != nil {
		return PlanView{}, err
	}
	item, added, err := s.addShow(ctx, in.TmdbID, in.ApproveInput)
	if err != nil {
		return PlanView{}, err
	}
	plan := defaultPlan(conn.Issuer, conn.Generation)
	plan.TmdbID, plan.MediaItemID, plan.OpenJoin = in.TmdbID, item.ID, true
	plan, created, err := s.db.CreateBingePlan(ctx, plan, domain.BingeMember{}, nil)
	if err != nil {
		return PlanView{}, err
	}
	if !created {
		return PlanView{}, fmt.Errorf("%w: the show already has an open plan", ErrConflict)
	}
	plan.AddedShow = added
	// Opening approves bringing back what the owner had offloaded, as the
	// dialog listed it (§6): that list, frozen now, and nothing offloaded
	// later.
	if err := s.freezeOffloaded(ctx, plan); err != nil {
		return PlanView{}, err
	}
	approved, err := s.approveNew(ctx, plan, in.ApproveInput, approver)
	if err != nil {
		return PlanView{}, err
	}
	if !added {
		if err := s.switchToBinge(ctx, item.ID); err != nil {
			// The plan stands; the show keeps its own mode until the owner
			// switches it, and the plan still admits its missing episodes.
			s.log.Warn("binge: could not switch the show to the binge mode", "plan", approved.ID, "item", item.ID, "err", logging.SafeErr(err))
		}
	}
	return s.view(ctx, approved, false)
}

// showOffloaded is every regular episode of the show the owner offloaded.
func (s *Service) showOffloaded(ctx context.Context, itemID int64) ([]Ep, error) {
	item, err := s.db.GetMediaItemFull(ctx, itemID)
	if err != nil {
		return nil, err
	}
	var out []Ep
	for _, e := range episodesOf(item, s.now()) {
		if e.Offloaded {
			out = append(out, e.Ep)
		}
	}
	return out, nil
}

// freezeOffloaded records, for a plan being opened, the show's
// owner-offloaded episodes as approved for re-acquiring (§6).
func (s *Service) freezeOffloaded(ctx context.Context, plan domain.BingePlan) error {
	eps, err := s.showOffloaded(ctx, plan.MediaItemID)
	if err != nil || len(eps) == 0 {
		return err
	}
	list := make([][2]int, 0, len(eps))
	for _, e := range eps {
		list = append(list, [2]int{e.Season, e.Episode})
	}
	return s.db.AddBingeReacquire(ctx, plan.ID, list)
}

// switchToBinge puts a show Curator already has into the `binge` mode,
// monitored, so it wants exactly what its plan admits (§8).
func (s *Service) switchToBinge(ctx context.Context, itemID int64) error {
	if s.lib == nil {
		return ErrUnavailable
	}
	current, err := s.db.GetMediaItemFull(ctx, itemID)
	if err != nil {
		return err
	}
	mode := domain.MonitorBinge
	req := library.UpdateRequest{Monitor: &mode}
	if !current.Monitored && !current.Offloaded() {
		on := true
		req.Monitored = &on
	}
	_, err = s.lib.UpdateItem(ctx, itemID, req)
	return err
}

// ModeChanged is told when the owner changes a show's monitor mode from
// one value to another. A show switched away from `binge` ends its
// owner-opened plan: the mode is the toggle (§2, §8). Plans Cinema asked
// for are unaffected; they never depended on the show's mode.
func (s *Service) ModeChanged(ctx context.Context, itemID int64, from, to string) error {
	if from != domain.MonitorBinge || to == domain.MonitorBinge {
		return nil
	}
	plan, err := s.db.OpenBingePlanForShow(ctx, itemID, 0)
	if errors.Is(err, sqlite.ErrNotFound) {
		return nil
	}
	if err != nil || !plan.OpenJoin {
		return err
	}
	defer s.lock(plan.ID)()
	if plan, err = s.ownerPlan(ctx, plan.ID); err != nil || !Open(plan.State) {
		return err
	}
	_, err = s.end(ctx, plan, EndOwner, "")
	return err
}

// approveNew approves a plan Open has just created. Should that fail,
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
		cur.DeclinedReason = "Curator could not turn binge on for the show"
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
			// LeftAt marks the owner's no: only they let this person in
			// later, even on a plan they opened (removed).
			m.State, m.LeftAt = string(MemberDeclined), s.now()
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

// RemoveMember takes an active or paused member out of an open plan, at
// once (ADR 0033 §2). What only they still needed is offloaded by the next
// reconcile, as when someone leaves. They can ask to join again, but that
// is a join the owner decides, even on a plan the owner opened. Removing
// the last member of a plan Cinema asked for ends it, as the owner's act.
func (s *Service) RemoveMember(ctx context.Context, planID, memberID int64) (PlanView, error) {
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
		if m.State != string(MemberActive) && m.State != string(MemberPaused) {
			return PlanView{}, fmt.Errorf("%w: only an active or paused member can be removed; decline a pending join instead", ErrConflict)
		}
		m.State, m.LeftAt, m.ClockTicked = string(MemberDeclined), s.now(), time.Time{}
		if err := s.db.SaveBingeMember(ctx, m); err != nil {
			return PlanView{}, err
		}
		if !plan.OpenJoin && !anyoneIn(members, m.ID) {
			if plan, err = s.end(ctx, plan, EndOwner, ""); err != nil {
				return PlanView{}, err
			}
			return s.view(ctx, plan, false)
		}
		if plan, err = s.reconcileLocked(ctx, planID); err != nil {
			return PlanView{}, err
		}
		return s.view(ctx, plan, false)
	}
	return PlanView{}, ErrNotFound
}

// anyoneIn reports whether a member other than except is active or paused.
func anyoneIn(members []domain.BingeMember, except int64) bool {
	for _, m := range members {
		if m.ID != except && (m.State == string(MemberActive) || m.State == string(MemberPaused)) {
			return true
		}
	}
	return false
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
	// Offloaded is, for a show Curator has and no plan named, every regular
	// episode the owner offloaded. Turning binge on approves bringing them
	// back as joiners' windows reach them (§6, §11), so the owner sees them
	// before committing.
	Offloaded []Ep `json:"offloaded"`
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
		Reacquire: []Ep{}, Offloaded: []Ep{},
	}
	if planID == 0 && plan.MediaItemID > 0 {
		eps, err := s.showOffloaded(ctx, plan.MediaItemID)
		if err != nil {
			return PlanDefaults{}, err
		}
		d.Offloaded = append(d.Offloaded, eps...)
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
