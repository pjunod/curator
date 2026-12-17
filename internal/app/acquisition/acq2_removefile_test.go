package acquisition

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/ports"
)

// Removing a file by hand was the one library operation with no test at all,
// and it is the one that deletes bytes. Everything below asserts the contract
// the doc comment on RemoveFile states: the row goes first, the bytes second,
// deleting and blocklisting are separate statements, and whatever did not work
// is reported rather than swallowed.

// addFile puts a real file on disk, records it against the item, and returns
// its id — the shape RemoveFile expects to be handed.
func acq2AddFile(t *testing.T, svc *Service, itemID, copyID int64, dir, name, release string) (int64, string) {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	id, err := svc.db.UpsertFile(ctx, itemID, copyID, path, 5)
	if err != nil {
		t.Fatal(err)
	}
	if release != "" {
		if err := svc.db.SetFileSource(ctx, id, release, "idx"); err != nil {
			t.Fatal(err)
		}
	}
	return id, path
}

// The old delete+blocklist+search endpoint cannot express episode/copy scope
// or bind to an observed file generation, so it must not mutate anything.
func TestLegacyDeleteBlocklistSearchRequiresReviewedReplacement(t *testing.T) {
	client := &fakeClient{}
	svc, db, movieID := autoSetup(t,
		[]ports.Release{rel("Test.Movie.2024.1080p.BluRay.x264-GOOD", 20)}, client)
	ctx := context.Background()
	item, _ := db.GetMediaItemFull(ctx, movieID)

	const bad = "Test.Movie.2024.1080p.WEB-DL.x264-BAD"
	fileID, path := acq2AddFile(t, svc, movieID, 0, item.Path, "Test Movie (2024).mkv", bad)

	_, err := svc.RemoveFile(ctx, movieID, fileID, RemoveFileRequest{
		FromDisk: true, Blocklist: true, Search: true, Reason: "audio is out of sync",
	})
	if !errors.Is(err, ErrReplacementReviewRequired) {
		t.Fatalf("legacy mutation error = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file was removed before review: %v", err)
	}
	files, _ := db.ListFilesForItem(ctx, movieID)
	if len(files) != 1 {
		t.Fatalf("file row changed before review: %+v", files)
	}
	if blocked, err := db.IsBlocklisted(ctx, bad, "idx"); err != nil || blocked {
		t.Errorf("legacy action should not add a blocklist: blocked=%v err=%v", blocked, err)
	}
	if len(client.added) != 0 {
		t.Errorf("legacy action started a search: %v", client.added)
	}
}

// A file monarr adopted off disk has no source release, and inventing one from
// the filename would blocklist a string no indexer ever offered. The deletion
// still happens — the note is the difference between "we did not" and "we
// could not".
func TestAcq2RemoveFileWithoutASourceCannotBlocklist(t *testing.T) {
	svc, db, movieID := autoSetup(t, nil, &fakeClient{})
	ctx := context.Background()
	item, _ := db.GetMediaItemFull(ctx, movieID)
	fileID, path := acq2AddFile(t, svc, movieID, 0, item.Path, "adopted.mkv", "")

	_, err := svc.RemoveFile(ctx, movieID, fileID, RemoveFileRequest{
		FromDisk: true, Blocklist: true,
	})
	if !errors.Is(err, ErrReplacementReviewRequired) {
		t.Fatalf("legacy mutation error = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file was removed before review: %v", err)
	}
	if _, err := db.GetFileQuality(ctx, fileID); err != nil {
		t.Fatalf("file row was removed before review: %v", err)
	}
}

