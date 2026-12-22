package sqlite

import (
	"context"
	"testing"

	"github.com/pressly/goose/v3"
)

// Only the TVmaze rows of movies go: a series keeps its TVmaze status, failed
// or not, and a movie keeps its TMDB snapshot.
func TestMigration0104DropsMovieTVmazeStatus(t *testing.T) {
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
	if err = goose.UpToContext(ctx, db.W, "migrations", 103); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W.ExecContext(ctx, `
		INSERT INTO media_items (id,kind,title,sort_title,added_at,updated_at) VALUES
			(1,'movie','A','a',0,0), (2,'series','B','b',0,0);
		INSERT INTO media_identity_sources (media_item_id,source,fetched_at,last_error) VALUES
			(1,'tmdb',5,''), (1,'tvmaze',0,'remote unsupported_query'),
			(2,'tmdb',5,''), (2,'tvmaze',0,'remote not_found (HTTP 404)')`); err != nil {
		t.Fatal(err)
	}
	if err = goose.UpToContext(ctx, db.W, "migrations", 104); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := db.R.QueryRowContext(ctx, `SELECT group_concat(media_item_id || ':' || source, ' ')
		FROM (SELECT * FROM media_identity_sources ORDER BY media_item_id, source)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "1:tmdb 2:tmdb 2:tvmaze"; got != want {
		t.Errorf("remaining sources = %q, want %q", got, want)
	}
}
