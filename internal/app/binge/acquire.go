package binge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/pjunod/monarr/internal/app/acquisition"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/logging"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// Acquisition (ADR 0033 §6, §8). The reconcile pass turns the core's window
// into binge_targets, in admission order and within the budget, and keeps
// each target's state in step with the downloads and files of its episode.
// The target worker searches each due target through the acquisition
// service. Neither ever needs the owner: a failed grab is blocklisted and
// retried with backoff.

// Acquirer is the acquisition service as a plan uses it (satisfied by
// *acquisition.Service).
type Acquirer interface {
	AcquireBingeTarget(ctx context.Context, t acquisition.BingeTarget) (acquisition.BingeOutcome, error)
	CancelBingeDownloads(ctx context.Context, planID int64) error
	// ReconcileBingePriorities brings a plan's queued grabs (planID 0:
	// every plan's) to the Runner priority the plan wants (§9).
	ReconcileBingePriorities(ctx context.Context, planID int64) error
	StoreBelowFloor(ctx context.Context, rootID int64) bool
	InvalidateWanted()
	// Offloads behind the trail (offload.go).
	OffloadBingeEpisodes(ctx context.Context, o acquisition.BingeOffload) (acquisition.BingeOffloadOutcome, error)
	QueuedBingeOffloads(ctx context.Context, planID int64) ([]sqlite.OffloadOperation, error)
	CancelBingeOffloads(ctx context.Context, prefix, reason string, review bool) (int64, error)
	BingeOffloadUnavailable(ctx context.Context) (string, bool)
}

// SetAcquisition wires the acquisition service. Without it plans keep their
// targets but nothing is searched, cancelled or offloaded (tests).
func (s *Service) SetAcquisition(a Acquirer) { s.acq = a }

// SetAdmission wires the maintenance gate the target worker enters.
func (s *Service) SetAdmission(a ports.WorkAdmission) { s.admission = a }

// Waiting reasons acquisition decides (contract §4.8).
const (
	WaitingFloor          = "floor"
	WaitingPackOverBudget = "pack_over_budget"
	// WaitingLibraryBlocked: what the library holds at the destination
	// refused a plan grab's import, so another release would meet the same
	// verdict; the target searches again daily (libraryBlockedWait).
	WaitingLibraryBlocked = "library_blocked"
)

// Target worker pacing.
const (
	workerInterval = 30 * time.Second
	workerBatch    = 10
	// searchLease is how long a claimed target stays searching before a
	// crash lets it be searched again.
	searchLease = 5 * time.Minute
	searchTime  = 3 * time.Minute
	backoffBase = 5 * time.Minute
	backoffMax  = 6 * time.Hour
	// noIndexersWait is the retry when no indexer is enabled: not the
	// target's failure, so it costs no attempt.
	noIndexersWait = 15 * time.Minute
	// floorWait is the retry while the plan's store is below its floor: not
	// the target's failure, so it costs no attempt.
	floorWait = 15 * time.Minute
	// libraryBlockedWait is the retry after the library refused a plan
	// grab's import at the destination.
	libraryBlockedWait = 24 * time.Hour
)

// backoff is the wait after a target's attempts-th fruitless pass or failed
// grab: 5 minutes doubling to 6 hours.
func backoff(attempts int) time.Duration {
	d := backoffBase
	for i := 1; i < attempts && d < backoffMax; i++ {
		d *= 2
	}
	return min(d, backoffMax)
}

// facts is what acquisition reads about one plan's show.
type facts struct {
	eps       map[Ep]Episode
	epIDs     map[Ep]int64
	targets   map[Ep]sqlite.BingeTarget
	planDLs   []sqlite.BingePlanDownload
	others    []sqlite.Download // in-flight primary downloads of the show that are not this plan's
	planFiles map[int64]bool    // episode ids whose files carry the plan's id
	fileBytes int64
}