// The file id comes off a URL. A mismatched (item, file) pair means somebody's
// stale tab is one click from deleting a stranger's file, so it is refused
// before anything is touched.
func TestAcq2RemoveFileRefusesAFileFromAnotherItem(t *testing.T) {
	svc, db, movieID := autoSetup(t, nil, &fakeClient{})
	ctx := context.Background()
	item, _ := db.GetMediaItemFull(ctx, movieID)
	fileID, path := acq2AddFile(t, svc, movieID, 0, item.Path, "mine.mkv", "")

	other, err := db.CreateMediaItem(ctx, domain.MediaItem{
		Kind: domain.KindMovie, Title: "Another", SortTitle: "another", Year: 2001,
		IDs: domain.ExternalIDs{TMDB: 777}, Monitored: true, Path: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RemoveFile(ctx, other, fileID, RemoveFileRequest{FromDisk: true}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Error("the file was deleted despite the mismatch")
	}
}

// A read-only mount or a permission problem must not read as success. The row
// is already gone by then (deliberately — the next scan re-adopts the file),
// so the only honest report is "removed from the library, but…".
func TestAcq2RemoveFileReportsAnUnlinkThatFailed(t *testing.T) {
	svc, db, movieID := autoSetup(t, nil, &fakeClient{})
	ctx := context.Background()
	item, _ := db.GetMediaItemFull(ctx, movieID)

	// A non-empty directory standing in for anything os.Remove refuses.
	stubborn := filepath.Join(item.Path, "stubborn")
	if err := os.MkdirAll(filepath.Join(stubborn, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	fileID, err := db.UpsertFile(ctx, movieID, 0, stubborn, 1)
	if err != nil {
		t.Fatal(err)
	}

	res, err := svc.RemoveFile(ctx, movieID, fileID, RemoveFileRequest{FromDisk: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.DeletedFromDisk {
		t.Error("claimed to have deleted something it could not")
	}
	if !strings.Contains(res.Note, "could not be deleted") {
		t.Errorf("note = %q, want the failure spelled out", res.Note)
	}
}

// The bytes already being gone is exactly what was asked for, so it is not a
// failure — the row was the last thing left of the file and it is gone too.
func TestAcq2RemoveFileTreatsAnAlreadyMissingFileAsDone(t *testing.T) {
	svc, db, movieID := autoSetup(t, nil, &fakeClient{})
	ctx := context.Background()
	item, _ := db.GetMediaItemFull(ctx, movieID)
	fileID, path := acq2AddFile(t, svc, movieID, 0, item.Path, "ghost.mkv", "")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	res, err := svc.RemoveFile(ctx, movieID, fileID, RemoveFileRequest{FromDisk: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.DeletedFromDisk || res.Note != "" {
		t.Errorf("a file that was already gone should read as done: %+v", res)
	}
}

// Search/removal bypasses require the generation-bound replacement workflow.
func TestLegacyRemoveSearchRequiresReviewedReplacement(t *testing.T) {
	svc, db, movieID := autoSetup(t, nil, &fakeClient{})
	ctx := context.Background()
	item, _ := db.GetMediaItemFull(ctx, movieID)
	fileID, path := acq2AddFile(t, svc, movieID, 0, item.Path, "lonely.mkv", "")

	if _, err := svc.RemoveFile(ctx, movieID, fileID, RemoveFileRequest{FromDisk: true, Search: true}); !errors.Is(err, ErrReplacementReviewRequired) {
		t.Fatalf("legacy search bypass error = %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file was removed before review: %v", err)
	}
	if _, err := db.GetFileQuality(ctx, fileID); err != nil {
		t.Fatalf("file row was removed before review: %v", err)
	}
	if active, _ := db.ListActiveDownloads(ctx); len(active) != 0 {
		t.Fatalf("legacy action admitted downloads: %+v", active)
	}
}

// A series has no item-wide wantable — "which season" is not a question a file
// deletion answers — so the replacement hunt falls back to the item sweep
// rather than giving up.
func TestLegacySeriesRemoveSearchCannotBypassReplacementScope(t *testing.T) {
	client := &fakeClient{}
	svc, db, itemID := setup(t, []ports.Release{
		{Title: "Test.Show.S01.1080p.WEB-DL-PACK", DownloadURL: "u", Indexer: "idx",
			Protocol: "torrent", Seeders: 5, Size: 1000},
	}, client)
	ctx := context.Background()
	item, _ := db.GetMediaItemFull(ctx, itemID)
	fileID, _ := acq2AddFile(t, svc, itemID, 0,
		filepath.Join(item.Path, "Season 1"), "Test Show - S01E01 - Pilot [HDTV 720p].mkv", "")

	if _, err := svc.RemoveFile(ctx, itemID, fileID, RemoveFileRequest{FromDisk: true, Search: true}); !errors.Is(err, ErrReplacementReviewRequired) {
		t.Fatalf("legacy search bypass error = %v", err)
	}
	if len(client.added) != 0 {
		t.Fatalf("legacy action searched automatically: %v", client.added)
	}
	if _, err := db.GetFileQuality(ctx, fileID); err != nil {
		t.Fatalf("file row was removed before review: %v", err)
	}
	if _, err := os.Stat(filepath.Join(item.Path, "Season 1", "Test Show - S01E01 - Pilot [HDTV 720p].mkv")); err != nil {
		t.Fatalf("file was removed before review: %v", err)
	}
}

// Deleting a copy's file must search for a replacement for THAT copy — the
// copy carries its own profile and its own folder, and the primary's state
// says nothing about what the copy is missing.
func TestLegacyCopyRemoveSearchCannotBypassReplacementScope(t *testing.T) {
	client := &fakeClient{}
	svc, db, movieID := autoSetup(t,
		[]ports.Release{rel("Test.Movie.2024.1080p.WEB-DL.x264-NEW", 9)}, client)
	ctx := context.Background()

	copyDir := t.TempDir()
	copyID, err := db.AddMediaCopy(ctx, domain.MediaCopy{
		MediaItemID: movieID, Name: "for dad", QualityProfileID: 1,
		Path: copyDir, Monitored: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	fileID, _ := acq2AddFile(t, svc, movieID, copyID, copyDir, "copy.mkv", "")

	if _, err := svc.RemoveFile(ctx, movieID, fileID, RemoveFileRequest{FromDisk: true, Search: true}); !errors.Is(err, ErrReplacementReviewRequired) {
		t.Fatalf("legacy search bypass error = %v", err)
	}
	if active, _ := db.ListActiveDownloads(ctx); len(active) != 0 {
		t.Fatalf("legacy action admitted downloads: %+v", active)
	}
	if _, err := db.GetFileQuality(ctx, fileID); err != nil {
		t.Fatalf("copy row was removed before review: %v", err)
	}
}

func TestFileRemovalRetainsOnlyTheEpisodesOnTheSurvivingCopy(t *testing.T) {
	svc, db, itemID := seriesSetup(t, &fakeClient{})
	ctx := context.Background()
	item, err := db.GetMediaItemFull(ctx, itemID)
	if err != nil {
		t.Fatal(err)
	}
	first, second := item.Seasons[0].Episodes[0].ID, item.Seasons[0].Episodes[1].ID
	if err := db.SetEpisodeMonitored(ctx, itemID, second, true); err != nil {
		t.Fatal(err)
	}
	copyFolder := t.TempDir()
	copyID, err := db.AddMediaCopy(ctx, domain.MediaCopy{
		MediaItemID: itemID, Path: copyFolder, QualityProfileID: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	original, _ := acq2AddFile(t, svc, itemID, 0, item.Path, "Test.Show.S01E01-E02.mkv", "")
	alternate, _ := acq2AddFile(t, svc, itemID, copyID, copyFolder, "Test.Show.S01E01.mkv", "")
	if err := db.ReplaceFileEpisodeLinks(ctx, original, []int64{first, second}); err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceFileEpisodeLinks(ctx, alternate, []int64{first}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RemoveFile(ctx, itemID, original, RemoveFileRequest{FromDisk: true}); err != nil {
		t.Fatal(err)
	}
	wanted, err := svc.Wanted(ctx)
	if err != nil || len(wanted) != 1 || string(wanted[0].ID()) != "episode:"+itoa(itemID)+":1:2" {
		t.Fatalf("wanted = %+v, %v, want only the episode without a surviving copy", wanted, err)
	}
	item, err = db.GetMediaItemFull(ctx, itemID)
	if err != nil {
		t.Fatal(err)
	}
	target, err := svc.target(ctx, item, 1, 1)
	if err != nil || !target.OnDisk() {
		t.Fatalf("automatic search target = %+v, %v, want retained coverage", target, err)
	}
	states, err := svc.episodeStates(ctx, item, 0)
	if err != nil || states[first].HasFile {
		t.Fatalf("physical primary copy = %+v, %v, want separate from retained coverage", states, err)
	}
}
