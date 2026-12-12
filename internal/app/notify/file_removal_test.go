package notify

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/adapters/notify/cinematest"
	"github.com/pjunod/monarr/internal/app/acquisition"
	"github.com/pjunod/monarr/internal/app/library"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/bus"
)

func TestFileRemovalReconcilesCinemaAndPreservesSurvivingCopy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		survivor   string
		additional bool
	}{
		{name: "last file"},
		{name: "unindexed sibling", survivor: "Miss Meadows/survivor.mkv"},
		{name: "separately kept version", survivor: "Miss Meadows (manual copy)/survivor.mkv", additional: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newOutboxEnv(t)
			e.cinema.Set(func(c *cinematest.Cinema) { c.RemovedPaths = true })
			b := bus.New(nil)
			t.Cleanup(b.Close)
			acq := acquisition.New(e.db, b, nil, nil, nil)
			lib := library.New(e.db, nil, b, nil)
			acq.SetItemRescan(lib.ReconcileItemFiles)

			original := e.place("Miss Meadows/original.mkv", "original")
			root, err := lib.AddRootFolder(e.ctx, e.root, domain.RootKindOf(domain.KindMovie))
			if err != nil {
				t.Fatal(err)
			}
			itemID, err := e.db.CreateMediaItem(e.ctx, domain.MediaItem{
				Kind: domain.KindMovie, Title: "Miss Meadows", Path: filepath.Dir(original), RootFolderID: root.ID, Monitored: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			fileID, err := e.db.UpsertFile(e.ctx, itemID, 0, original, 8)
			if err != nil {
				t.Fatal(err)
			}
			var survivor string
			if tc.survivor != "" {
				survivor = e.place(tc.survivor, "survivor")
			}
			var copyID int64
			if tc.additional {
				copyID, err = e.db.AddMediaCopy(e.ctx, domain.MediaCopy{
					MediaItemID: itemID, Path: filepath.Dir(survivor), RootFolderID: root.ID, QualityProfileID: 1,
				})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := e.db.UpsertFile(e.ctx, itemID, copyID, survivor, 8); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := acq.Wanted(e.ctx); err != nil {
				t.Fatal(err)
			}

			result, err := acq.RemoveFile(e.ctx, itemID, fileID, acquisition.RemoveFileRequest{FromDisk: true})
			if err != nil || !result.DeletedFromDisk || result.Note != "" {
				t.Fatalf("remove = %+v, %v", result, err)
			}
			e.clock = time.Now()
			if survivor == "" {
				// An outage during the first feature probe must leave the
				// removal due for retry, even without cached capabilities.
				e.cinema.Set(func(c *cinematest.Cinema) { c.Down = true })
				e.pass()
				rows := e.rows()
				if len(rows) != 1 || rows[0].Status != "pending" {
					t.Fatalf("outage settled the removal: %+v", rows)
				}
				e.cinema.Set(func(c *cinematest.Cinema) { c.Down = false })
				e.runFor(time.Hour)
			} else {
				e.pass()
			}
			var removals int
			for _, req := range e.cinema.Requests() {
				if len(req.Removed) == 0 {
					continue
				}
				removals++
				if !req.ProbeOnly || len(req.Removed) != 1 || req.Removed[0] != original ||
					len(req.Files) == 0 || req.Files[len(req.Files)-1].State != "gone" {
					t.Fatalf("unexpected Cinema removal: %+v", req)
				}
				if survivor != "" && (len(req.Expected) != 1 || req.Expected[0].Path != survivor) {
					t.Fatalf("removal did not protect the survivor in the same request: %+v", req)
				}
			}
			if removals != 1 {
				t.Fatalf("Cinema received %d removal requests, want one", removals)
			}
			wanted, err := acq.Wanted(e.ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, target := range wanted {
				if target.MediaItemID() == itemID {
					if survivor != "" {
						t.Fatalf("movie with a surviving file is still wanted: %+v", target)
					}
					return
				}
			}
			if survivor == "" {
				t.Fatal("monitored movie with no files should still be wanted in Curator")
			}
			files, err := e.db.ListFilesForItem(e.ctx, itemID)
			if err != nil || len(files) != 1 || files[0].Path != survivor || files[0].CopyID != copyID {
				t.Fatalf("remaining files = %+v, %v", files, err)
			}
			if _, err := os.Stat(survivor); err != nil {
				t.Fatal(err)
			}
			if !tc.additional {
				return
			}
			if _, err := acq.RemoveFile(e.ctx, itemID, files[0].ID, acquisition.RemoveFileRequest{FromDisk: true}); err != nil {
				t.Fatal(err)
			}
			wanted, err = acq.Wanted(e.ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, target := range wanted {
				if target.MediaItemID() == itemID {
					return
				}
			}
			t.Fatal("removing the last retained copy should make the movie wanted again")
		})
	}
}

func TestFileRemovalDeliverySurvivesFailedLocalCommit(t *testing.T) {
	e := newOutboxEnv(t)
	e.cinema.Set(func(c *cinematest.Cinema) { c.RemovedPaths = true })
	b := bus.New(nil)
	t.Cleanup(b.Close)
	acq := acquisition.New(e.db, b, nil, nil, nil)
	path := e.place("Miss Meadows/original.mkv", "original")
	itemID, err := e.db.CreateMediaItem(e.ctx, domain.MediaItem{
		Kind: domain.KindMovie, Title: "Miss Meadows", Path: filepath.Dir(path), Monitored: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	fileID, err := e.db.UpsertFile(e.ctx, itemID, 0, path, 8)
	if err != nil {
		t.Fatal(err)
	}
	copyID, err := e.db.AddMediaCopy(e.ctx, domain.MediaCopy{MediaItemID: itemID, QualityProfileID: 1})
	if err != nil {
		t.Fatal(err)
	}
	survivor := e.place("Miss Meadows/survivor.mkv", "survivor")
	if _, err := e.db.UpsertFile(e.ctx, itemID, copyID, survivor, 8); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.W.ExecContext(e.ctx, `CREATE TRIGGER fail_file_delete BEFORE DELETE ON media_files
		BEGIN SELECT RAISE(ABORT,'simulated database failure after unlink'); END`); err != nil {
		t.Fatal(err)
	}
	result, err := acq.RemoveFile(e.ctx, itemID, fileID, acquisition.RemoveFileRequest{FromDisk: true})
	if err == nil || !result.DeletedFromDisk {
		t.Fatalf("remove = %+v, %v, want an unlink followed by a database failure", result, err)
	}
	if _, err := e.db.W.ExecContext(e.ctx, "DROP TRIGGER fail_file_delete"); err != nil {
		t.Fatal(err)
	}
	// A normal scan can retire the original before a request can retry it.
	if err := e.db.DeleteFile(e.ctx, fileID); err != nil {
		t.Fatal(err)
	}
	wanted, err := acq.Wanted(e.ctx)
	if err != nil || len(wanted) != 0 {
		t.Fatalf("journaled survivor should fulfill the title after recovery: %+v, %v", wanted, err)
	}
	e.runFor(time.Minute)
	reqs := e.cinema.Requests()
	if len(reqs) != 1 || len(reqs[0].Removed) != 1 || reqs[0].Removed[0] != path ||
		len(reqs[0].Files) != 2 || reqs[0].Files[1].State != "gone" {
		t.Fatalf("Cinema did not receive the journaled removal: %+v", reqs)
	}
}
