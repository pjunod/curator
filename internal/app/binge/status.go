package binge

import (
	"context"
	"errors"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// binge_status (contract §4.8): a direct read Cinema polls. It changes
// nothing, never includes bytes, and names members only to a member, the
// requester or a Cinema admin.

// Defaults is what the start dialog shows for a show without a plan.
func Defaults() map[string]any {
	p := DefaultPolicy()
	return map[string]any{"lookahead": p.Lookahead, "keep_after": p.KeepAfter, "pause_days": p.PauseDays}
}

// ShowStatus answers binge_status for one show: the plan's full form, or
// state "none" with the defaults when it has no open plan. Someone whose
// request the owner just declined gets that answer instead.
func (s *Service) ShowStatus(ctx context.Context, itemID, tmdbID int64, asker Person) (map[string]any, error) {
	plan, err := s.db.OpenBingePlanForShow(ctx, itemID, tmdbID)
	// The plan may close between finding it and reading it.
	if errors.Is(err, sqlite.ErrNotFound) || err == nil && !Open(plan.State) {
		declined, err := s.declinedFor(ctx, itemID, tmdbID, asker)
		if err != nil || declined != nil {
			return declined, err
		}
		return map[string]any{"matched": true, "state": "none", "defaults": Defaults()}, nil
	}
	if err != nil {
		return nil, err
	}
	if plan.Issuer != asker.Issuer {
		return nil, ErrForbidden
	}
	return s.status(ctx, plan, asker, true)
}

// declinedShownFor is how long the person who asked for a plan is told the
// owner declined it, and why. The show then reads as having no plan.
const declinedShownFor = 7 * 24 * time.Hour

// declinedFor is the answer to the person whose request for the show the
// owner declined in the last week, nil for everyone else: the reason is
// written to them. Only the show's newest plan counts, so a later plan that
// has ended does not bring an older refusal back; one of the owner's own that
// never got going is no answer to anyone, and is passed over.
func (s *Service) declinedFor(ctx context.Context, itemID, tmdbID int64, asker Person) (map[string]any, error) {
	if asker.UserID == "" {
		return nil, nil
	}
	plan, err := s.db.LatestAnsweredBingePlanForShow(ctx, itemID, tmdbID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if plan.State != StateDeclined || plan.Issuer != asker.Issuer || plan.RequesterUserID != asker.UserID ||
		s.now().Sub(plan.EndedAt) >= declinedShownFor {
		return nil, nil
	}
	return map[string]any{
		"matched": true, "plan_id": plan.ID, "tmdb": plan.TmdbID, "state": plan.State, "open": false,
		"waiting":      nil,
		"requested_by": map[string]string{"user_id": plan.RequesterUserID, "user": plan.RequesterName},
		"approver":     plan.ApprovedBy, "declined_reason": plan.DeclinedReason, "defaults": Defaults(),
	}, nil
}

// PersonStatus answers binge_status without show ids: the asker's open
// plans in the short form; open_plans, the owner-opened plans they are not
// in and were not removed from, which they may join at once; and plan_shows — every open plan's
// show, which Cinema needs to apply the consent rule and to know when to
// send holder.
func (s *Service) PersonStatus(ctx context.Context, asker Person) (map[string]any, error) {
	open, err := s.db.OpenBingePlans(ctx)
	if err != nil {
		return nil, err
	}
	shows := []map[string]any{}
	for _, p := range open {
		if p.Issuer != asker.Issuer {
			continue
		}
		show := map[string]any{"plan_id": p.ID, "tmdb": p.TmdbID}
		if p.MediaItemID > 0 {
			if ids, err := s.db.GetMediaItemFull(ctx, p.MediaItemID); err == nil && ids.IDs.IMDB != "" {
				show["imdb"] = ids.IDs.IMDB
			}
		}
		shows = append(shows, show)
	}
	plans, joinable := []map[string]any{}, []map[string]any{}
	if asker.UserID != "" {
		mine, err := s.db.BingePlansForPerson(ctx, asker.Issuer, asker.UserID)
		if err != nil {
			return nil, err
		}
		in := map[int64]bool{}
		for _, p := range mine {
			in[p.ID] = true
			short, err := s.status(ctx, p, asker, false)
			if err != nil {
				return nil, err
			}
			plans = append(plans, short)
		}
		for _, p := range open {
			if p.Issuer != asker.Issuer || !p.OpenJoin || in[p.ID] {
				continue
			}
			// Someone the owner removed may not join at once (§2).
			if m, ok, err := s.member(ctx, p.ID, asker); err != nil {
				return nil, err
			} else if ok && removed(m) {
				continue
			}
			short, err := s.status(ctx, p, asker, false)
			if err != nil {
				return nil, err
			}
			joinable = append(joinable, short)
		}
	}
	// `state: ok` marks a Curator with binge plans, as every other binge
	// reply's state does (contract §4.8).
	return map[string]any{"matched": true, "state": "ok", "plans": plans, "open_plans": joinable, "plan_shows": shows}, nil
}

func (s *Service) privileged(plan domain.BingePlan, members []domain.BingeMember, asker Person) bool {
	if asker.UserID == "" {
		return false
	}
	if asker.Admin || requesterPresent(plan, members, asker.UserID) {
		return true
	}
	for _, m := range members {
		if m.UserID == asker.UserID && m.Issuer == asker.Issuer &&
			(m.State == string(MemberActive) || m.State == string(MemberPaused)) {
			return true
		}
	}
	return false
}

func epJSON(e Ep) any {
	if e.IsZero() {
		return nil
	}
	return map[string]int{"season": e.Season, "episode": e.Episode}
}

// status builds the plan's form; full adds the episodes.
func (s *Service) status(ctx context.Context, plan domain.BingePlan, asker Person, full bool) (map[string]any, error) {
	ev, err := s.evaluate(ctx, plan)
	if err != nil {
		return nil, err
	}
	priv := s.privileged(plan, ev.members, asker)
	var requestedBy any // an owner-opened plan has no requester
	if plan.RequesterUserID != "" {
		requestedBy = map[string]string{"user_id": plan.RequesterUserID, "user": plan.RequesterName}
	}
	out := map[string]any{
		"matched": true, "plan_id": plan.ID, "tmdb": plan.TmdbID, "state": plan.State, "open": plan.OpenJoin,
		"waiting": nil, "requested_by": requestedBy,
		"approver": plan.ApprovedBy, "lookahead": plan.Lookahead, "keep_after": plan.KeepAfter,
		"pause_days": plan.PauseDays, "lead": epJSON(ev.result.Lead), "trail": epJSON(ev.result.Trail),
	}
	if plan.Waiting != "" {
		out["waiting"] = plan.Waiting
		if plan.Waiting == WaitingGroup && priv {
			out["waiting_for"] = plan.WaitingFor
		}
	}
	if priv {
		members := []map[string]any{}
		for _, m := range ev.members {
			if m.State == string(MemberLeft) || m.State == string(MemberDeclined) {
				continue
			}
			entry := map[string]any{"user_id": m.UserID, "user": m.Name, "state": m.State, "next": nil, "pauses_at": nil,
				"from": map[string]int{"season": m.FromSeason, "episode": m.FromEpisode}}
			if pos, ok := ev.result.Positions[m.UserID]; ok {
				entry["next"] = epJSON(pos.Next)
			}
			if at, ok := pausesAt(m, plan); ok {
				entry["pauses_at"] = at.Unix()
			}
			members = append(members, entry)
		}
		out["members"] = members
	}
	if !full {
		return out, nil
	}
	eps, _, err := s.episodeView(ctx, ev, priv)
	if err != nil {
		return nil, err
	}
	out["episodes"] = eps
	return out, nil
}

// episodeView is every regular episode's state (episodeStates) and how many
// non-member holds still hold, as binge_status and the owner's plan view
// give them. priv adds the members an episode is kept waiting for.
func (s *Service) episodeView(ctx context.Context, ev evaluation, priv bool) ([]map[string]any, int, error) {
	holds, err := s.holds(ctx, ev.plan.ID)
	if err != nil {
		return nil, 0, err
	}
	off, err := s.offloadState(ctx, ev)
	if err != nil {
		return nil, 0, err
	}
	acq, err := s.acquisitionView(ctx, ev)
	if err != nil {
		return nil, 0, err
	}
	if !offloading(ev.plan.State) {
		off = Offloads{}
	}
	refs := map[string]bool{}
	for _, h := range holds {
		refs[h.Ref] = true
	}
	return episodeStates(ev.result, holds, off, priv, acq), len(refs), nil
}

// episodeAcq is what acquisition says about one episode for binge_status.
type episodeAcq struct {
	// Target is the plan's target state for it, "" when it has none.
	Target string
	// Downloading: a grab covering it is in flight, Progress (0-1) along.
	Downloading bool
	Progress    float64
	// InWindow: the plan admits it when it can (its window, while the plan
	// is active or caught_up).
	InWindow bool
}

// acquisitionView reads each episode's acquisition state for binge_status.
func (s *Service) acquisitionView(ctx context.Context, ev evaluation) (map[Ep]episodeAcq, error) {
	out := map[Ep]episodeAcq{}
	if ev.plan.MediaItemID == 0 {
		return out, nil
	}
	f, err := s.facts(ctx, ev)
	if err != nil {
		return nil, err
	}
	if ev.plan.State == StateActive || ev.plan.State == StateCaughtUp {
		for _, e := range ev.result.Window {
			out[e] = episodeAcq{InWindow: true}
		}
	}
	for e := range f.eps {
		a := out[e]
		if t, ok := f.targets[e]; ok {
			a.Target = t.State
		}
		if d := f.planCover(e, 0); d != nil {
			a.Downloading, a.Progress = true, d.Progress
		} else if d := f.otherCover(ev.plan.MediaItemID, e); d != nil {
			a.Downloading, a.Progress = true, d.Progress
		}
		if a != (episodeAcq{}) {
			out[e] = a
		}
	}
	return out, nil
}

// episodeStates lists every regular episode's state (contract §4.8):
//
//   - downloading (with progress): a grab covering it is in flight;
//   - offloaded, or ready / kept (with its reason) on disk; an episode the
//     watch rules let go is kept with reason `offload_unavailable` (Cinema
//     would drop the watch history) or `sync` (no fresh binge_sync snapshot
//     backs it yet);
//   - not_aired (with the air date);
//   - searching: the plan admitted it and is looking for a release (a
//     re-acquired offloaded episode included);
//   - waiting_space: in the window, not admitted yet (the plan's budget or
//     its store's floor; the plan's `waiting` says which);
//   - not_in_window: aired, not on disk, and outside the window — ahead of
//     the lead, or behind everyone's starting point — so the plan does not
//     acquire it now.
func episodeStates(p Plan, holds []Hold, off Offloads, priv bool, acq map[Ep]episodeAcq) []map[string]any {
	out := []map[string]any{}
	for _, e := range p.Episodes() {
		entry := map[string]any{"season": e.Season, "episode": e.Episode}
		a := acq[e.Ep]
		searching := sqlite.BingeAcquiringState(a.Target)
		switch {
		case e.Ready:
			entry["state"] = "ready"
			if v := p.Keep(e.Ep, holds); v.Reason != "" {
				entry["state"], entry["reason"] = "kept", v.Reason
				if priv && len(v.WaitingFor) > 0 {
					entry["waiting_for"] = v.WaitingFor
				}
			} else if reason := offloadReason(off, e.Ep); reason != "" {
				entry["state"], entry["reason"] = "kept", reason
			}
		case a.Downloading:
			entry["state"], entry["progress"] = "downloading", a.Progress
		case e.Offloaded && !searching:
			entry["state"] = "offloaded"
		case !e.Aired:
			entry["state"] = "not_aired"
			if e.AirDate != "" {
				entry["air_date"] = e.AirDate
			}
		case searching:
			entry["state"] = "searching"
		case a.InWindow:
			entry["state"] = "waiting_space"
		default:
			entry["state"] = "not_in_window"
		}
		out = append(out, entry)
	}
	return out
}

// offloadReason is why an episode the watch rules let go is still on disk:
// "" when it goes (or is going) now.
func offloadReason(off Offloads, e Ep) string {
	switch {
	case off.Unavailable != "" && (off.Sync[e] || off.Goes(e)):
		return KeepUnavailable
	case off.Sync[e]:
		return KeepSync
	}
	return ""
}
