package acquisition

import (
	"context"
	"fmt"
	"sync"

	"github.com/pjunod/monarr/internal/domain"
)

// acquisitionReservations serializes unattended acquisition for one library
// item and copy inside this process. The deliberately conservative key makes
// an episode conflict with a season pack for the same copy while still
// allowing independent copies to make progress.
type acquisitionReservations struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
}

func reservationKey(w domain.Wantable) string {
	return fmt.Sprintf("%d:c%d", w.MediaItemID(), domain.WantableCopy(w))
}

func (r *acquisitionReservations) acquire(ctx context.Context, w domain.Wantable) (func(), error) {
	r.mu.Lock()
	if r.locks == nil {
		r.locks = map[string]chan struct{}{}
	}
	key := reservationKey(w)
	lock := r.locks[key]
	if lock == nil {
		lock = make(chan struct{}, 1)
		lock <- struct{}{}
		r.locks[key] = lock
	}
	r.mu.Unlock()

	// A free reservation is taken whatever the context says. select picks
	// at random among ready cases, so a caller whose deadline ran out on the
	// way here (a slow read on a loaded host) would otherwise be refused an
	// uncontended reservation half the time, and told the title was busy.
	select {
	case <-lock:
		return func() { lock <- struct{}{} }, nil
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-lock:
		return func() { lock <- struct{}{} }, nil
	}
}
