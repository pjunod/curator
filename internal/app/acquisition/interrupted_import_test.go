package acquisition

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// cancelPlacement makes every copy stop as a shutdown stops it: with the
// worker's context cancelled.
func cancelPlacement(t *testing.T) func() {
	t.Helper()
	prev := placeFile
	placeFile = func(_ context.Context, src, dest string, onBytes func(done, total int64)) error {
		return fmt.Errorf("copy %s: %w", dest, context.Canceled)
	}
	restored := false
	restore := func() {
		if !restored {
			placeFile, restored = prev, true
		}
	}
	t.Cleanup(restore)
	return restore
}

// Download 3523 (2026-12-09): an import Curator itself stopped past its six
// hours was ended at once as "stalled" by the next sweep, discarding a finished
// stage and grabbing the title again. Curator's own interruption is not a
// stall: the publication waits with no deadline, the sweep leaves it, and the
// next start imports it.
func TestImportInterruptedByCuratorIsNotEndedAsStalled(t *testing.T) {
	f := setupV2(t, nil)
	dl := f.grab(1, epOne)
	restore := cancelPlacement(t)
	pub := f.publish("Test.Show.S01E01.job-701.runner-int", "int", map[string]string{epOne + ".mkv": "video"})
	f.complete(dl, pub)
	p, _ := f.publicationFiles(pub.Path)
	if p.State != "discovered" || !p.DeadlineAt.IsZero() {
		t.Fatalf("interrupted publication: %s deadline %v, want discovered with no deadline", p.State, p.DeadlineAt)
	}
	f.svc.sweepDeadlines(f.ctx, f.cfg, f.runner)
	if p, _ = f.publicationFiles(pub.Path); p.State != "discovered" || f.count(`SELECT COUNT(*) FROM replacement_grabs`) != 0 {
		t.Fatalf("after the sweep: %s %q, want it left to resume", p.State, p.Error)
	}
	restore()
	f.svc.kickPublicationImports(f.ctx, f.row(dl.ID), f.cfg)
	if got := f.row(dl.ID); got.State != "imported" {
		t.Fatalf("after resuming: row %s (%s)", got.State, got.Error)
	}
	if p, _ = f.publicationFiles(pub.Path); p.State != "imported" && p.State != "removed" {
		t.Fatalf("publication %s, want imported (or removed by cleanup after it)", p.State)
	}
}

// An operator's cancellation is recorded on the attempt first (ADR 0025): that
// stop keeps its deadline, so it is not mistaken for Curator's own.
func TestOperatorCancelledImportKeepsItsDeadline(t *testing.T) {
	f := setupV2(t, nil)
	dl := f.grab(1, epOne)
	cancelPlacement(t)
	prev := placeFile
	placeFile = func(ctx context.Context, src, dest string, onBytes func(done, total int64)) error {
		if _, err := f.db.W.ExecContext(context.WithoutCancel(ctx), `UPDATE import_attempt_controls SET outcome='pending', requested_at=1 WHERE download_id=?`, dl.ID); err != nil {
			t.Fatal(err)
		}
		return prev(ctx, src, dest, onBytes)
	}
	pub := f.publish("Test.Show.S01E01.job-702.runner-op", "op", map[string]string{epOne + ".mkv": "video"})
	f.complete(dl, pub)
	if p, _ := f.publicationFiles(pub.Path); p.DeadlineAt.IsZero() {
		t.Fatalf("operator-cancelled publication %s lost its deadline", p.State)
	}
}

// A stage whose download has no publication left to import is swept: nothing
// would ever resume its attempt (download 3523 left a 61 GB stage in the
// library folder after its publication ended).
func TestStageOfAnEndedPublicationIsSwept(t *testing.T) {
	f := setupV2(t, nil)
	f.deferGrabs()
	dl := f.grab(1, epOne)
	f.complete(dl, f.publish(epOne+".job-1.runner-c1", "c1", map[string]string{epOne + ".mkv": "video"}))
	var target string
	if err := f.db.R.QueryRowContext(f.ctx, `SELECT path FROM media_files LIMIT 1`).Scan(&target); err != nil {
		t.Fatal(err)
	}
	library, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	// Reopen the attempt as the stalled import left it: outcome '' at its epoch.
	if _, err := f.db.W.ExecContext(f.ctx, `UPDATE import_attempt_controls SET outcome='', finalized_at=NULL WHERE download_id=?`, dl.ID); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(filepath.Dir(target), ".monarr-stage-ended0")
	if err := os.WriteFile(tmp, library, 0o644); err != nil {
		t.Fatal(err)
	}
	var epoch int64
	if err := f.db.R.QueryRowContext(f.ctx, `SELECT attempt_epoch FROM import_attempt_controls WHERE download_id=?`, dl.ID).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.W.ExecContext(f.ctx, `INSERT INTO import_placements(id,target,state,data,updated_at) VALUES('ended0',?,'prepared',
		json_object('id','ended0','download_id',?,'source_generation',?,'import_attempt_epoch',?,'item_id',?,'source','/src/x.mkv','target',?,'temporary',?,
		'backup',?,'sha256','x','state','prepared'),0)`,
		target, dl.ID, dl.GenerationKey, epoch, f.item, target, tmp, filepath.Join(filepath.Dir(target), ".monarr-prior-ended0")); err != nil {
		t.Fatal(err)
	}
	// While a publication can still be imported the stage is kept.
	if _, err := f.db.W.ExecContext(f.ctx, `UPDATE publications SET state='importing' WHERE download_id=?`, dl.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.reconcilePlacements(f.ctx)
	if !exists(tmp) {
		t.Fatal("a stage a live publication may resume was swept")
	}
	if _, err := f.db.W.ExecContext(f.ctx, `UPDATE publications SET state='import_failed' WHERE download_id=?`, dl.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.reconcilePlacements(f.ctx)
	if exists(tmp) || f.count(`SELECT COUNT(*) FROM import_placements WHERE id='ended0' AND state='rolled_back'`) != 1 {
		t.Fatal("the ended publication's stage was not swept")
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != string(library) {
		t.Fatalf("library file touched: %q (%v)", got, err)
	}
}
