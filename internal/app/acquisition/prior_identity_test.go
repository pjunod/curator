package acquisition

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// An upgrade records the identity of the library file it replaces. When that
// file is the one Curator's library records at the path and still the object
// its placement published, the recorded digest is used and the file is not
// read (hash once); a file with no record, or whose generation moved, is
// hashed.
func TestPriorLibraryIdentityUsesTheRecordUnlessTheFileMoved(t *testing.T) {
	f := setupV2(t, nil)
	dl := f.grab(1, epOne)
	body := "the library copy"
	pub := f.publish("Test.Show.S01E01.job-601.prior", "prior", map[string]string{epOne + ".mkv": body})
	f.complete(dl, pub)
	_, files := f.publicationFiles(pub.Path)
	lib := files[epOne+".mkv"].LibraryPath
	if lib == "" {
		t.Fatalf("publication files %+v, want the episode placed", files)
	}
	truth := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))

	// Replace the recorded digest with one no read of the file could
	// produce: getting it back proves the record was used, unread.
	forged := fmt.Sprintf("%x", sha256.Sum256([]byte("recorded, not read")))
	custody, err := f.db.GetMediaFileCustodyByPath(f.ctx, lib)
	if err != nil || custody.PlacementID == "" || custody.SHA256 != truth {
		t.Fatalf("library record %+v (%v), want a committed placement of %s", custody, err, truth)
	}
	if _, err = f.db.W.ExecContext(f.ctx, `UPDATE media_file_placements SET sha256=? WHERE placement_id=?`, forged, custody.PlacementID); err != nil {
		t.Fatal(err)
	}
	if _, err = f.db.W.ExecContext(f.ctx, `UPDATE import_placements SET data=json_set(data,'$.sha256',?) WHERE id=?`, forged, custody.PlacementID); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(lib)
	if err != nil {
		t.Fatal(err)
	}
	digest, generation, err := f.svc.priorLibraryIdentity(f.ctx, lib)
	if err != nil || digest != forged || generation != deliveryFileGeneration(info) {
		t.Fatalf("recorded, unchanged target: %s %s (%v), want the recorded digest and current generation unread", digest, generation, err)
	}

	// The same path, new bytes (a new mtime): the record no longer names
	// this object, so the file is read.
	changed := "changed under the record"
	if err = os.WriteFile(lib, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err = os.Chtimes(lib, later, later); err != nil {
		t.Fatal(err)
	}
	digest, _, err = f.svc.priorLibraryIdentity(f.ctx, lib)
	if want := fmt.Sprintf("%x", sha256.Sum256([]byte(changed))); err != nil || digest != want {
		t.Fatalf("changed target: %s (%v), want it read (%s)", digest, err, want)
	}

	// A file Curator has no record of is read.
	stray := filepath.Join(filepath.Dir(lib), "Unrecorded.mkv")
	if err = os.WriteFile(stray, []byte("not imported by Curator"), 0o644); err != nil {
		t.Fatal(err)
	}
	digest, _, err = f.svc.priorLibraryIdentity(f.ctx, stray)
	if want := fmt.Sprintf("%x", sha256.Sum256([]byte("not imported by Curator"))); err != nil || digest != want {
		t.Fatalf("unrecorded target: %s (%v), want it read (%s)", digest, err, want)
	}

	// No target at all is os.ErrNotExist, as before.
	if _, _, err = f.svc.priorLibraryIdentity(f.ctx, filepath.Join(filepath.Dir(lib), "absent.mkv")); !os.IsNotExist(err) {
		t.Fatalf("missing target: %v, want not exist", err)
	}
}