func (s *Service) facts(ctx context.Context, ev evaluation) (facts, error) {
	f := facts{eps: map[Ep]Episode{}, epIDs: map[Ep]int64{}, targets: map[Ep]sqlite.BingeTarget{}}
	for _, e := range ev.result.Episodes() {
		f.eps[e.Ep] = e
	}
	for _, sn := range ev.item.Seasons {
		for _, e := range sn.Episodes {
			f.epIDs[Ep{Season: sn.Number, Episode: e.EpisodeNumber}] = e.ID
		}
	}
	targets, err := s.db.BingeTargets(ctx, ev.plan.ID)
	if err != nil {
		return f, err
	}
	for _, t := range targets {
		f.targets[Ep{Season: t.Season, Episode: t.Episode}] = t
	}
	if f.planDLs, err = s.db.BingePlanDownloads(ctx, ev.plan.ID); err != nil {
		return f, err
	}
	mine := map[int64]bool{}
	for _, d := range f.planDLs {
		mine[d.ID] = true
	}
	active, err := s.db.ListDownloadReservations(ctx)
	if err != nil {
		return f, err
	}
	for _, d := range active {
		if d.MediaItemID == ev.plan.MediaItemID && d.CopyID == 0 && !mine[d.ID] && d.State != "failed" && !d.Superseded {
			f.others = append(f.others, d)
		}
	}
	if f.planFiles, err = s.db.BingePlanEpisodeFiles(ctx, ev.plan.ID, ev.plan.MediaItemID); err != nil {
		return f, err
	}
	f.fileBytes, err = s.db.BingePlanFileBytes(ctx, ev.plan.ID)
	return f, err
}

// planCover is the plan's in-flight grab covering an episode (its own, or a
// season pack), preferring the one the target already follows.
func (f facts) planCover(e Ep, prefer int64) *sqlite.BingePlanDownload {
	var found *sqlite.BingePlanDownload
	for i := range f.planDLs {
		d := &f.planDLs[i]
		if !d.InFlight || d.Season != e.Season || (d.Episode != 0 && d.Episode != e.Episode) {
			continue
		}
		if d.ID == prefer {
			return d
		}
		if found == nil {
			found = d
		}
	}
	return found
}

// otherCover is another in-flight grab of the show covering the episode: an
// owner's, or one from before the plan.
func (f facts) otherCover(itemID int64, e Ep) *sqlite.Download {
	id := f.epIDs[e]
	episode := fmt.Sprintf("episode:%d:%d:%d", itemID, e.Season, e.Episode)
	season := fmt.Sprintf("season:%d:%d", itemID, e.Season)
	for i := range f.others {
		d := &f.others[i]
		if slices.Contains(d.WantableIDs, episode) || slices.Contains(d.WantableIDs, season) ||
			(id != 0 && slices.Contains(d.ReservedEpisodes, id)) {
			return d
		}
	}
	return nil
}

// usage is §6's: the plan's files on disk plus the expected size of its
// grabs in flight (retired targets' grabs included).
func (f facts) usage(estimate int64) int64 {
	used := f.fileBytes
	for _, d := range f.planDLs {
		if !d.InFlight {
			continue
		}
		if d.Size > 0 {
			used += d.Size
		} else {
			used += estimate
		}
	}
	return used
}

// pending is the expected size of live targets no grab covers yet, except
// those `skip` names: admitted, so already promised to the budget.
func (f facts) pending(skip func(sqlite.BingeTarget) bool) int64 {
	var n int64
	for _, t := range f.targets {
		if t.Live() && t.DownloadID == 0 && t.State != sqlite.BingeTargetDownloading &&
			t.State != sqlite.BingeTargetImporting && (skip == nil || !skip(t)) {
			n += t.ExpectedBytes
		}
	}
	return n
}

