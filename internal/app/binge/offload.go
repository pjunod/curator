package binge

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/pjunod/monarr/internal/app/acquisition"
	"github.com/pjunod/monarr/internal/infra/logging"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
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

// holds reads the plan's non-member holds that still hold (§5): finished
// and expired ones are dropped even before the pass prunes them.
func (s *Service) holds(ctx context.Context, planID int64) ([]Hold, error) {
	rows, err := s.db.BingeHolds(ctx, planID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := make([]Hold, 0, len(rows))
	for _, h := range rows {
		if h.Finished || !now.Before(h.LastAt.Add(HoldFor)) {
			continue
		}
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

// offloadState reads what §5 needs — holds, snapshots and files — and
// answers Plan.Offloads, with whether offloads can run at all.
func (s *Service) offloadState(ctx context.Context, ev evaluation) (Offloads, error) {
	off := Offloads{Sync: map[Ep]bool{}}
	if ev.plan.MediaItemID == 0 {
		return off, nil
	}
	holds, err := s.holds(ctx, ev.plan.ID)
	if err != nil {
		return off, err
	}
	snaps, err := s.Snapshots(ctx, ev.plan.ID)
	if err != nil {
		return off, err
	}
	off = ev.result.Offloads(planFiles(ev), holds, snaps)
	if s.acq != nil {
		if why, unavailable := s.acq.BingeOffloadUnavailable(ctx); unavailable {
			off.Unavailable = why
		}
	}
	return off, nil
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

// FeatureReader re-reads, now, what every Cinema told of imports supports
// and names those lacking a feature; known is false when any read failed
// (satisfied by *notify.Dispatcher).
type FeatureReader interface {
	LacksFeature(ctx context.Context, feature string) (lacking []string, known bool)
}

// SetCinemaFeatures wires the fresh feature read that alone may end a
// complete plan whose offloads are unavailable (§7).
func (s *Service) SetCinemaFeatures(f FeatureReader) { s.features = f }

// offloadsSettled reports whether no plan offload is still due, which lets a
// complete plan end (§7), and whether that is only because offloads are
// unavailable:
//
//   - when the stored features say an offload would make Cinema drop the
//     watch history, a complete plan asks Cinema again now (ADR 0028 §7),
//     from the minute pass only (probe), and not again for featureRetry
//     after a failed or unknown read;
//     only a read that succeeds and confirms it settles the plan, which
//     then ends with reason offload_unavailable and its files fall to the
//     show's own rules. A failed or unknown read, or a plan not yet
//     complete, keeps waiting;
//   - otherwise nothing may be pending (Offloads.Pending), no offload the
//     plan asked for may be open (a person's that joined it included), and
//     every group that could go now has an Offload that finished or that a
//     person stopped. A failed one, one waiting for review, or one the plan
//     cancelled is tried again, so it is not settled.
func (s *Service) offloadsSettled(ctx context.Context, ev evaluation, off Offloads, probe bool) (settled, unavailable bool, err error) {
	if off.Unavailable != "" {
		if !probe || ev.plan.State != StateComplete || s.features == nil || s.featureWaiting(ev.plan.ID) {
			return false, false, nil
		}
		lacking, known := s.features.LacksFeature(ctx, ports.FeatureOffload)
		if !known {
			s.waitFeatures(ev.plan.ID)
		}
		if !known || len(lacking) == 0 {
			return false, false, nil
		}
		return true, true, nil
	}
	settled, err = s.offloadsDone(ctx, ev, off)
	return settled, false, err
}

// featureRetry is how long a failed or unknown feature read is not
// repeated for a plan: it keeps waiting meanwhile.
const featureRetry = 10 * time.Minute

func (s *Service) featureWaiting(planID int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now().Before(s.featureWait[planID])
}

func (s *Service) waitFeatures(planID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.featureWait == nil {
		s.featureWait = map[int64]time.Time{}
	}
	s.featureWait[planID] = s.now().Add(featureRetry)
}

func (s *Service) offloadsDone(ctx context.Context, ev evaluation, off Offloads) (bool, error) {
	if off.Pending {
		return false, nil
	}
	open, err := s.db.OffloadsOpenRequestedAs(ctx, acquisition.BingeOffloadRequestPrefix(ev.plan.ID))
	if err != nil || open {
		return false, err
	}
	for _, g := range off.Groups {
		last, err := s.db.LatestOffloadRequestedAs(ctx, acquisition.BingeOffloadRequestID(bingeOffload(ev, g)))
		if errors.Is(err, sqlite.ErrNotFound) {
			return false, nil
		}
		if err != nil || !acquisition.BingeOffloadSettled(last) {
			return false, err
		}
	}
	return true, nil
}

// cancelStaleOffloads cancels the plan's queued offloads (that no person
// also asked for) whose group no longer goes now: a hold, a rewatch, an
// unwatched, a member back from a pause, a stale snapshot, a plan no longer
// active. Activation asks the plan again too; this keeps Storage honest
// between passes.
func (s *Service) cancelStaleOffloads(ctx context.Context, ev evaluation, off Offloads) {
	if s.acq == nil {
		return
	}
	queued, err := s.acq.QueuedBingeOffloads(ctx, ev.plan.ID)
	if err != nil {
		s.log.Warn("binge: could not read the plan's queued offloads", "plan", ev.plan.ID, "err", logging.SafeErr(err))
		return
	}
	if len(queued) == 0 {
		return
	}
	due := map[string]bool{}
	if off.Unavailable == "" {
		for _, g := range off.Groups {
			due[acquisition.BingeOffloadRequestID(bingeOffload(ev, g))] = true
		}
	}
	for _, op := range queued {
		if due[acquisition.BingeOffloadRequestBase(op.RequestID)] {
			continue
		}
		if _, err := s.acq.CancelBingeOffloads(ctx, op.RequestID, "its group no longer lets this episode go", false); err != nil {
			s.log.Warn("binge: could not cancel a stale plan offload", "plan", ev.plan.ID, "err", logging.SafeErr(err))
		}
	}
}

// offload starts the plan's offloads behind the trail. Before each, its
// episodes are recorded as acquired by the plan, so admission later brings
// them back for a member's backfill as plan-offloaded (§11). One group's
// failure is logged and never stops the others or the pass; the next pass
// tries again. Idempotent: a group whose Offload is open, finished or
// stopped by a person is not started again.
func (s *Service) offload(ctx context.Context, ev evaluation, off Offloads) {
	if s.acq == nil || len(off.Groups) == 0 {
		return
	}
	if off.Unavailable != "" {
		s.log.Debug("binge: plan offloads unavailable", "plan", ev.plan.ID, "why", logging.Safe(off.Unavailable))
		return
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
			s.log.Warn("binge: could not record a plan offload's episodes; not offloaded now", "plan", ev.plan.ID,
				"episodes", groupLabel(g), "err", logging.SafeErr(err))
			continue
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
}

// BingeOffloadDue is the plan's last word before one of its queued offloads
// deletes anything (acquisition.BingeOffloadGate): under the plan's lock,
// whether the plan is still offloading and that exact group still goes now.
// A plan busy in a pass answers acquisition.ErrBingePlanBusy, never waits:
// the asker holds the title.
func (s *Service) BingeOffloadDue(ctx context.Context, planID int64, requestID string) (bool, error) {
	unlock, ok := s.tryLock(planID)
	if !ok {
		return false, acquisition.ErrBingePlanBusy
	}
	defer unlock()
	plan, err := s.db.GetBingePlan(ctx, planID)
	if errors.Is(err, sqlite.ErrNotFound) {
		return false, nil
	}
	if err != nil || !offloading(plan.State) {
		return false, err
	}
	ev, err := s.evaluate(ctx, plan)
	if err != nil {
		return false, err
	}
	off, err := s.offloadState(ctx, ev)
	if err != nil || off.Unavailable != "" {
		return false, err
	}
	base := acquisition.BingeOffloadRequestBase(requestID)
	for _, g := range off.Groups {
		if acquisition.BingeOffloadRequestID(bingeOffload(ev, g)) == base {
			return true, nil
		}
	}
	return false, nil
}
