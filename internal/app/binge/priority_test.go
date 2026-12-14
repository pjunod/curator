package binge

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// §9: each active member's next episode is wanted at Runner priority 100,
// the rest of the window at 50; the targets follow the members as they
// watch, and the plan's grabs follow the targets on every pass.
func TestTargetsCarryTheRunnerPriorityTheWindowWants(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	item, _ := longShow(t, db)
	plan := c.approveWith(t, item, 10, Person{Issuer: issuer, UserID: "alex", Name: "alex"})
	if !woken(c) {
		t.Fatal("a join asks the priority worker for a pass at once")
	}
	if len(acq.prioritized) != 0 {
		t.Fatalf("no Runner priority work runs under the plan's lock: %v", acq.prioritized)
	}
	c.reconcile(t, plan.ID)
	if !woken(c) {
		t.Fatal("the minute pass asks the priority worker for a pass")
	}
	c.priorityPass(t.Context())
	if !slices.Equal(acq.prioritized, []int64{0}) {
		t.Fatalf("the worker's pass covers every plan: %v", acq.prioritized)
	}
	want := map[int]int{1: 100, 2: 50, 3: 50, 5: 100, 6: 50, 7: 50}
	check := func(want map[int]int) {
		t.Helper()
		ts := targetsOf(t, db, plan.ID)
		for e, p := range want {
			x, ok := ts[Ep{Season: 1, Episode: e}]
			if !ok || !x.Live() || x.Priority != p {
				t.Fatalf("E%d wants priority %d: %+v", e, p, x)
			}
		}
	}
	check(want)

	// sam watches E1: E2 is now sam's next and runs first.
	watch(t, c, item, "sam", 1, 1)
	c.reconcile(t, plan.ID)
	check(map[int]int{2: 100, 3: 50, 4: 50, 5: 100, 6: 50, 7: 50})
	if x := targetsOf(t, db, plan.ID)[Ep{Season: 1, Episode: 1}]; x.State != sqlite.BingeTargetReady && x.State != sqlite.BingeTargetRetired {
		t.Fatalf("E1 left the window: %+v", x)
	}

	// The worker asks for a grab at its target's priority.
	if err := c.ProcessTargets(t.Context()); err != nil {
		t.Fatal(err)
	}
	asked := map[int]int{}
	for _, a := range acq.asked {
		asked[a.Episode] = a.Priority
	}
	if asked[2] != 100 || asked[3] != 50 {
		t.Fatalf("grabs are asked for at their target's priority: %v", asked)
	}

	// Ending the plan resets its running grabs at once.
	woken(c)
	if _, err := c.End(t.Context(), plan.ID); err != nil {
		t.Fatal(err)
	}
	if !woken(c) {
		t.Fatal("ending a plan asks the priority worker to reset its grabs")
	}
}

// woken reports, and consumes, a pending priority worker wake-up.
func woken(c *clockSvc) bool {
	select {
	case <-c.pwake:
		return true
	default:
		return false
	}
}

// Review (MUST 1): a hanging Runner never delays a plan's events or the
// minute pass: the priority worker talks to Runner with no plan lock held.
func TestAHangingRunnerNeverDelaysThePlan(t *testing.T) {
	c, db := newService(t)
	acq := withAcquirer(c)
	acq.hang = make(chan struct{})
	defer close(acq.hang)
	item, _ := longShow(t, db)
	c.approveWith(t, item, 10)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go c.RunPriorities(ctx)
	c.prioritize()
	deadline := time.Now().Add(5 * time.Second)
	for {
		acq.mu.Lock()
		n := len(acq.prioritized)
		acq.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker never started its pass")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The worker is stuck in Runner; a watch event and the minute pass
	// still finish at once.
	done := make(chan struct{})
	go func() {
		defer close(done)
		watch(t, c, item, "sam", 1, 1)
		if err := c.TouchShow(t.Context(), item, Person{Issuer: issuer, UserID: "sam", Name: "sam"}); err != nil {
			t.Error(err)
		}
		if err := c.Reconcile(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("a hanging Runner stalled the plan's events")
	}
}

// The priority worker returns when its context ends, so a tracked shutdown
// (main.go's loops) waits for it and nothing writes after the database
// closes.
func TestThePriorityWorkerStopsWithItsContext(t *testing.T) {
	c, _ := newService(t)
	withAcquirer(c)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); c.RunPriorities(ctx) }()
	c.prioritize()
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the priority worker outlived its context")
	}
}
