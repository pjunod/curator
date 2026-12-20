package sqlite

import (
	"context"
	"testing"

	"github.com/pressly/goose/v3"
)

// Migration 0102: a plan the owner started with invitees becomes an open
// plan. The invitees, who never consented, go; so does a requester who was
// only invited. One who had accepted stays the requester and a member.
func TestOpenPlansMigrationConvertsInvitees(t *testing.T) {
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
	if err := goose.UpToContext(ctx, db.W, "migrations", 101); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO binge_plans (id, tmdb_id, state, waiting, issuer, requester_user_id, requester_name, created_at, updated_at)
		 VALUES (1, 10, 'dormant', 'invited', 'i', 'mia', 'Mia', 0, 0),
		        (2, 20, 'active', '', 'i', 'sam', 'Sam', 0, 0),
		        (3, 30, 'active', '', 'i', 'lee', 'Lee', 0, 0)`,
		`INSERT INTO binge_members (plan_id, issuer, user_id, state, joined_by, joined_at, updated_at)
		 VALUES (1, 'i', 'mia', 'invited', 'requester', 0, 0),
		        (2, 'i', 'sam', 'active', 'requester', 0, 0), (2, 'i', 'jo', 'invited', 'approved', 0, 0),
		        (3, 'i', 'lee', 'active', 'requester', 0, 0)`,
	} {
		if _, err := db.W.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for _, want := range []struct {
		id        int64
		open      bool
		waiting   string
		requester string
	}{{1, true, "join", ""}, {2, true, "", "sam"}, {3, false, "", "lee"}} {
		var open bool
		var waiting, requester string
		if err := db.R.QueryRowContext(ctx, `SELECT open_join, waiting, requester_user_id FROM binge_plans WHERE id = ?`, want.id).
			Scan(&open, &waiting, &requester); err != nil {
			t.Fatal(err)
		}
		if open != want.open || waiting != want.waiting || requester != want.requester {
			t.Fatalf("plan %d: open=%v waiting=%q requester=%q", want.id, open, waiting, requester)
		}
	}
	var invited int
	if err := db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM binge_members WHERE state = 'invited'`).Scan(&invited); err != nil || invited != 0 {
		t.Fatalf("invited members left: %d %v", invited, err)
	}
}
