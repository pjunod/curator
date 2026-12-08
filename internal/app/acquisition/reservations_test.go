package acquisition

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
)

// A caller whose deadline ran out on the way (a slow read on a loaded host)
// still gets a reservation nobody holds. Before, select chose at random
// between the expired context and the free lock, so an uncontended Offload
// was told its title was busy about half the time and waited for the next
// worker tick: the CI timeouts in the offload tests.
func TestFreeReservationIsTakenWhateverTheDeadline(t *testing.T) {
	var r acquisitionReservations
	w := domain.MovieWantable{Item: 7}
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	for i := 0; i < 200; i++ {
		release, err := r.acquire(expired, w)
		if err != nil {
			t.Fatalf("attempt %d: a free reservation was refused: %v", i, err)
		}
		release()
	}
}

// A held reservation is still bounded by the deadline.
func TestHeldReservationRespectsTheDeadline(t *testing.T) {
	var r acquisitionReservations
	w := domain.MovieWantable{Item: 7}
	release, err := r.acquire(context.Background(), w)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := r.acquire(ctx, w); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a held reservation was not bounded: %v", err)
	}
}
