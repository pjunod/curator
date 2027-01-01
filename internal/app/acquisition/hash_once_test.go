package acquisition

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain/quality"
)

// A download's file is not read again before it is removed while it is still
// the object its import dealt with. The bytes are swapped under an unchanged
// inode, size and mtime, which only a read could notice: the file leaving
// proves there was none. With any of that moved, or with no record of it, the
// file is read and the wrong bytes are kept.
func TestPublicationCleanupReadsOnlyAFileThatMovedSinceItsImport(t *testing.T) {
	const body, swapped = "original manifest bytes", "ORIGINAL MANIFEST BYTES"
	for _, tc := range []struct {
		name            string
		touched, forget bool
		outcome         string
		removed         bool
	}{
		{name: "placed, unchanged", outcome: "placed", removed: true},
		{name: "refused, unchanged", outcome: "discarded", removed: true},
		{name: "modified since", outcome: "placed", touched: true},
		{name: "refused, modified since", outcome: "discarded", touched: true},
		{name: "recorded before identities were", outcome: "placed", forget: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupV2(t, nil)
			pub := f.importHeld("Test.Show.S01E01.job-404.runner-once", "once", map[string]string{epOne + ".mkv": body})
			_, files := f.publicationFiles(pub.Path)
			pf := files[epOne+".mkv"]
			if pf.SourceGeneration == "" {
				t.Fatal("the import recorded no identity for the file it took up")
			}
			if tc.outcome == "discarded" {
				pf.Outcome, pf.DiscardReason = "discarded", "rejected"
				if err := f.db.SetPublicationFileOutcome(f.ctx, pf); err != nil {
					t.Fatal(err)
				}
			}
			if tc.forget {
				if _, err := f.db.W.ExecContext(f.ctx, `UPDATE publication_files SET source_generation=''`); err != nil {
					t.Fatal(err)
				}
			}
			source := filepath.Join(pub.Path, pf.Path)
			before, err := os.Stat(source)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(source, []byte(swapped), 0o644); err != nil {
				t.Fatal(err)
			}
			at := before.ModTime()
			if tc.touched {
				at = at.Add(time.Minute)
			}
			if err := os.Chtimes(source, at, at); err != nil {
				t.Fatal(err)
			}
			f.sweep()
			p, files := f.publicationFiles(pub.Path)
			if gone := !exists(source); gone != tc.removed || files[pf.Path].RemovedAt.IsZero() == tc.removed {
				t.Fatalf("removed=%v, want %v: %s %q", gone, tc.removed, p.State, p.Error)
			}
			if !tc.removed && !strings.Contains(p.Error, "do not match the manifest digest") {
				t.Fatalf("kept without saying why: %q", p.Error)
			}
		})
	}
}

// Replacing a library file nobody has a digest for does not read it. The old
// file cannot be opened at all here, and the upgrade still goes through,
// leaving no stage or rollback link behind.
func TestAnUpgradeDoesNotReadTheFileItReplaces(t *testing.T) {
	svc, db, itemID := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	item, err := db.GetMediaItemFull(ctx, itemID)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(item.Path, "scanned.mkv")
	if err := os.WriteFile(dest, []byte("an old file the scan found"), 0o000); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "new.mkv")
	const payload = "the better copy"
	if err := os.WriteFile(src, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.commitPlacement(ctx, item, importScope{Attempt: "unread"}, src, dest, quality.Quality{}, nil, false); err != nil {
		t.Fatalf("the upgrade needed to read the file it replaces: %v", err)
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != payload {
		t.Fatalf("library holds %q (%v)", got, err)
	}
	if entries, err := os.ReadDir(item.Path); err != nil || len(entries) != 1 {
		t.Fatalf("left behind: %v (%v)", entries, err)
	}
	var state, previous string
	if err := db.R.QueryRowContext(ctx, `SELECT state, json_extract(data,'$.previous_sha256') FROM import_placements WHERE target=?`, dest).Scan(&state, &previous); err != nil ||
		state != "cleaned" || !strings.HasPrefix(previous, "unread:") {
		t.Fatalf("journal %s, prior %q (%v)", state, previous, err)
	}
}

// A prior file recorded unread is put back by what it is when the placement
// that set it aside is rolled back, and a stranger under its name is not.
func TestRollbackRestoresAPriorFileNobodyRead(t *testing.T) {
	for _, foreign := range []bool{false, true} {
		svc, db, itemID := setup(t, nil, &fakeClient{})
		ctx := context.Background()
		item, err := db.GetMediaItemFull(ctx, itemID)
		if err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(item.Path, "scanned.mkv")
		if err := os.WriteFile(dest, []byte("the old file"), 0o600); err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(t.TempDir(), "new.mkv")
		if err := os.WriteFile(src, []byte("the better copy"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := db.W.ExecContext(ctx, `CREATE TRIGGER refuse BEFORE UPDATE OF state ON import_placements
			WHEN NEW.state='committed' BEGIN SELECT RAISE(ABORT,'injected'); END`); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.commitPlacement(ctx, item, importScope{Attempt: "rollback"}, src, dest, quality.Quality{}, nil, false); err == nil {
			t.Fatal("the commit did not fail")
		}
		var id string
		if err := db.R.QueryRowContext(ctx, `SELECT id FROM import_placements WHERE target=?`, dest).Scan(&id); err != nil {
			t.Fatal(err)
		}
		p, err := db.GetPlacement(ctx, id)
		if err != nil || !strings.HasPrefix(p.PreviousSHA256, "unread:") {
			t.Fatalf("prior %q (%v)", p.PreviousSHA256, err)
		}
		if foreign {
			_ = os.Remove(p.Backup)
			if err := os.WriteFile(p.Backup, []byte("somebody else"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		err = svc.rollbackPlacement(ctx, p)
		got, _ := os.ReadFile(dest)
		if foreign && (err == nil || string(got) != "the better copy") {
			t.Fatalf("restored a file that is not the prior one: %q (%v)", got, err)
		}
		if !foreign && (err != nil || string(got) != "the old file") {
			t.Fatalf("the prior file is not back: %q (%v)", got, err)
		}
	}
}