// refresh brings one target in step with its episode's file and grabs.
func (s *Service) refresh(t sqlite.BingeTarget, f facts, itemID int64, now time.Time) sqlite.BingeTarget {
	e := Ep{Season: t.Season, Episode: t.Episode}
	ep := f.eps[e]
	if ep.Ready {
		if t.State != sqlite.BingeTargetReady {
			t.State, t.Attempts, t.Waiting, t.LastError, t.NextAt = sqlite.BingeTargetReady, 0, "", "", time.Time{}
		}
		t.Acquired = t.Acquired || f.planFiles[f.epIDs[e]]
		return t
	}
	if !t.Live() {
		// ready whose file has gone (offloaded or deleted), or retired: the
		// admission pass brings it back if the window still wants it.
		return t
	}
	if d := f.planCover(e, t.DownloadID); d != nil {
		t.State, t.DownloadID, t.DownloadGeneration, t.Waiting = sqlite.BingeTargetDownloading, d.ID, d.Generation, ""
		switch d.State {
		case "downloaded", "awaiting_import", "importing":
			t.State = sqlite.BingeTargetImporting
		}
		return t
	}
	if t.DownloadID != 0 {
		// Its grab is no longer in flight and the episode is not on disk: the
		// grab failed (blocklisted by the reducer when the release was at
		// fault), was removed, or imported without this episode. Retry with
		// backoff and the next candidate (§8).
		why := "the grab ended without this episode"
		for _, d := range f.planDLs {
			if d.ID == t.DownloadID && d.Error != "" {
				why = d.Error
			}
		}
		t.Attempts++
		t.State, t.NextAt, t.LastError, t.Waiting = sqlite.BingeTargetRetrying, now.Add(backoff(t.Attempts)), why, ""
		if acquisition.ImportLibraryBlocked(why) {
			// The library refused the import at the destination: any other
			// release meets the same verdict, so the target stops grabbing
			// and says why, and looks again daily.
			t.Waiting, t.NextAt = WaitingLibraryBlocked, now.Add(libraryBlockedWait)
		}
		t.DownloadID, t.DownloadGeneration = 0, ""
		return t
	}
	if f.otherCover(itemID, e) != nil {
		t.State = sqlite.BingeTargetDownloading
		return t
	}
	if t.State == sqlite.BingeTargetDownloading || t.State == sqlite.BingeTargetImporting {
		// Another grab covered it and is gone without the episode: search.
		t.State, t.NextAt = sqlite.BingeTargetWanted, now
	}
	return t
}

// blocklistFailedGrab blocklists the release of a plan grab that ended
// without its episode, when the release itself was at fault: the runner
// blamed it (as the reducer judges), or its import found nothing
// importable and the library did not block the destination. An indexer
// outage, a client failure, a file cut short or a person removing the download is retried
// without blocklisting anything. By indexer identity when it has one, else
// by title.
func (s *Service) blocklistFailedGrab(ctx context.Context, f facts, downloadID int64, why string) error {
	for _, d := range f.planDLs {
		if d.ID != downloadID {
			continue
		}
		if !d.BlamesRelease && (!acquisition.ImportFoundNothing(d.Error) || acquisition.ImportLibraryBlocked(d.Error)) {
			return nil
		}
		if !d.BlamesRelease && acquisition.ImportOnlyCutShort(d.Error) {
			return nil // tried again; a post that is short twice is refused
		}
		reason := "binge plan grab failed: " + why
		if d.SourceGUID != "" && d.SourceIndexerID != 0 {
			return s.db.AddReleaseIdentityBlocklist(ctx, d.MediaItemID, d.SourceIndexerID, d.SourceGUID, reason)
		}
		if d.Title != "" {
			if listed, err := s.db.IsBlocklisted(ctx, d.Title, d.Indexer); err != nil || listed {
				return err
			}
			return s.db.AddBlocklist(ctx, d.MediaItemID, d.Title, d.Indexer, reason)
		}
	}
	return nil
}

// admission is what one admission pass decided.
type admission struct {
	waiting    string
	waitingFor []string
	usage      int64
}

