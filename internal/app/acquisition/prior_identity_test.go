package acquisition

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// An upgrade records the identity of the library file it replaces. When that
// file is the one Curator's library records at the path and still the object
// its placement published, the recorded digest is used and the file is not
// read (hash once); a file with no record, or whose generation moved, is
// hashed only when the incoming file is of its very size.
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
	digest, generation, err := f.svc.priorLibraryIdentity(f.ctx, lib, int64(len(body)))
	if err != nil || digest != forged || generation != deliveryFileGeneration(info) {
		t.Fatalf("recorded, unchanged target: %s %s (%v), want the recorded digest and current generation unread", digest, generation, err)
	}

	// A record whose placement is not committed is not trusted.
	if _, err = f.db.W.ExecContext(f.ctx, `UPDATE import_placements SET data=json_set(data,'$.state','retained') WHERE id=?`, custody.PlacementID); err != nil {
		t.Fatal(err)
	}
	if digest, _, err = f.svc.priorLibraryIdentity(f.ctx, lib, int64(len(body))); err != nil || digest != truth {
		t.Fatalf("uncommitted record: %s (%v), want the file read (%s)", digest, err, truth)
	}
	if _, err = f.db.W.ExecContext(f.ctx, `UPDATE import_placements SET data=json_set(data,'$.state','committed') WHERE id=?`, custody.PlacementID); err != nil {
		t.Fatal(err)
	}

	// The same path and size, new bytes and mtime: the record no longer
	// names this object, so the file is read.
	changed := "THE LIBRARY COPY"
	if len(changed) != len(body) {
		t.Fatal("the rewrite must keep the size, so only the generation decides")
	}
	if err = os.WriteFile(lib, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err = os.Chtimes(lib, later, later); err != nil {
		t.Fatal(err)
	}
	digest, _, err = f.svc.priorLibraryIdentity(f.ctx, lib, int64(len(body)))
	if want := fmt.Sprintf("%x", sha256.Sum256([]byte(changed))); err != nil || digest != want {
		t.Fatalf("changed target: %s (%v), want it read (%s)", digest, err, want)
	}

	// A file Curator has no record of is read.
	stray := filepath.Join(filepath.Dir(lib), "Unrecorded.mkv")
	if err = os.WriteFile(stray, []byte("not imported by Curator"), 0o644); err != nil {
		t.Fatal(err)
	}
	digest, _, err = f.svc.priorLibraryIdentity(f.ctx, stray, int64(len("not imported by Curator")))
	if want := fmt.Sprintf("%x", sha256.Sum256([]byte("not imported by Curator"))); err != nil || digest != want {
		t.Fatalf("unrecorded target: %s (%v), want it read (%s)", digest, err, want)
	}

	// With an incoming file of another size there is nothing a digest could
	// say, so the same file is recorded by what it is, unread. The marker is
	// never empty (that means no prior file) and never a digest.
	digest, generation, err = f.svc.priorLibraryIdentity(f.ctx, stray, 1)
	if info, e := os.Lstat(stray); e != nil || err != nil || digest != unreadIdentity(info) || !strings.HasPrefix(digest, "unread:") || generation != deliveryFileGeneration(info) {
		t.Fatalf("unrecorded target of another size: %s %s (%v), want its unread identity", digest, generation, err)
	}

	// No target at all is os.ErrNotExist, as before.
	if _, _, err = f.svc.priorLibraryIdentity(f.ctx, filepath.Join(filepath.Dir(lib), "absent.mkv"), 1); !os.IsNotExist(err) {
		t.Fatalf("missing target: %v, want not exist", err)
	}
}

// A superseded upgrade whose target went missing restores its backup when
// the backup is still the object it linked from the reviewed target, even
// when the digest recorded for the prior file is not what the bytes hash to
// (the backup is the prior file by identity). Only a backup that is not that
// object is decided by its digest.
func TestSettleSupersededBackupRestoresItsOwnLinkByIdentity(t *testing.T) {
	f := setupV2(t, nil)
	dir := t.TempDir()
	target := filepath.Join(dir, "Episode.mkv")
	backup := filepath.Join(dir, ".monarr-prior-test")
	if err := os.WriteFile(backup, []byte("the prior library file"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(backup)
	if err != nil {
		t.Fatal(err)
	}
	notTheBytes := fmt.Sprintf("%x", sha256.Sum256([]byte("a digest these bytes do not have")))
	p := sqlite.Placement{ID: "test", Target: target, Backup: backup, PreviousSHA256: notTheBytes,
		TargetObserved: true, TargetAfterBackupGen: deliveryFileGeneration(info)}
	if !f.svc.settleSupersededBackup(f.ctx, p) {
		t.Fatal("the backup was not settled")
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "the prior library file" {
		t.Fatalf("target %q (%v), want the prior file restored from its own link", got, err)
	}

	// A backup that is not the linked object, and not the recorded bytes,
	// is not the prior file: it is removed, as before.
	if err = os.Rename(target, backup); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err = os.Chtimes(backup, later, later); err != nil {
		t.Fatal(err)
	}
	if !f.svc.settleSupersededBackup(f.ctx, p) {
		t.Fatal("the backup was not settled")
	}
	if _, err = os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("target %v, want nothing restored from a backup that is not the prior file", err)
	}
	if _, err = os.Lstat(backup); !os.IsNotExist(err) {
		t.Fatalf("backup %v, want it removed", err)
	}
}
