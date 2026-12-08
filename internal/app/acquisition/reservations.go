package acquisition

import (
	"context"
	"fmt"
	"strings"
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
	// released, when set, hears every release by item, so an Offload that
	// found the item reserved is woken instead of waiting for a timer.
	released func(item int64)
}

// busy reports whether any copy of item is reserved right now.
func (r *acquisitionReservations) busy(item int64) bool {
	prefix := fmt.Sprintf("%d:c", item)
	r.mu.Lock()
	defer r.mu.Unlock()
	for key, lock := range r.locks {
		if strings.HasPrefix(key, prefix) && len(lock) == 0 {
			return true
		}
	}
	return false
}

func reservationKey(w domain.Wantable) string {
	return fmt.Sprintf("%d:c%d", w.MediaItemID(), domain.WantableCopy(w))
}

func (r *acquisitionReservations) acquire(ctx context.Context, w domain.Wantable) (func(), error) {
	lock, err := r.take(ctx, w)
	if err != nil {
		return nil, err
	}
	item := w.MediaItemID()
	return func() {
		lock <- struct{}{}
		r.notify(item)
	}, nil
}

// notify tells the release hook, if any, that item's reservations changed.
func (r *acquisitionReservations) notify(item int64) {
	if r.released != nil {
		r.released(item)
	}
}

// take holds w's reservation and returns its lock; putting a token back in
// the lock releases it. It does not notify: callers that release a
// reservation someone may be waiting for use acquire, or notify themselves.
func (r *acquisitionReservations) take(ctx context.Context, w domain.Wantable) (chan struct{}, error) {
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
		return lock, nil
	default:
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-lock:
		return lock, nil
	}
}