// admit is one admission pass (§3, §6, §8), under the plan's lock:
//
//   - every target is brought in step with its episode;
//   - targets the window no longer covers are retired, their grabs kept;
//   - when admitting, the window is admitted in the core's order: each
//     active member's next episode even at the budget (never at the store's
//     floor), then the rest while usage plus the expected size of the next
//     episode stays within the budget;
//   - an offloaded episode is admitted only if this plan acquired it, or the
//     owner's approval listed it.
//
// Not admitting (dormant, complete) retires every live target.
func (s *Service) admit(ctx context.Context, ev evaluation, admitting bool) (admission, error) {
	var out admission
	plan := ev.plan
	if plan.MediaItemID == 0 {
		return out, nil
	}
	f, err := s.facts(ctx, ev)
	if err != nil {
		return out, err
	}
	now := ev.in.Now
	changed := false
	write := func(t sqlite.BingeTarget) error {
		ok, err := s.db.UpdateBingeTarget(ctx, t)
		if err != nil {
			return err
		}
		if ok {
			changed = true
			t.Revision++
		}
		// A write that lost to the worker is refreshed on the next pass.
		f.targets[Ep{Season: t.Season, Episode: t.Episode}] = t
		return nil
	}
	window := map[Ep]bool{}
	if admitting {
		for _, e := range ev.result.Window {
			window[e] = true
		}
	}
	for e, t := range f.targets {
		next := s.refresh(t, f, plan.MediaItemID, now)
		if t.DownloadID != 0 && next.DownloadID == 0 && next.State == sqlite.BingeTargetRetrying && next.Waiting != WaitingLibraryBlocked {
			// The grab failed or imported nothing for this episode: its
			// release is blocklisted for the show, so the next pass takes
			// another instead of grabbing it again every backoff (§8).
			if err := s.blocklistFailedGrab(ctx, f, t.DownloadID, next.LastError); err != nil {
				return out, err
			}
		}
		if next.Live() && !window[e] {
			// The window moved past it (§3): retired, not cancelled. A grab in
			// flight keeps going and counts toward the budget.
			next.State, next.Waiting = sqlite.BingeTargetRetired, ""
		}
		if next != t {
			if err := write(next); err != nil {
				return out, err
			}
		}
	}
	estimate := s.episodeEstimate(ctx, plan)
	out.usage = f.usage(estimate)
	if admitting {
		if err := s.admitWindow(ctx, ev, f, estimate, &out, &changed); err != nil {
			return out, err
		}
	}
	if changed {
		s.targetsChanged()
	}
	return out, nil
}

