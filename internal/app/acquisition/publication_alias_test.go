package acquisition

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// Placement accepts no symlink on a payload path but the darwin /var and
// /tmp aliases (rejectSymlinks), so these run on the fixture's own root: on
// macOS t.TempDir is under /var, which Runner's publications keep and a
// completed-root scan resolves. resolved is the scan's spelling of a path
// (on Linux the same path).
func resolved(t *testing.T, path string) string {
	t.Helper()
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(parent, filepath.Base(path))
}

// A Runner publication is the scan's directory too: the cutover does not mark
// it historical a second time, and once its files have left (a stray keeping
// the rmdir from finishing) the inventory offers it whole in the scan's
// spelling and the delete takes it.
func TestRunnerPublicationIsTheScansDirectory(t *testing.T) {
	f := setupV2(t, nil)
	pub := f.importHeld("Test.Show.S01E01.job-401.runner-alias", "alias", map[string]string{epOne + ".mkv": "the episode"})
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(pub.Path, past, past)
	if n, err := f.svc.MarkHistoricalCohort(f.ctx); err != nil || n != 0 {
		t.Fatalf("cutover marked %d (%v): the published directory is claimed", n, err)
	}
	if err := os.WriteFile(filepath.Join(pub.Path, ".DS_Store"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.sweep()
	_ = os.Remove(filepath.Join(pub.Path, ports.ManifestFileName))
	f.sweep()
	e := f.entryFor(pub.Path)
	if want := resolved(t, pub.Path); e.Path != want || !e.WholeDeletable {
		t.Fatalf("entry = %s whole=%v (%s), want %s deletable whole", e.Path, e.WholeDeletable, e.Reason, want)
	}
	if err := f.svc.DeleteCompletedEntry(f.ctx, e.Path, e.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if exists(pub.Path) {
		t.Fatal("the drained publication was not deleted")
	}
}

// "Delete this leftover", chosen in the inventory's (resolved) spelling of a
// publication Runner reported in another, removes exactly that file.
func TestLeftoverIsDiscardedInTheInventorysSpelling(t *testing.T) {
	f := setupV2(t, nil)
	cfg := f.cfg
	cfg.ManualApproval = true
	if err := f.db.UpdateDownloadClient(f.ctx, cfg); err != nil {
		t.Fatal(err)
	}
	f.cfg = cfg
	dl := f.grab(0, seasonPack)
	pub := f.publish("Test.Show.S01.job-402.runner-alias", "pack", map[string]string{
		"Test.Show.S01E01.mkv": "episode one", "Test.Show.S01E02.mkv": "episode two"})
	f.complete(dl, pub)
	p, _ := f.publicationFiles(pub.Path)
	if err := f.svc.ResolvePublicationFile(f.ctx, dl.ID, p.ID, "Test.Show.S01E01.mkv", "place"); err != nil {
		t.Fatal(err)
	}
	dir := resolved(t, pub.Path)
	if err := f.svc.DiscardPublicationFiles(f.ctx, dir, []CompletedFileSelection{{Path: filepath.Join(dir, "Test.Show.S01E02.mkv")}}); err != nil {
		t.Fatal(err)
	}
	if _, files := f.publicationFiles(pub.Path); files["Test.Show.S01E02.mkv"].Outcome != "discarded" || exists(filepath.Join(dir, "Test.Show.S01E02.mkv")) {
		t.Fatalf("E02 = %+v, want discarded and removed", files["Test.Show.S01E02.mkv"])
	}
}

// A publication whose directory is itself a link claims the link, not its
// target: the target is neither offered nor deleted whole as the publication.
func TestLinkedPayloadDoesNotMakeItsTargetAPublication(t *testing.T) {
	f := setupV2(t, nil)
	target := filepath.Join(f.root, "Unrelated.Folder")
	writeCompleted(t, filepath.Join(target, "keep.mkv"), 3)
	link := filepath.Join(f.root, "Linked.Payload.job-403.runner-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	id, err := f.db.InsertPublication(f.ctx, sqlite.PublicationWrite{Kind: "completed", Path: link, Cohort: "live", Source: "none"})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetPublicationState(f.ctx, id, "imported", ""); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.ScanCompleted(f.ctx); err != nil {
		t.Fatal(err)
	}
	var e *CompletedEntry
	entries := inventoryRoot(t, f.svc, f.root).Entries
	for i := range entries {
		if entries[i].Path == resolved(t, target) {
			e = &entries[i]
		}
	}
	if e == nil {
		t.Fatalf("no inventory entry for %s", target)
	}
	if e.WholeDeletable {
		t.Fatalf("the link's target is offered whole as its publication: %+v", *e)
	}
	if err := f.svc.DeleteCompletedEntry(f.ctx, e.Path, e.Fingerprint); err == nil || !exists(filepath.Join(target, "keep.mkv")) {
		t.Fatalf("the link's target was deleted whole as the publication (%v)", err)
	}
}
