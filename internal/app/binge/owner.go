package binge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/app/library"
	"github.com/pjunod/monarr/internal/domain"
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

func (s *Service) ownerPlan(ctx context.Context, id int64) (domain.BingePlan, error) {
	plan, err := s.db.GetBingePlan(ctx, id)
	if errors.Is(err, sqlite.ErrNotFound) {
		return plan, ErrNotFound
	}
	return plan, err
}

// Approve approves a pending plan, freezing its policy.
func (s *Service) Approve(ctx context.Context, id int64, in ApproveInput, approver string) (PlanView, error) {
	plan, err := s.ownerPlan(ctx, id)
	if err != nil {
		return PlanView{}, err
	}
	if plan.State != StatePending {
		return PlanView{}, fmt.Errorf("%w: only a pending plan can be approved", ErrConflict)
	}
	if plan, err = s.approve(ctx, plan, in, approver); err != nil {
		return PlanView{}, err
	}
	return s.view(ctx, plan)
}

// approve freezes the policy and makes the plan active (the reconcile that
// follows settles caught_up, dormant or complete). A show Curator does not
// have is added first, unmonitored with monitoring "none", so nothing but
// the plan will ever want its episodes: the plan's own `binge` monitor mode
// and acquisition arrive in phase 2b.
func (s *Service) approve(ctx context.Context, plan domain.BingePlan, in ApproveInput, approver string) (domain.BingePlan, error) {
	if in.PauseDays != 0 && !validPauseDays(in.PauseDays) {
		return plan, fmt.Errorf("%w: pause days must be 7-90", ErrInvalid)
	}
	if in.BudgetBytes < 0 || in.RootFolderID < 0 || in.ProfileID < 0 {
		return plan, fmt.Errorf("%w: budget, root and profile cannot be negative", ErrInvalid)
	}
	if plan.MediaItemID == 0 {
		item, err := s.addShow(ctx, plan, in)
		if err != nil {
			return plan, err
		}
		plan.MediaItemID = item.ID
	}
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
	plan.State, plan.Waiting, plan.ApprovedBy, plan.ApprovedAt = StateActive, WaitingNone, approver, s.now()
	if err := s.db.SaveBingePlan(ctx, plan); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return plan, fmt.Errorf("%w: the show already has an open plan", ErrConflict)
		}
		return plan, err
	}
	s.log.Info("binge: plan approved", "plan", plan.ID, "item", plan.MediaItemID, "by", approver, "budget", plan.BudgetBytes)
	return s.reconcileByID(ctx, plan.ID)
}

func (s *Service) addShow(ctx context.Context, plan domain.BingePlan, in ApproveInput) (domain.MediaItem, error) {
	if id, err := s.db.FindItemByIDs(ctx, domain.KindSeries, plan.TmdbID, ""); err == nil {
		return domain.MediaItem{ID: id}, nil
	}
	if s.lib == nil || plan.TmdbID == 0 {
		return domain.MediaItem{}, ErrUnavailable
	}
	item, err := s.lib.Add(ctx, library.AddRequest{
		Kind: domain.KindSeries, TMDBID: plan.TmdbID, RootFolderID: in.RootFolderID,
		QualityProfileID: in.ProfileID, Monitored: false, Monitor: "none",
	})
	if err != nil {
		return item, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return item, nil
}

func firstNonZero(vs ...int64) int64 {
	for _, v := range vs {
		if v != 0 {
			return v
		}
	}
	return 0
}

// Decline refuses a pending plan with a reason Cinema shows.
func (s *Service) Decline(ctx context.Context, id int64, reason string) (PlanView, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > 500 {
		return PlanView{}, fmt.Errorf("%w: a reason of 1-500 characters is required", ErrInvalid)
	}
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
	return s.view(ctx, plan)
}

// End ends an open plan at the owner's word.
func (s *Service) End(ctx context.Context, id int64) (PlanView, error) {
	plan, err := s.ownerPlan(ctx, id)
	if err != nil {
		return PlanView{}, err
	}
	if !Open(plan.State) {
		return PlanView{}, fmt.Errorf("%w: the plan is already over", ErrConflict)
	}
	if plan, err = s.end(ctx, plan, EndOwner); err != nil {
		return PlanView{}, err
	}
	return s.view(ctx, plan)
}

// DecideMember approves or declines a pending join (ADR 0033 §2: a join
// that is not an accepted invitation needs the owner).
func (s *Service) DecideMember(ctx context.Context, planID, memberID int64, approve bool) (PlanView, error) {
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
			m.State, m.JoinedBy, m.LastActivity = string(MemberActive), "approved", s.now()
		} else {
			m.State = string(MemberDeclined)
		}
		if err := s.db.SaveBingeMember(ctx, m); err != nil {
			return PlanView{}, err
		}
		if plan, err = s.reconcileByID(ctx, planID); err != nil {
			return PlanView{}, err
		}
		return s.view(ctx, plan)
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
	if plan, err = s.reconcileByID(ctx, id); err != nil {
		return PlanView{}, err
	}
	return s.view(ctx, plan)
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
		v, err := s.view(ctx, p)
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
	return s.view(ctx, plan)
}

func (s *Service) view(ctx context.Context, plan domain.BingePlan) (PlanView, error) {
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
	for _, m := range ev.members {
		mv := MemberView{BingeMember: m}
		if pos, ok := ev.result.Positions[m.UserID]; ok {
			mv.Next = epPtr(pos.Next)
		}
		if at, ok := pausesAt(m, plan, ev.in.Now); ok {
			mv.PausesAt = &at
		}
		v.Members = append(v.Members, mv)
	}
	return v, nil
}

func pausesAt(m domain.BingeMember, plan domain.BingePlan, now time.Time) (time.Time, bool) {
	if m.State != string(MemberActive) {
		return time.Time{}, false
	}
	c := Clock{Accumulated: m.ClockAccumulated, RunningSince: m.ClockRunningSince}
	return c.PausesAt(now, plan.PauseDays)
}