// admitWindow admits the window's missing episodes and decides the waiting
// reason. Two passes (§6, decided during build): first every MustAdmit
// episode — the next episode of each member the trail waits for — even over
// the budget, wherever it falls in the window, so a lead's lookahead that
// filled the budget can never keep the trail from moving; then the window
// in admission order while it fits, stopping at the first episode that does
// not. At the store's floor neither pass admits anything. Afterwards every
// live target's release cap is brought up to date.
func (s *Service) admitWindow(ctx context.Context, ev evaluation, f facts, estimate int64, out *admission, changed *bool) error {
	plan := ev.plan
	reacquire, err := s.db.BingeReacquire(ctx, plan.ID)
	if err != nil {
		return err
	}
	root := firstNonZero(plan.RootFolderID, ev.item.RootFolderID)
	floor := s.acq != nil && root != 0 && s.acq.StoreBelowFloor(ctx, root)
	running := out.usage + f.pending(nil)
	// admissible reports whether e still needs admitting.
	admissible := func(e Ep) bool {
		ep := f.eps[e]
		t, known := f.targets[e]
		if ep.Ready || (known && t.Live()) {
			return false
		}
		// An offloaded episode the plan did not acquire is the owner's: only
		// one the approval listed is re-acquired (§6, §11).
		return !ep.Offloaded || (known && t.Acquired) || reacquire[[2]int{e.Season, e.Episode}]
	}
	add := func(e Ep) error {
		target := sqlite.BingeTarget{PlanID: plan.ID, MediaItemID: plan.MediaItemID, Season: e.Season, Episode: e.Episode,
			NextAt: ev.in.Now, ExpectedBytes: estimate, MaxBytes: episodeCap(plan.BudgetBytes, running, estimate),
			Priority: ev.result.Priority(e)}
		added, err := s.db.AddBingeTarget(ctx, target)
		if err != nil {
			return err
		}
		if added {
			*changed = true
			running += estimate
			target.State = sqlite.BingeTargetWanted
			f.targets[e] = target
		}
		return nil
	}
	blocked := ""
	if floor {
		for _, e := range ev.result.Window {
			if admissible(e) {
				blocked = WaitingFloor
				break
			}
		}
	} else {
		for _, e := range ev.result.MustAdmit() {
			if admissible(e) {
				if err := add(e); err != nil {
					return err
				}
			}
		}
		for _, e := range ev.result.Window {
			if !admissible(e) {
				continue
			}
			if plan.BudgetBytes > 0 && running+estimate > plan.BudgetBytes {
				blocked = WaitingSpace
				break
			}
			if err := add(e); err != nil {
				return err
			}
		}
	}
	if err := s.refreshCaps(ctx, plan, out.usage); err != nil {
		return err
	}
	if err := s.refreshPriorities(ctx, ev); err != nil {
		return err
	}
	switch blocked {
	case WaitingFloor:
		out.waiting = WaitingFloor
	case WaitingSpace:
		out.waiting, out.waitingFor = ev.result.Waiting(Usage{Budget: plan.BudgetBytes, Used: running, Next: estimate})
		if out.waiting == WaitingNone {
			out.waiting = WaitingSpace
		}
	default:
		// What a due target found when it last searched.
		for _, reason := range []string{WaitingFloor, WaitingLibraryBlocked, WaitingPackOverBudget} {
			for _, t := range f.targets {
				if t.Live() && t.Waiting == reason && out.waiting == WaitingNone {
					out.waiting = reason
				}
			}
		}
	}
	return nil
}

// episodeCap is the largest exact-episode release a target may grab (§6,
// review decision): the budget's room left after everything else the plan
// holds or has promised, or twice the episode's expected size when that is
// larger, so an episode admitted over the budget (one the trail waits for)
// can still be grabbed at a normal size, never at any size. -1: no cap (no
// budget, or nothing known to size it by).
func episodeCap(budget, others, expected int64) int64 {
	if budget <= 0 {
		return -1
	}
	room := budget - others
	if expected > 0 {
		return max(room, 2*expected)
	}
	if room > 0 {
		return room
	}
	return -1
}

