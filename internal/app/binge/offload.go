package binge

import (
	"context"
	"errors"
	"fmt"

	"github.com/pjunod/monarr/internal/app/acquisition"
	"github.com/pjunod/monarr/internal/infra/logging"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// Offloading behind the trail (ADR 0033 §5). The reconcile pass asks the
// core which of the plan's files go (Plan.Offloads) and starts each as an
// ordinary episode-scope Offload through the acquisition service, the path
// the after-watching rule uses. It runs only for active, caught_up and
// complete plans, under the plan's lock.

// offloading reports the states in which a plan offloads behind its trail
// (§5, §7). Never pending or dormant: an empty member set must not read as
// "everyone has watched".
func offloading(state string) bool {
	return state == StateActive || state == StateCaughtUp || state == StateComplete
}

// holds reads the plan's non-member holds in the core's form.
func (s *Service) holds(ctx context.Context, planID int64) ([]Hold, error) {
	rows, err := s.db.BingeHolds(ctx, planID)
	if err != nil {
		return nil, err
	}
	out := make([]Hold, 0, len(rows))
	for _, h := range rows {
		out = append(out, Hold{Ref: h.Ref, Ep: Ep{Season: h.Season, Episode: h.Episode}, Finished: h.Finished, LastAt: h.LastAt})
	}
	return out, nil
}

// planFiles lists the show's files on disk in the core's form, each with
// whether it carries this plan's id.
func planFiles(ev evaluation) []PlanFile {
	eps := map[int64]Ep{}
	for _, sn := range ev.item.Seasons {
		if sn.Number < 1 {
			continue
		}
		for _, e := range sn.Episodes {
			eps[e.ID] = Ep{Season: sn.Number, Episode: e.EpisodeNumber}
		}
	}
	out := make([]PlanFile, 0, len(ev.item.Files))
	for _, f := range ev.item.Files {
		pf := PlanFile{ID: f.ID, Plan: ev.plan.ID != 0 && f.BingePlanID == ev.plan.ID}
		for _, id := range f.EpisodeIDs {
			pf.Episodes = append(pf.Episodes, eps[id]) // the zero Ep when not a regular episode
		}
		out = append(out, pf)
	}
	return out
}

// offloads reads the rest of what §5 needs — snapshots and files — and
// answers Plan.Offloads.
func (s *Service) offloads(ctx context.Context, ev evaluation, holds []Hold) (Offloads, error) {
	if ev.plan.MediaItemID == 0 {
		return Offloads{Sync: map[Ep]bool{}}, nil
	}
	snaps, err := s.Snapshots(ctx, ev.plan.ID)
	if err != nil {
		return Offloads{}, err
	}
	return ev.result.Offloads(planFiles(ev), holds, snaps), nil
}

// bingeOffload is one group as the acquisition service takes it.
func bingeOffload(ev evaluation, g OffloadGroup) acquisition.BingeOffload {
	ids := map[Ep]int64{}
	for _, sn := range ev.item.Seasons {
		for _, e := range sn.Episodes {
			ids[Ep{Season: sn.Number, Episode: e.EpisodeNumber}] = e.ID
		}
	}
	o := acquisition.BingeOffload{PlanID: ev.plan.ID, ItemID: ev.plan.MediaItemID, FileIDs: g.Files}
	for _, e := range g.Episodes {
		o.Episodes = append(o.Episodes, ids[e])
	}
	if len(o.Episodes) > 0 {
		o.EpisodeID = o.Episodes[0]
	}
	return o
}

func groupLabel(g OffloadGroup) string {
	if len(g.Episodes) == 0 {
		return ""
	}
	first, last := g.Episodes[0], g.Episodes[len(g.Episodes)-1]
	label := fmt.Sprintf("S%02dE%02d", first.Season, first.Episode)
	if last != first {
		label += fmt.Sprintf("-S%02dE%02d", last.Season, last.Episode)
	}
	return label
}

// offloadsSettled reports whether no plan offload is still due, which lets a
// complete plan end (§7): nothing is pending (Offloads.Pending), no offload
// the plan started is still open, and every group that could go now already
// has its Offload — finished, failed, or stopped by a person, which the plan
// does not start again.
func (s *Service) offloadsSettled(ctx context.Context, ev evaluation, off Offloads) (bool, error) {
	if off.Pending {
		return false, nil
	}
	open, err := s.db.OffloadsOpenByRequestPrefix(ctx, acquisition.BingeOffloadRequestPrefix(ev.plan.ID))
	if err != nil || open {
		return false, err
	}
	for _, g := range off.Groups {
		_, err := s.db.OffloadOperationByRequest(ctx, acquisition.BingeOffloadRequestID(bingeOffload(ev, g)))
		if errors.Is(err, sqlite.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

// offload starts the plan's offloads behind the trail. Before each, its
// episodes are recorded as acquired by the plan, so admission later brings
// them back for a member's backfill as plan-offloaded (§11). One group's
// failure is logged and never stops the others; the next pass tries again.
// Idempotent: a group whose Offload exists is not started again.
func (s *Service) offload(ctx context.Context, ev evaluation, off Offloads) error {
	if s.acq == nil || len(off.Groups) == 0 {
		return nil
	}
	for _, g := range off.Groups {
		o := bingeOffload(ev, g)
		if o.EpisodeID == 0 {
			continue
		}
		eps := make([][2]int, 0, len(g.Episodes))
		for _, e := range g.Episodes {
			eps = append(eps, [2]int{e.Season, e.Episode})
		}
		if err := s.db.MarkBingeAcquired(ctx, ev.plan.ID, ev.plan.MediaItemID, eps); err != nil {
			return err
		}
		res, err := s.acq.OffloadBingeEpisodes(ctx, o)
		switch {
		case err != nil:
			s.log.Info("binge: plan offload not started", "plan", ev.plan.ID, "episodes", groupLabel(g), "err", logging.SafeErr(err))
		case res.Started:
			s.log.Info("binge: offloading behind the trail", "plan", ev.plan.ID, "episodes", groupLabel(g))
		case res.Waiting != "":
			s.log.Debug("binge: plan offload waits", "plan", ev.plan.ID, "episodes", groupLabel(g), "why", logging.Safe(res.Waiting))
		}
	}
	return nil
}
