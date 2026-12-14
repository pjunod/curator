package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

// Migration 0098 (ADR 0033 phase 1): existing username rows survive as
// legacy rows with no identity, keep counting as watches, and the table takes
// identity events afterwards.
func TestMigration0098KeepsUsernameWatchesAsLegacyRows(t *testing.T) {
	ctx := context.Background()
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	goose.SetBaseFS(migrationsFS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpToContext(ctx, db.W, "migrations", 97); err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.W.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO media_items(id,kind,title,sort_title,added_at,updated_at) VALUES(1,'series','S','s',1,1)`)
	watched := time.Date(2026, 11, 2, 20, 0, 0, 0, time.UTC).UnixMilli()
	exec(`INSERT INTO plurx_watched(media_item_id,username,season,episode,watched_at,created_at) VALUES(1,'sam',1,2,?,?)`, watched, watched)

	if err := goose.UpToContext(ctx, db.W, "migrations", 98); err != nil {
		t.Fatal(err)
	}
	var issuer, userID, legacy, name string
	var at, unwatched int64
	if err := db.R.QueryRowContext(ctx, `SELECT issuer,user_id,legacy_username,username,watched_at,unwatched_at FROM plurx_watched`).
		Scan(&issuer, &userID, &legacy, &name, &at, &unwatched); err != nil {
		t.Fatal(err)
	}
	if issuer != "" || userID != "" || legacy != "sam" || name != "sam" || at != watched || unwatched != 0 {
		t.Fatalf("row = %q %q %q %q %d %d", issuer, userID, legacy, name, at, unwatched)
	}
	rows, err := db.ListPlurxWatched(ctx, 1, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Identified() || rows[0].Username != "sam" {
		t.Fatalf("watches = %+v", rows)
	}

	// The same person, now identified, is a separate row: legacy rows are
	// never merged into identities in storage.
	if _, err := db.ApplyPlurxWatchEvent(ctx, PlurxWatchEvent{
		Kind: WatchWatched, MediaItemID: 1, Issuer: "iss", UserID: "u-sam", Username: "sam",
		Season: 1, Episode: 2, At: time.UnixMilli(watched).Add(time.Hour), Seq: 1, Source: "playback",
	}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM plurx_watched`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("rows = %d, want 2", n)
	}
}

func TestPlurxWatchEventsKeepTheirOwnFacts(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	if _, err := db.W.ExecContext(ctx, `INSERT INTO media_items(id,kind,title,sort_title,added_at,updated_at) VALUES(7,'series','S','s',1,1)`); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	apply := func(kind string, seq int64, at time.Time) bool {
		t.Helper()
		ok, err := db.ApplyPlurxWatchEvent(ctx, PlurxWatchEvent{
			Kind: kind, MediaItemID: 7, Issuer: "iss", UserID: "u1", Username: "paul",
			Season: 1, Episode: 4, At: at, Seq: seq, Source: "mark",
		})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	counted := func() int {
		t.Helper()
		rows, err := db.ListPlurxWatched(ctx, 7, 10)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}

	if !apply(WatchWatched, 1, t0) || counted() != 1 {
		t.Fatal("watched did not count")
	}
	// A rewatch's started does not erase the watch (the old REPLACE row did).
	if !apply(WatchStarted, 2, t0.Add(24*time.Hour)) || counted() != 1 {
		t.Fatal("started erased the watch")
	}
	// A stale or duplicate seq is dropped, whatever it says.
	if apply(WatchUnwatched, 2, t0.Add(25*time.Hour)) || counted() != 1 {
		t.Fatal("a duplicate seq was applied")
	}
	if !apply(WatchUnwatched, 3, t0.Add(25*time.Hour)) || counted() != 0 {
		t.Fatal("unwatched did not stop the watch counting")
	}
	// A late watched from before the unwatched cannot undo it.
	if apply(WatchWatched, 2, t0.Add(26*time.Hour)) || counted() != 0 {
		t.Fatal("an out-of-order watched undid the unwatched")
	}
	if !apply(WatchWatched, 4, t0.Add(27*time.Hour)) || counted() != 1 {
		t.Fatal("watching again did not count")
	}
	rows, _ := db.ListPlurxWatched(ctx, 7, 10)
	if rows[0].Source != "mark" || !rows[0].WatchedAt.Equal(t0.Add(27*time.Hour)) || !rows[0].Identified() {
		t.Fatalf("row = %+v", rows[0])
	}
	if _, err := db.ApplyPlurxWatchEvent(ctx, PlurxWatchEvent{Kind: "paused", MediaItemID: 7}); err == nil {
		t.Fatal("an unknown kind was stored")
	}
}
