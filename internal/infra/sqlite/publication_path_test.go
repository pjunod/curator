package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// aliasedRoot is a completed root reached two ways: its resolved directory
// and a symlink to it (as /var is on macOS, or a linked downloads folder).
func aliasedRoot(t *testing.T) (real, alias string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real = filepath.Join(base, "real")
	alias = filepath.Join(base, "alias")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	return real, alias
}

// A publication recorded under one spelling of its directory is the same
// publication under the other: it keeps the spelling it was written with
// (other tables join on it), is found by either, and the claimed set a
// completed-root scan checks holds its resolved spelling too.
func TestPublicationPathIsOneIdentityAcrossAliases(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	real, alias := aliasedRoot(t)
	for _, name := range []string{"Show.S01E01", "Amélie (2001)"} {
		viaAlias, viaReal := filepath.Join(alias, name), filepath.Join(real, name)
		id, err := db.InsertPublication(ctx, PublicationWrite{Kind: "completed", Path: viaAlias, Cohort: "historical", Source: "none"})
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{viaAlias, viaReal, viaReal + "/"} {
			p, ok, err := db.PublicationByPath(ctx, path)
			if err != nil || !ok || p.ID != id {
				t.Fatalf("PublicationByPath(%s) = %d %v %v, want publication %d", path, p.ID, ok, err, id)
			}
			if p.Path != viaAlias {
				t.Fatalf("recorded path = %s, want the written %s", p.Path, viaAlias)
			}
		}
		claimed, err := db.ExistingPublicationPaths(ctx)
		if err != nil || !claimed[viaReal] || !claimed[viaAlias] {
			t.Fatalf("claimed paths = %v (%v), want %s in both spellings", claimed, err, name)
		}
	}
	// The same name in another directory is another publication.
	if _, ok, err := db.PublicationByPath(ctx, filepath.Join(filepath.Dir(real), "Show.S01E01")); err != nil || ok {
		t.Fatalf("a namesake elsewhere matched (%v)", err)
	}
	// The exact spelling wins over a resolved twin (a pair recorded before
	// writes found their twin).
	twin := insertRaw(t, db, filepath.Join(real, "Show.S01E01"), "imported")
	if p, _, _ := db.PublicationByPath(ctx, filepath.Join(real, "Show.S01E01")); p.ID != twin {
		t.Fatalf("exact spelling returned publication %d, want %d", p.ID, twin)
	}
}

// A publication directory that is itself a link is recorded as the link:
// only its ancestors are resolved, so the per-file cleanup never follows it
// to its target.
func TestPublicationPathKeepsALinkedDirectoryItself(t *testing.T) {
	real, alias := aliasedRoot(t)
	target := filepath.Join(real, "elsewhere")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(real, "Linked.Payload")); err != nil {
		t.Fatal(err)
	}
	if got, want := publicationPath(filepath.Join(alias, "Linked.Payload")), filepath.Join(real, "Linked.Payload"); got != want {
		t.Fatalf("publicationPath = %s, want %s", got, want)
	}
	if got, want := publicationPath(filepath.Join(alias, "Gone", "Payload")), filepath.Join(real, "Gone", "Payload"); got != want {
		t.Fatalf("missing directory = %s, want its resolved ancestor %s", got, want)
	}
	if got := publicationPath("relative/path"); got != "relative/path" {
		t.Fatalf("relative path = %s, want it untouched", got)
	}
}

// A write in one spelling of a directory already recorded in another is that
// row: an orphan is not recorded beside it, a second write returns it, a live
// twin is found before a removed one, and a row stored with a trailing
// separator is a twin too.
func TestPublicationWritesFindTheirTwin(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	real, alias := aliasedRoot(t)
	id, err := db.InsertPublication(ctx, PublicationWrite{Kind: "completed", Path: filepath.Join(real, "Old.Payload"), Cohort: "historical", Source: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if _, inserted, err := db.RecordOrphanPublication(ctx, PublicationWrite{Kind: "completed", Path: filepath.Join(alias, "Old.Payload")}, nil, "test"); err != nil || inserted {
		t.Fatalf("orphan in the alias spelling inserted=%v (%v), want the recorded twin", inserted, err)
	}
	if again, err := db.InsertPublication(ctx, PublicationWrite{Kind: "completed", Path: filepath.Join(alias, "Old.Payload"), Cohort: "historical", Source: "none"}); err != nil || again != id {
		t.Fatalf("insert in the alias spelling = %d (%v), want publication %d", again, err, id)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM publications`); n != 1 {
		t.Fatalf("publications = %d, want 1", n)
	}

	removed := insertRaw(t, db, filepath.Join(alias, "Twice"), "removed")
	live := insertRaw(t, db, filepath.Join(real, "Twice")+"/", "imported")
	if p, ok, err := db.PublicationByPath(ctx, filepath.Join(alias, "Twice")); err != nil || !ok || p.ID != removed {
		t.Fatalf("exact spelling = %d %v %v, want the exact row %d", p.ID, ok, err, removed)
	}
	other := filepath.Join(filepath.Dir(alias), "alias2")
	if err := os.Symlink(real, other); err != nil {
		t.Fatal(err)
	}
	if p, ok, err := db.PublicationByPath(ctx, filepath.Join(other, "Twice")); err != nil || !ok || p.ID != live {
		t.Fatalf("twin = %d %v %v, want the live row %d (stored with a trailing separator)", p.ID, ok, err, live)
	}
}

func insertRaw(t *testing.T, db *DB, path, state string) int64 {
	t.Helper()
	res, err := db.W.ExecContext(context.Background(), `INSERT INTO publications (kind, path, state, cohort, discovered_at, updated_at) VALUES ('completed', ?, ?, 'live', 1, 1)`, path, state)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func countRows(t *testing.T, db *DB, query string) int {
	t.Helper()
	var n int
	if err := db.R.QueryRowContext(context.Background(), query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
