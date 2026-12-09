package sqlite

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pressly/goose/v3"
)

func storageSeries(t *testing.T, db *DB, tmdb int64) int64 {
	t.Helper()
	id, err := db.CreateMediaItem(context.Background(), domain.MediaItem{Kind: domain.KindSeries, Title: "Show", SortTitle: "show",
		IDs: domain.ExternalIDs{TMDB: tmdb}, Path: "/library/Show " + time.Now().String()})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestStoreSettingsRoundTripNullMeansAuto(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	root, err := db.AddRootFolder(ctx, t.TempDir(), domain.KindMixed)
	if err != nil {
		t.Fatal(err)
	}
	all, err := db.ListStoreSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := all[root.ID]; got.RootID != root.ID || got.DeviceID != "" || got.DeviceKind != "" || got.FreeFloorBytes != nil || got.ImportConcurrency != nil {
		t.Fatalf("a new root is all auto: %+v", got)
	}
	floor, conc := int64(5_000_000_000), 2
	if err := db.SetStoreSettings(ctx, StoreSettings{RootID: root.ID, DeviceID: "qnap:usb-20t", DeviceKind: "usb", FreeFloorBytes: &floor, ImportConcurrency: &conc}); err != nil {
		t.Fatal(err)
	}
	all, _ = db.ListStoreSettings(ctx)
	got := all[root.ID]
	if got.DeviceID != "qnap:usb-20t" || got.DeviceKind != "usb" || got.FreeFloorBytes == nil || *got.FreeFloorBytes != floor ||
		got.ImportConcurrency == nil || *got.ImportConcurrency != conc {
		t.Fatalf("settings not stored: %+v", got)
	}
	// A zero floor is a real setting ("no floor"), not auto.
	zero := int64(0)
	if err := db.SetStoreSettings(ctx, StoreSettings{RootID: root.ID, FreeFloorBytes: &zero}); err != nil {
		t.Fatal(err)
	}
	all, _ = db.ListStoreSettings(ctx)
	if got := all[root.ID]; got.FreeFloorBytes == nil || *got.FreeFloorBytes != 0 || got.ImportConcurrency != nil || got.DeviceID != "" {
		t.Fatalf("zero floor and null concurrency: %+v", got)
	}
	if err := db.SetStoreSettings(ctx, StoreSettings{RootID: root.ID + 1000}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown root: %v", err)
	}
	// The schema refuses what the service validates, as a second line.
	bad := 0
	for _, s := range []StoreSettings{
		{RootID: root.ID, DeviceKind: "floppy"},
		{RootID: root.ID, ImportConcurrency: &bad},
	} {
		if err := db.SetStoreSettings(ctx, s); err == nil {
			t.Errorf("schema accepted %+v", s)
		}
	}
}

func TestAfterWatchingRuleUpsertGetDeleteAndCascade(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	item := storageSeries(t, db, 1)

	if _, err := db.GetAfterWatchingRule(ctx, item); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no rule yet: %v", err)
	}
	if err := db.PutAfterWatchingRule(ctx, AfterWatchingRule{ItemID: item, Mode: "episodes", Keep: 3, Watchers: "chosen",
		ChosenUsers: []string{"alice", "bob"}, WaitDays: 2, AcknowledgedAt: 100}); err != nil {
		t.Fatal(err)
	}
	r, err := db.GetAfterWatchingRule(ctx, item)
	if err != nil {
		t.Fatal(err)
	}
	if r.Mode != "episodes" || r.Keep != 3 || r.Watchers != "chosen" || !slices.Equal(r.ChosenUsers, []string{"alice", "bob"}) ||
		r.WaitDays != 2 || r.AcknowledgedAt != 100 || r.CreatedAt == 0 || r.UpdatedAt == 0 {
		t.Fatalf("rule: %+v", r)
	}
	created := r.CreatedAt
	// Replacing keeps one row and its creation time.
	if err := db.PutAfterWatchingRule(ctx, AfterWatchingRule{ItemID: item, Mode: "seasons", Keep: 1, Watchers: "anyone", AcknowledgedAt: 200}); err != nil {
		t.Fatal(err)
	}
	r, _ = db.GetAfterWatchingRule(ctx, item)
	if r.Mode != "seasons" || r.Keep != 1 || r.Watchers != "anyone" || r.ChosenUsers == nil || len(r.ChosenUsers) != 0 ||
		r.AcknowledgedAt != 200 || r.CreatedAt != created {
		t.Fatalf("replaced rule: %+v", r)
	}
	rules, err := db.ListAfterWatchingRules(ctx)
	if err != nil || len(rules) != 1 || rules[0].ItemID != item {
		t.Fatalf("list: %+v %v", rules, err)
	}
	if err := db.PutAfterWatchingRule(ctx, AfterWatchingRule{ItemID: item + 1000, Mode: "episodes", Watchers: "anyone"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a rule for a missing title: %v", err)
	}
	if err := db.DeleteAfterWatchingRule(ctx, item); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetAfterWatchingRule(ctx, item); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted rule: %v", err)
	}
	if err := db.DeleteAfterWatchingRule(ctx, item); err != nil {
		t.Fatalf("deleting no rule is fine: %v", err)
	}

	// Deleting the title takes its rule and runs with it.
	if err := db.PutAfterWatchingRule(ctx, AfterWatchingRule{ItemID: item, Mode: "episodes", Keep: 0, Watchers: "anyone", AcknowledgedAt: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveAfterWatchingRun(ctx, AfterWatchingRun{ItemID: item, State: "waiting", Mode: "episodes"}); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteMediaItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetAfterWatchingRule(ctx, item); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rule survived its title: %v", err)
	}
	var runs int
	if err := db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM after_watching_runs WHERE media_item_id=?`, item).Scan(&runs); err != nil || runs != 0 {
		t.Fatalf("runs survived their title: %d %v", runs, err)
	}
}

func TestAfterWatchingRunsOpenSaveListDismiss(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	a, b := storageSeries(t, db, 1), storageSeries(t, db, 2)

	if _, err := db.OpenAfterWatchingRun(ctx, a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no open run: %v", err)
	}
	id, err := db.SaveAfterWatchingRun(ctx, AfterWatchingRun{ItemID: a, State: "waiting", Mode: "episodes", WaitDays: 3, Targets: 2, Detail: "busy"})
	if err != nil {
		t.Fatal(err)
	}
	open, err := db.OpenAfterWatchingRun(ctx, a)
	if err != nil || open.ID != id || open.State != "waiting" || open.Targets != 2 || open.Detail != "busy" || open.WaitDays != 3 || open.StartedAt == 0 {
		t.Fatalf("open run: %+v %v", open, err)
	}
	// Starting it closes it; an update keeps mode and wait.
	open.State, open.Detail, open.Targets = "started", "", 1
	if got, err := db.SaveAfterWatchingRun(ctx, open); err != nil || got != id {
		t.Fatalf("update: %d %v", got, err)
	}
	if _, err := db.OpenAfterWatchingRun(ctx, a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a started run is not open: %v", err)
	}
	review, err := db.SaveAfterWatchingRun(ctx, AfterWatchingRun{ItemID: b, State: "needs_review", Mode: "seasons"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := db.OpenAfterWatchingRun(ctx, b); err != nil || got.ID != review {
		t.Fatalf("needs_review is open: %+v %v", got, err)
	}

	list := func(item, since int64) []int64 {
		t.Helper()
		runs, err := db.ListAfterWatchingRuns(ctx, item, since)
		if err != nil {
			t.Fatal(err)
		}
		var out []int64
		for _, r := range runs {
			out = append(out, r.ID)
		}
		return out
	}
	if got := list(0, 0); !slices.Equal(got, []int64{review, id}) {
		t.Fatalf("every show, newest first: %v", got)
	}
	if got := list(a, 0); !slices.Equal(got, []int64{id}) {
		t.Fatalf("one show: %v", got)
	}
	if got := list(0, time.Now().Add(time.Hour).UnixMilli()); len(got) != 0 {
		t.Fatalf("since filters: %v", got)
	}
	if err := db.DismissAfterWatchingRun(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := db.DismissAfterWatchingRun(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dismissing twice: %v", err)
	}
	if err := db.DismissAfterWatchingRun(ctx, 99999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dismissing a missing run: %v", err)
	}
	if got := list(0, 0); !slices.Equal(got, []int64{review}) {
		t.Fatalf("dismissed runs are hidden: %v", got)
	}
	// A dismissed waiting run is no longer the open one.
	if err := db.DismissAfterWatchingRun(ctx, review); err != nil {
		t.Fatal(err)
	}
	if _, err := db.OpenAfterWatchingRun(ctx, b); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a dismissed run is not open: %v", err)
	}
}

func TestStorageOffloadsLeaveRunStartedOperationsToTheirRun(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	item := storageSeries(t, db, 1)
	run, err := db.SaveAfterWatchingRun(ctx, AfterWatchingRun{ItemID: item, State: "started", Mode: "episodes"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	old := now - 10*24*time.Hour.Milliseconds()
	insert := func(id, state string, updated, runID, dismissed int64) {
		t.Helper()
		if _, err := db.W.ExecContext(ctx, `INSERT INTO offload_operations(operation_id,request_id,fingerprint,state,media_item_id,scope,created_at,updated_at,after_watching_run_id,dismissed_at)
			VALUES(?,?,'fp',?,?,'episode',?,?,?,?)`, id, "req-"+id, state, item, updated, updated, runID, dismissed); err != nil {
			t.Fatal(err)
		}
	}
	insert("manual-recent", "complete", now-1000, 0, 0)
	insert("manual-open-old", "queued", old, 0, 0)
	insert("manual-old", "complete", old, 0, 0)
	insert("manual-dismissed", "complete", now, 0, now)
	insert("by-run", "deleting", now, run, 0)
	insert("by-run-done", "complete", now-500, run, 0)

	ops, err := db.StorageOffloads(ctx, now-24*time.Hour.Milliseconds())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, op := range ops {
		got = append(got, op.ID)
	}
	if !slices.Equal(got, []string{"manual-recent", "manual-open-old"}) {
		t.Fatalf("storage offloads = %v", got)
	}
	ops, err = db.OffloadsForRun(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	got = got[:0]
	for _, op := range ops {
		got = append(got, op.ID)
		if op.AfterWatchingRunID != run {
			t.Fatalf("run id not read back: %+v", op)
		}
	}
	if !slices.Equal(got, []string{"by-run", "by-run-done"}) {
		t.Fatalf("run offloads = %v", got)
	}
}

func TestPlurxUsernamesAndImportDestination(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	item := storageSeries(t, db, 1)
	for _, u := range []string{"bob", "", "alice", "bob"} {
		if err := db.RecordPlurxWatched(ctx, PlurxWatch{MediaItemID: item, Username: u, Season: 1, Episode: 1, WatchedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	users, err := db.PlurxUsernames(ctx)
	if err != nil || !slices.Equal(users, []string{"alice", "bob"}) {
		t.Fatalf("usernames = %q %v", users, err)
	}
	path, err := db.ImportDestination(ctx, item, 0)
	if err != nil || path == "" {
		t.Fatalf("title folder: %q %v", path, err)
	}
	if got, err := db.ImportDestination(ctx, item, 12345); err != nil || got != path {
		t.Fatalf("an unknown copy falls back to the title folder: %q %v", got, err)
	}
	if _, err := db.ImportDestination(ctx, item+1000, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing title: %v", err)
	}
}

// Migration 0096 goes down and up cleanly: the new columns and tables go
// and come back, and the rows they did not add stay.
func TestMigration0096DownAndUp(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	root, err := db.AddRootFolder(ctx, t.TempDir(), domain.KindMixed)
	if err != nil {
		t.Fatal(err)
	}
	item := storageSeries(t, db, 1)
	if err := db.PutAfterWatchingRule(ctx, AfterWatchingRule{ItemID: item, Mode: "episodes", Watchers: "anyone", AcknowledgedAt: 1}); err != nil {
		t.Fatal(err)
	}
	hasColumn := func(table, column string) bool {
		t.Helper()
		var n int
		if err := db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?`, table, column).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	hasTable := func(name string) bool {
		t.Helper()
		var n int
		if err := db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}

	if err := goose.DownToContext(ctx, db.W, "migrations", 94); err != nil {
		t.Fatal(err)
	}
	if hasColumn("root_folders", "device_id") || hasColumn("root_folders", "free_floor_bytes") || hasColumn("offload_operations", "after_watching_run_id") ||
		hasTable("after_watching_rules") || hasTable("after_watching_runs") {
		t.Fatal("down left 0096's schema behind")
	}
	var n int
	if err := db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM root_folders WHERE id=?`, root.ID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("down lost the root: %d %v", n, err)
	}
	if err := goose.UpToContext(ctx, db.W, "migrations", 96); err != nil {
		t.Fatal(err)
	}
	all, err := db.ListStoreSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := all[root.ID]; got.DeviceID != "" || got.FreeFloorBytes != nil || got.ImportConcurrency != nil {
		t.Fatalf("up again: the root is auto: %+v", got)
	}
	if _, err := db.GetAfterWatchingRule(ctx, item); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rules are recreated empty: %v", err)
	}
}

// An invalid rule is an invalid rule, not a missing show: only the foreign
// key failure reads as ErrNotFound.
func TestPutAfterWatchingRuleKeepsCheckFailures(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	item := storageSeries(t, db, 1)
	err := db.PutAfterWatchingRule(ctx, AfterWatchingRule{ItemID: item, Mode: "bogus", Watchers: "anyone"})
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("CHECK failure: %v", err)
	}
	if err := db.PutAfterWatchingRule(ctx, AfterWatchingRule{ItemID: item + 999, Mode: "episodes", Watchers: "anyone"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing show: %v", err)
	}
}
