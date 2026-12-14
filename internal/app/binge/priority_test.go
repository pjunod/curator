package binge

import (
	"slices"
	"testing"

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
	if !slices.Contains(acq.prioritized, plan.ID) {
		t.Fatalf("a join moves the plan's grabs at once: %v", acq.prioritized)
	}
	c.reconcile(t, plan.ID)
	if !slices.Contains(acq.prioritized, 0) {
		t.Fatalf("the minute pass moves every plan's grabs: %v", acq.prioritized)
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
	acq.prioritized = nil
	if _, err := c.End(t.Context(), plan.ID); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(acq.prioritized, plan.ID) {
		t.Fatalf("an ended plan's grabs go back to ordinary priority: %v", acq.prioritized)
	}
}