// refreshCaps brings each live target's release cap up to date with the
// plan's usage and the targets it has promised.
func (s *Service) refreshCaps(ctx context.Context, plan domain.BingePlan, usage int64) error {
	targets, err := s.db.BingeTargets(ctx, plan.ID)
	if err != nil {
		return err
	}
	var pending int64
	for _, t := range targets {
		if t.Live() && t.DownloadID == 0 && t.State != sqlite.BingeTargetDownloading && t.State != sqlite.BingeTargetImporting {
			pending += t.ExpectedBytes
		}
	}
	for _, t := range targets {
		// A target the worker has claimed is left alone: bumping its
		// revision would make the worker's result write lose. Its cap is
		// brought up to date on the next pass.
		if !t.Live() || t.DownloadID != 0 || t.State == sqlite.BingeTargetSearching {
			continue
		}
		own := t.ExpectedBytes
		if t.State == sqlite.BingeTargetDownloading || t.State == sqlite.BingeTargetImporting {
			own = 0
		}
		limit := episodeCap(plan.BudgetBytes, usage+pending-own, t.ExpectedBytes)
		if limit == t.MaxBytes {
			continue
		}
		t.MaxBytes = limit
		if _, err := s.db.UpdateBingeTarget(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

// refreshPriorities brings each live target's Runner priority up to date
// with the members' next episodes (§9). Only window episodes have live
// targets while the plan admits.
func (s *Service) refreshPriorities(ctx context.Context, ev evaluation) error {
	for _, e := range ev.result.Window {
		if _, err := s.db.SetBingeTargetPriority(ctx, ev.plan.ID, e.Season, e.Episode, ev.result.Priority(e)); err != nil {
			return err
		}
	}
	return nil
}

// prioritize asks the priority worker for a pass (§9). It never talks to
// Runner itself: callers hold a plan lock, and a slow or unreachable Runner
// must never stall a plan's events or the minute pass.
func (s *Service) prioritize() {
	select {
	case s.pwake <- struct{}{}:
	default:
	}
}

// priorityInterval is the priority worker's own tick, beside the minute
// pass's wake-ups.
const priorityInterval = time.Minute

// RunPriorities is the priority worker: on each wake-up and every minute it
// brings every plan's queued grabs (ended plans' included) to the Runner
// priority their plan wants, holding no plan lock, on the worker's own
// context, never a request's. A failure is logged and retried on the next
// pass; it never blocks a plan.
func (s *Service) RunPriorities(ctx context.Context) {
	tick := time.NewTicker(priorityInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.pwake:
		}
		s.priorityPass(ctx)
	}
}

// priorityPass is one pass of the priority worker.
func (s *Service) priorityPass(ctx context.Context) {
	if s.acq == nil {
		return
	}
	if err := s.acq.ReconcileBingePriorities(ctx, 0); err != nil && ctx.Err() == nil {
		s.log.Warn("binge: could not bring every plan grab to its Runner priority", "err", logging.SafeErr(err))
	}
}

// targetsChanged tells acquisition that what binge-mode shows want changed,
// and wakes the target worker for new targets.
func (s *Service) targetsChanged() {
	if s.acq != nil {
		s.acq.InvalidateWanted()
	}
	s.Wake()
}

// planUsage is the bytes of the plan's files on disk plus its grabs in
// flight (§6).
func (s *Service) planUsage(ctx context.Context, ev evaluation) (int64, error) {
	if ev.plan.MediaItemID == 0 {
		return 0, nil
	}
	f, err := s.facts(ctx, ev)
	if err != nil {
		return 0, err
	}
	return f.usage(s.episodeEstimate(ctx, ev.plan)), nil
}

// onEnded is the acquisition half of a plan's end (§7): its grabs not yet
// downloaded and its offloads not yet started or waiting for review are
// cancelled (one already deleting finishes, one a person also asked for is
// left alone), every target not on disk is retired, the plan id
// is cleared from its files, which become ordinary library files under the
// show's own after-watching rule, and its grabs still running go back to
// the show's ordinary Runner priority (§9). The caller holds the plan's
// lock.
func (s *Service) onEnded(ctx context.Context, plan domain.BingePlan) {
	if s.acq != nil {
		if err := s.acq.CancelBingeDownloads(ctx, plan.ID); err != nil {
			s.log.Warn("binge: could not cancel every grab of an ended plan", "plan", plan.ID, "err", logging.SafeErr(err))
		}
		if _, err := s.acq.CancelBingeOffloads(ctx, acquisition.BingeOffloadRequestPrefix(plan.ID), "the plan ended", true); err != nil {
			s.log.Warn("binge: could not stop an ended plan's queued offloads", "plan", plan.ID, "err", logging.SafeErr(err))
		}
	}
	cleared, err := s.db.EndBingeAcquisition(ctx, plan.ID)
	if err != nil {
		s.log.Warn("binge: could not release an ended plan's targets and files", "plan", plan.ID, "err", logging.SafeErr(err))
	}
	// Its grabs still running (already downloaded, or still wanted by the
	// show) go back to the show's ordinary priority: with every target
	// retired, none is the plan's to order any more (§9). The priority
	// worker does it, outside the plan's lock, and retries a reset that
	// fails.
	s.prioritize()
	if cleared > 0 {
		s.log.Info("binge: ended plan's files are ordinary library files", "plan", plan.ID, "files", cleared)
	}
	if s.acq != nil {
		s.acq.InvalidateWanted()
	}
}

// listOwnerOffloaded records, for the owner's approval, the episodes the
// owner offloaded that fall inside an active member's window (§6, §11):
// approving, or approving a join, re-acquires them. (Opening a plan
// freezes the show's whole offloaded list instead; freezeOffloaded.)
// Episodes the plan acquired itself need no listing. The caller holds the
// plan's lock.
func (s *Service) listOwnerOffloaded(ctx context.Context, plan domain.BingePlan) error {
	eps, err := s.ownerOffloadedInWindow(ctx, plan)
	if err != nil || len(eps) == 0 {
		return err
	}
	list := make([][2]int, 0, len(eps))
	for _, e := range eps {
		list = append(list, [2]int{e.Season, e.Episode})
	}
	return s.db.AddBingeReacquire(ctx, plan.ID, list)
}

// ownerOffloadedInWindow is what listOwnerOffloaded lists: the offloaded
// episodes inside the window of the plan's active members that
// the plan has not acquired itself, in window order. The approval preview
// shows the same list before the owner commits.
func (s *Service) ownerOffloadedInWindow(ctx context.Context, plan domain.BingePlan) ([]Ep, error) {
	if plan.MediaItemID == 0 {
		return nil, nil
	}
	ev, err := s.evaluate(ctx, plan)
	if err != nil {
		return nil, err
	}
	res := Compute(ev.in)
	targets, err := s.db.BingeTargets(ctx, plan.ID)
	if err != nil {
		return nil, err
	}
	acquired := map[Ep]bool{}
	for _, t := range targets {
		acquired[Ep{Season: t.Season, Episode: t.Episode}] = t.Acquired
	}
	eps := map[Ep]Episode{}
	for _, e := range res.Episodes() {
		eps[e.Ep] = e
	}
	var list []Ep
	for _, e := range res.Window {
		if eps[e].Offloaded && !acquired[e] {
			list = append(list, e)
		}
	}
	return list, nil
}

// Wake asks the target worker to look for due targets now.
func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run is the target worker: every 30 s and on Wake it searches the due
// targets of admitting plans. The priority worker is RunPriorities, started
// beside it by the caller so shutdown waits for both.
func (s *Service) Run(ctx context.Context) {
	tick := time.NewTicker(workerInterval)
	defer tick.Stop()
	s.Wake()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.wake:
		}
		if err := s.ProcessTargets(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("binge: target worker could not finish a pass", "err", logging.SafeErr(err))
		}
	}
}

