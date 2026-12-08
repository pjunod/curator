package acquisition

import (
	"context"
	"sync"
)

// offloadWaits records the titles a queued Offload could not start on
// because other work held them, so the release of that work starts it.
//
// Without it, an Offload that met a busy title was left for the Re-match
// worker's next tick (rematchDriveEvery, 30 s): a user's Offload sat on
// "Waiting for work on this title" long after the work was done, and in
// tests, where no worker ticks, it never started at all.
//
// Two kinds, because they are released by different things: the title's
// publication authority (import targets) and the per-copy acquisition
// reservations. An Offload waiting on one is woken only by that one, so its
// own release of the title after a failed attempt cannot wake it into the
// same failure.
//
// A wait is registered before the attempt it guards and dropped when the
// attempt succeeds, so a release between the two is never missed. A stale
// entry costs one extra attempt, which finds the Offload running or done.
type offloadWaits struct {
	mu      sync.Mutex
	title   map[int64]struct{}
	reserve map[int64]struct{}
}

func (w *offloadWaits) set(reserve bool) map[int64]struct{} {
	if reserve {
		if w.reserve == nil {
			w.reserve = map[int64]struct{}{}
		}
		return w.reserve
	}
	if w.title == nil {
		w.title = map[int64]struct{}{}
	}
	return w.title
}

func (w *offloadWaits) add(item int64, reserve bool) {
	w.mu.Lock()
	w.set(reserve)[item] = struct{}{}
	w.mu.Unlock()
}

func (w *offloadWaits) remove(item int64, reserve bool) {
	w.mu.Lock()
	delete(w.set(reserve), item)
	w.mu.Unlock()
}

func (w *offloadWaits) has(item int64, reserve bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, ok := w.set(reserve)[item]
	return ok
}

// take removes and returns the waits a release answers: item's, or all of
// them when the whole library's authority was released.
func (w *offloadWaits) take(item int64, all, reserve bool) []int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	set := w.set(reserve)
	var out []int64
	if all {
		for id := range set {
			out = append(out, id)
		}
		clear(set)
		return out
	}
	if _, ok := set[item]; ok {
		delete(set, item)
		out = append(out, item)
	}
	return out
}

// titleFreed starts the Offload waiting on what was just released. It runs
// on the releaser's goroutine, inside no lock, so it only hands off: the
// attempt itself takes the title again in its own goroutine.
func (s *Service) titleFreed(item int64, all, reserve bool) {
	items := s.offloadWaits.take(item, all, reserve)
	if len(items) == 0 {
		return
	}
	s.importWG.Add(1)
	go func() {
		defer s.importWG.Done()
		ctx := s.rematchBase()
		for _, id := range items {
			if ctx.Err() != nil {
				return
			}
			s.driveWaitingOffload(ctx, id, reserve)
		}
	}()
}

// offloadAttemptEnded closes the one gap registration leaves: the holder of
// a reservation let go while the failed attempt was still finishing, so its
// wake found the Offload running and only re-armed. Looking does not take
// the reservations, so it cannot wake anything by releasing them.
func (s *Service) offloadAttemptEnded(item int64) {
	if s.offloadWaits.has(item, true) && !s.reservations.busy(item) {
		s.titleFreed(item, false, true)
	}
}

func (s *Service) driveWaitingOffload(ctx context.Context, item int64, reserve bool) {
	head, err := s.db.HeadOffloadForItem(ctx, item)
	if err == nil && head == "" {
		return // nothing waits on this title any more
	}
	if err != nil {
		s.offloadWaits.add(item, reserve) // the next release tries again
		return
	}
	op, err := s.db.GetOffloadOperation(ctx, head)
	if err != nil {
		s.offloadWaits.add(item, reserve)
		return
	}
	if s.offloadRunning(op.ID) {
		// The attempt in flight met the release mid-way: keep the wait, and
		// let that attempt drop it if it gets through. Look again after
		// registering, because the attempt may have ended (and checked for
		// this wait) in between; whoever takes the wait drives it.
		s.offloadWaits.add(item, reserve)
		if s.offloadRunning(op.ID) || len(s.offloadWaits.take(item, false, reserve)) == 0 {
			return
		}
	}
	// A wake answers the attempt's deferral. If this try cannot launch it
	// (slots full, a drain), the Offload is then dispatched with the others
	// when a slot frees, rather than left for the tick.
	s.rematchMu.Lock()
	delete(s.offloadDeferred, op.ID)
	s.rematchMu.Unlock()
	s.tryDriveOffload(ctx, op, true)
}
