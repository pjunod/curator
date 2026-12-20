package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
)

// Items that already hold external ratings are stamped somewhere in the
// past week, so the first refresh after the upgrade does not fetch them
// all; items without them stay 0 (never fetched, so due).
func TestMigration0103SpreadsExistingExternalRatings(t *testing.T) {
	ctx := context.Background()
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	goose.SetBaseFS(migrationsFS)
	goose.SetLogger(goose.NopLogger())
	if err = goose.SetDialect("sqlite3"); err != nil {
		t.Fatal(err)
	}
	if err = goose.UpToContext(ctx, db.W, "migrations", 102); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W.ExecContext(ctx, `INSERT INTO media_items (id,kind,title,sort_title,added_at,updated_at,ratings) VALUES
		(1,'movie','A','a',0,0,'[{"source":"tmdb","value":7,"scale":10},{"source":"imdb","value":7.5,"scale":10}]'),
		(2,'movie','B','b',0,0,'[{"source":"tmdb","value":7,"scale":10}]'),
		(3,'movie','C','c',0,0,'[]'),
		(4,'series','D','d',0,0,'[{"source":"rt","value":90,"scale":100}]')`); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-7*24*time.Hour - time.Minute).UnixMilli()
	if err = goose.UpToContext(ctx, db.W, "migrations", 103); err != nil {
		t.Fatal(err)
	}
	after := time.Now().Add(time.Minute).UnixMilli()
	rows, err := db.R.QueryContext(ctx, `SELECT id, ratings_fetched_at FROM media_items ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, at int64
		if err := rows.Scan(&id, &at); err != nil {
			t.Fatal(err)
		}
		external := id == 1 || id == 4
		if external && (at < before || at > after) {
			t.Errorf("item %d: ratings_fetched_at %d not within the past week", id, at)
		}
		if !external && at != 0 {
			t.Errorf("item %d has no external ratings but ratings_fetched_at = %d", id, at)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
