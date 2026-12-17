package sqlite

import (
	"context"
	"testing"
)

// Plan offloads (ADR 0033 §5) are found under their own request id and under
// aliases; one a person's request joined is never cancelled by the plan, but
// still counts as open.
func TestOffloadsRequestedAs(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	add := func(id, request, state string) {
		if _, err := db.W.ExecContext(ctx, `INSERT INTO offload_operations(operation_id,request_id,fingerprint,state,media_item_id,scope,created_at,updated_at)
 VALUES(?,?,?,?,1,'episode',0,0)`, id, request, id, state); err != nil {
			t.Fatal(err)
		}
	}
	alias := func(request, id string) {
		if _, err := db.W.ExecContext(ctx, `INSERT INTO offload_request_aliases(request_id,operation_id) VALUES(?,?)`, request, id); err != nil {
			t.Fatal(err)
		}
	}
	add("a", "binge:7:1:e1:x", "queued") // the plan's alone
	add("b", "binge:7:1:e2:y", "queued") // a person's request joined it
	alias("r-person", "b")
	add("c", "r-person-2", "deleting") // a person's, the plan's request joined it
	alias("binge:7:1:e3:z", "c")
	add("d", "binge:7:1:e4:w", "needs_review")
	add("e", "binge:8:1:e1:x", "queued") // another plan's

	if open, err := db.OffloadsOpenRequestedAs(ctx, "binge:7:"); err != nil || !open {
		t.Fatalf("open: %v %v", open, err)
	}
	if last, err := db.LatestOffloadRequestedAs(ctx, "binge:7:1:e3:z"); err != nil || last.ID != "c" {
		t.Fatalf("an alias finds the person's operation: %+v %v", last, err)
	}
	queued, err := db.QueuedOffloadsOnlyRequestedAs(ctx, "binge:7:", "binge:")
	if err != nil || len(queued) != 1 || queued[0].ID != "a" {
		t.Fatalf("queued, the plan's alone: %+v %v", queued, err)
	}
	if only, _ := db.OffloadOnlyRequestedAs(ctx, "b", "binge:7:1:e2:y", "binge:"); only {
		t.Fatal("a person joined b")
	}
	n, err := db.CancelOffloadsOnlyRequestedAs(ctx, "binge:7:", "binge:", "Binge plan: ended", true)
	if err != nil || n != 2 {
		t.Fatalf("cancels a and d only: %d %v", n, err)
	}
	for id, want := range map[string]string{"a": "cancelled", "b": "queued", "c": "deleting", "d": "cancelled", "e": "queued"} {
		op, err := db.GetOffloadOperation(ctx, id)
		if err != nil || op.State != want {
			t.Fatalf("%s: %s, want %s (%v)", id, op.State, want, err)
		}
	}
	if open, _ := db.OffloadsOpenRequestedAs(ctx, "binge:7:"); !open {
		t.Fatal("the person's operations still count as open for the plan")
	}
}
