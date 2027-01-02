package library

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// scannedMovie puts one file in the library and scans it.
func scannedMovie(t *testing.T, svc *Service, db *sqlite.DB, fixture string) (string, sqlite.FileQuality, func() sqlite.FileQuality) {
	t.Helper()
	ctx := context.Background()
	rf, err := svc.AddRootFolder(ctx, t.TempDir(), domain.KindMixed)
	if err != nil {
		t.Fatal(err)
	}
	item, err := svc.Add(ctx, AddRequest{Kind: domain.KindMovie, TMDBID: 550, RootFolderID: rf.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(item.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(item.Path, "Fight Club.mkv")
	if err := os.WriteFile(path, fixtureBytes(t, fixture), 0o644); err != nil {
		t.Fatal(err)
	}
	rescan := func() sqlite.FileQuality {
		t.Helper()
		if _, err := svc.Scan(ctx); err != nil {
			t.Fatal(err)
		}
		records, err := db.FileQualityRecords(ctx, item.ID)
		if err != nil || len(records) != 1 {
			t.Fatalf("records = %+v err = %v", records, err)
		}
		return records[0]
	}
	return path, rescan(), rescan
}

// A file an import placed keeps its release's source, and a scan measures it
// again once the prober reads more, though its library name says nothing.
func TestScanMeasuresAnOldImportAgain(t *testing.T) {
	svc, db, _ := newService(t)
	ctx := context.Background()
	_, rec, rescan := scannedMovie(t, svc, db, "mkv-64p-hevc-dv-p7-fel.mkv")
	old := rec.Info
	old.ProberRevision = 1
	video := *old.Video
	video.HDR, video.DoVi = nil, nil
	old.Video = &video
	if err := db.SetFileMediaInfo(ctx, rec.FileID, old, mediainfo.ProvenanceRelease, mediainfo.ConfidenceNone, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := db.SetFileQualityFrom(ctx, rec.FileID, quality.Quality{Source: quality.SourceWEBDL, Resolution: rec.Quality.Resolution},
		mediainfo.ProvenanceRelease, mediainfo.ConfidenceNone); err != nil {
		t.Fatal(err)
	}
	stale, err := db.GetFileQuality(ctx, rec.FileID)
	if err != nil || stale.HDROf() != hdr.TierUnknown {
		t.Fatalf("stale record reads %q (%v), want unknown", stale.HDROf(), err)
	}
	got := rescan()
	if got.HDROf() != hdr.TierDVP7FEL || got.Quality.Source != quality.SourceWEBDL || got.Provenance != mediainfo.ProvenanceRelease {
		t.Fatalf("after the scan: %q %+v from %q, want dv-p7-fel web-dl from release", got.HDROf(), got.Quality, got.Provenance)
	}
}

// A mount that is down when a file is due to be measured again costs nothing
// that is already known of the file.
func TestAFailedRereadKeepsTheRecord(t *testing.T) {
	svc, db, _ := newService(t)
	ctx := context.Background()
	path, rec, _ := scannedMovie(t, svc, db, whole1080)
	if err := os.Rename(path, path+".away"); err != nil {
		t.Fatal(err)
	}
	if err := svc.ProbeFile(ctx, rec.FileID); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetFileQuality(ctx, rec.FileID)
	if err != nil || !got.Info.Measured() || got.Provenance != rec.Provenance || got.Quality != rec.Quality {
		t.Fatalf("after a failed read: %+v (%v), want the record kept", got, err)
	}
}

// Once the expected length is corrected, a file disbelieved for being short of
// the old one counts as here again.
func TestADisbeliefLapsesWithItsReason(t *testing.T) {
	movieRuntime = 96
	t.Cleanup(func() { movieRuntime = 0 })
	svc, db, _ := newService(t)
	_, rec, rescan := scannedMovie(t, svc, db, whole1080)
	if rec.Provenance != mediainfo.ProvenanceImplausible {
		t.Fatalf("provenance %q, want implausible", rec.Provenance)
	}
	if again := rescan(); !again.ProbedAt.Equal(rec.ProbedAt) {
		t.Error("a disbelieved file was read again with nothing changed")
	}
	if _, err := db.W.ExecContext(context.Background(), `UPDATE media_items SET runtime=0`); err != nil {
		t.Fatal(err)
	}
	if got := rescan(); got.Provenance == mediainfo.ProvenanceImplausible {
		t.Error("the file is still disbelieved after its expected length was corrected")
	}
}