// ProcessTargets searches up to a batch of due targets, soonest first. One
// target's failure never stops the others.
func (s *Service) ProcessTargets(ctx context.Context) error {
	if s.acq == nil {
		return nil
	}
	due, err := s.db.DueBingeTargets(ctx, s.now(), workerBatch)
	if err != nil {
		return err
	}
	var errs []error
	for _, t := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		work, release, err := ports.TryWork(ctx, s.admission, "binge target")
		if err != nil {
			return err
		}
		err = s.processTarget(work, t)
		release()
		if err != nil {
			errs = append(errs, fmt.Errorf("target %d: %w", t.ID, err))
		}
	}
	return errors.Join(errs...)
}

// processTarget claims one due target, searches it and records the result.
// A grab moves the target to downloading in the grab's own transaction, so
// the result written here applies only when nothing was grabbed.
func (s *Service) processTarget(ctx context.Context, t sqlite.BingeTarget) error {
	claimed, ok, err := s.db.ClaimBingeTarget(ctx, t, s.now().Add(searchLease))
	if err != nil || !ok {
		return err
	}
	plan, err := s.db.GetBingePlan(ctx, claimed.PlanID)
	if err != nil {
		return err
	}
	req := acquisition.BingeTarget{ID: claimed.ID, PlanID: claimed.PlanID, MediaItemID: claimed.MediaItemID,
		Season: claimed.Season, Episode: claimed.Episode, AllowPack: claimed.EpisodeSearched, MaxBytes: claimed.MaxBytes,
		Priority: claimed.Priority}
	if req.AllowPack {
		if req.PackBudget, err = s.packRoom(ctx, plan, claimed); err != nil {
			return err
		}
	}
	job, cancel := context.WithTimeout(ctx, searchTime)
	out, acqErr := s.acq.AcquireBingeTarget(job, req)
	cancel()
	now := s.now()
	next := claimed
	next.State = sqlite.BingeTargetWanted
	if t.State == sqlite.BingeTargetRetrying {
		next.State = sqlite.BingeTargetRetrying
	}
	// A waiting reason describes only the latest search's finding.
	next.Waiting = ""
	switch {
	case out.DownloadID != 0:
		// Grabbed: the grab already moved the target, so this write loses.
		next.NextAt = now.Add(time.Minute)
	case out.Covered:
		// Covered by work already on disk or in flight: the next reconcile
		// follows it. Covered again and again (a grab that never shows up
		// as this plan's or another's in-flight work) backs off like a
		// fruitless search instead of asking every minute.
		next.Attempts++
		next.NextAt, next.LastError = now.Add(backoff(next.Attempts)), "already on disk or in flight"
	case out.Floor:
		// The plan's store is below its free-space floor: wait without
		// spending an attempt (ADR 0032 §2).
		next.NextAt, next.LastError, next.Waiting = now.Add(floorWait), out.Reason, WaitingFloor
	case out.Busy:
		next.NextAt = now.Add(backoffBase)
		next.LastError = out.Reason
	case errors.Is(acqErr, acquisition.ErrNoIndexers):
		next.NextAt, next.LastError = now.Add(noIndexersWait), "no indexer is enabled"
	case acqErr != nil:
		next.Attempts++
		next.NextAt, next.LastError = now.Add(backoff(next.Attempts)), acqErr.Error()
	default:
		next.Attempts++
		next.NextAt, next.LastError = now.Add(backoff(next.Attempts)), out.Reason
		if !next.EpisodeSearched && out.FullPass && !out.EpisodeFound {
			// The first full pass found no episode release: a season pack may
			// now be admitted if it fits (§8). Try it at once.
			next.EpisodeSearched, next.NextAt = true, now
		}
		if out.PackOverBudget {
			next.Waiting = WaitingPackOverBudget
		}
	}
	if _, err := s.db.UpdateBingeTarget(ctx, next); err != nil {
		return err
	}
	if acqErr != nil && !errors.Is(acqErr, acquisition.ErrNoIndexers) {
		s.log.Info("binge: target search failed; retrying with backoff", "plan", claimed.PlanID,
			"season", logging.SafeInt(int64(claimed.Season)), "episode", logging.SafeInt(int64(claimed.Episode)), "err", logging.SafeErr(acqErr))
	}
	return nil
}

// packRoom is what a season pack for the target may use: the budget less
// the plan's usage and the expected size of its other live targets outside
// that season (a pack covers its own season). Negative: no budget.
func (s *Service) packRoom(ctx context.Context, plan domain.BingePlan, t sqlite.BingeTarget) (int64, error) {
	if plan.BudgetBytes <= 0 {
		return -1, nil
	}
	ev, err := s.evaluate(ctx, plan)
	if err != nil {
		return 0, err
	}
	f, err := s.facts(ctx, ev)
	if err != nil {
		return 0, err
	}
	used := f.usage(s.episodeEstimate(ctx, plan)) + f.pending(func(o sqlite.BingeTarget) bool { return o.Season == t.Season })
	return max(plan.BudgetBytes-used, 0), nil
}
