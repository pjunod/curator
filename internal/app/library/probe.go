package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/filename"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/parser"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/infra/probe"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// JobProbe measures one library file (ADR 0013 §4). One job per file, deduped
// on the file id, priority 80 — below scan (50) and adopt (60), because a
// probe backlog must never delay the reconcile that discovers new files.
//
// The backfill for an existing library is not a special mechanism: it is the
// first scan after upgrade enqueueing one of these per file.
const JobProbe = "library.probe"

// FileProbed is published after a file's measurement lands. The acquisition
// service listens for it, because a probe can change whether an item is wanted
// at all — which is the entire point of ADR 0013.
type FileProbed struct {
	FileID      int64  `json:"fileId"`
	MediaItemID int64  `json:"mediaItemId"`
	Path        string `json:"path"`
	Provenance  string `json:"provenance"`
	Quality     string `json:"quality"`
}

// EventType implements bus.Event.
func (FileProbed) EventType() string { return "library.file.probed" }

type probePayload struct {
	FileID int64 `json:"fileId"`
}

// EnqueueProbe asks for one file to be measured. Deduped per file, so a scan
// that runs twice before the queue drains does not double the work.
//
// Without a queue configured the probe runs inline — the same degradation
// EnqueueScan documents, and the reason the queue stays an addition rather
// than a dependency.
func (s *Service) EnqueueProbe(ctx context.Context, fileID int64) error {
	if s.queue == nil {
		return s.ProbeFile(ctx, fileID)
	}
	payload, err := json.Marshal(probePayload{FileID: fileID})
	if err != nil {
		return err
	}
	if _, err := s.queue.EnqueueUnique(ctx, domain.Job{
		Kind:      JobProbe,
		Payload:   string(payload),
		DedupeKey: fmt.Sprintf("probe:%d", fileID),
		Priority:  80,
	}); err != nil {
		return fmt.Errorf("enqueue probe: %w", err)
	}
	return nil
}

// ProbeFile measures one file and records what it found.
//
// It returns nil for everything that is a *result* rather than a failure: a
// vanished row, an unreadable file, a container we do not deep-parse. Those
// are facts about the library, and a corrupt file is not made readable by
// trying again on a timer. Only storage errors come back as errors, because
// those are the ones a retry can fix.
func (s *Service) ProbeFile(ctx context.Context, fileID int64) error {
	rec, err := s.db.GetFileQuality(ctx, fileID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil // the row went away between enqueue and run
		}
		return err
	}
	// Book files are graded by their extension — the format IS the quality
	// (ADR 0006). There is no container to walk and nothing to learn.
	if !filename.IsVideo(rec.Path) {
		return nil
	}

	now := time.Now()
	info, probeErr := probe.File(rec.Path)
	statedSource := rec.Provenance == mediainfo.ProvenanceManual &&
		rec.Quality.Source != "" && rec.Quality.Source != quality.SourceUnknown

	sizeNow := info.SizeBytes
	if sizeNow == 0 {
		sizeNow = rec.Size // it could not even be opened: the scan's size stands
	}
	if !info.Measured() && rec.Info.Measured() && rec.Info.SizeBytes > 0 && rec.Info.SizeBytes == sizeNow {
		// The file was read before at this very size. Failing to read it now is
		// news about the mount or the moment, not the file, and is no reason to
		// throw away what is known of it. The next scan asks again.
		s.log.Warn("probe: could not read a file measured before; keeping its record", "path", rec.Path, "err", probeErr)
		return nil
	}
	if !info.Measured() {
		// Unreadable, or a container we do not parse. Record that we tried,
		// so the next scan does not queue the same doomed read again, and
		// leave the file in the "on disk, quality unverified" state — which is
		// emphatically not "missing" (ADR 0013 §5).
		prov := mediainfo.ProvenanceFailed
		if statedSource {
			prov = mediainfo.ProvenanceManual // a person's word outlives an unreadable re-read
		} else if rec.Known {
			prov = mediainfo.ProvenanceFilename // a name told us something
		}
		s.log.Debug("probe: nothing measured", "path", rec.Path, "err", probeErr)
		if err := s.db.SetFileMediaInfo(ctx, fileID, info, prov, mediainfo.ConfidenceNone, now); err != nil {
			return err
		}
		s.publishProbed(rec.FileID, rec.MediaItemID, rec.Path, prov, rec.Quality.String())
		return nil
	}

	hint := parser.Parse(filepath.Base(rec.Path)).Quality
	hintProv := mediainfo.ProvenanceFilename
	if rec.Provenance == mediainfo.ProvenanceRelease && (rec.Info.SizeBytes == 0 || rec.Info.SizeBytes == info.SizeBytes) &&
		rec.Quality.Source != "" && rec.Quality.Source != quality.SourceUnknown {
		// The same file the import placed: its release's source is on record,
		// and the library name it was given need not repeat it.
		hint, hintProv = rec.Quality, mediainfo.ProvenanceRelease
	}
	q, prov, conf := mediainfo.Resolve(info, hint, hintProv)

	// Resolve judges a file against itself, and has already refused to
	// believe one that refutes itself. The check it cannot make is the first
	// one a person would: is this the right LENGTH? That needs the runtime
	// the metadata provider gave for the item, which lives outside the file,
	// so it is applied here rather than buried in the domain.
	if bad, ok := mediainfo.DurationImplausible(info, s.db.FileRuntime(ctx, rec.MediaItemID, fileID)); ok {
		q = quality.Quality{Source: quality.SourceUnknown, Resolution: info.ResolutionTier()}
		prov, conf = mediainfo.ProvenanceImplausible, mediainfo.ConfidenceNone
		s.log.Warn("probe: not trusting this file", "file", filepath.Base(rec.Path),
			"why", bad.Reason, "facts", info.Summary())
	} else if prov == mediainfo.ProvenanceImplausible {
		// Say it out loud, with the arithmetic in it. A file that quietly
		// stopped counting is worse than one that never counted: the item
		// goes back to being hunted and nobody knows why.
		self, _ := mediainfo.Implausible(info)
		s.log.Warn("probe: not trusting this file", "file", filepath.Base(rec.Path),
			"why", self.Reason, "facts", info.Summary())
	}

	if statedSource && prov != mediainfo.ProvenanceImplausible {
		// A person stated this file's source (a manual import of a rip).
		// Re-measuring refreshes the facts and the resolution; the source
		// stays theirs. Only proof the file is not what anything claims
		// sets it aside.
		q = quality.Quality{Source: rec.Quality.Source, Resolution: info.ResolutionTier()}
		prov, conf = mediainfo.ProvenanceManual, mediainfo.ConfidenceNone
	}
	if err := s.db.SetFileMediaInfo(ctx, fileID, info, prov, conf, now); err != nil {
		return err
	}
	if err := s.db.SetFileQualityFrom(ctx, fileID, q, prov, conf); err != nil {
		return err
	}
	s.log.Debug("probe: measured", "file", filepath.Base(rec.Path),
		"quality", q.String(), "provenance", string(prov), "facts", info.Summary())
	s.publishProbed(rec.FileID, rec.MediaItemID, rec.Path, prov, q.String())
	return nil
}

func (s *Service) publishProbed(fileID, itemID int64, path string, prov mediainfo.Provenance, q string) {
	s.publish(FileProbed{
		FileID: fileID, MediaItemID: itemID, Path: path,
		Provenance: string(prov), Quality: q,
	})
}

// ReprobeItem re-measures every video file of an item, ignoring the
// already-probed cache.
//
// The scan's cache is right for the sweep — re-reading 40 TB nightly to learn
// nothing would be its own outage — but it leaves no way back for a file whose
// probe went wrong for a reason outside the file: a permission monarr did not
// have when it looked, a mount that was not up, or a bug in a walker that has
// since been fixed. "Try again" has to be something a person can ask for.
//
// Returns how many files were queued (or probed inline, without a queue).
func (s *Service) ReprobeItem(ctx context.Context, itemID int64) (int, error) {
	records, err := s.db.FileQualityRecords(ctx, itemID)
	if err != nil {
		return 0, err
	}
	queued := 0
	for _, rec := range records {
		if !filename.IsVideo(rec.Path) {
			continue // a book's format is its extension; nothing to measure
		}
		if err := s.EnqueueProbe(ctx, rec.FileID); err != nil {
			s.log.Warn("reprobe: could not queue", "path", rec.Path, "err", err)
			continue
		}
		queued++
	}
	s.log.Info("reprobe: requested", "item", itemID, "files", queued)
	return queued, nil
}

// disbeliefLapsed reports whether a file was disbelieved for a reason that no
// longer holds: the length expected of it has since been corrected. Measured
// again it counts as here, and is not hunted a second time.
func (s *Service) disbeliefLapsed(ctx context.Context, rec sqlite.FileQuality) bool {
	if rec.Provenance != mediainfo.ProvenanceImplausible || !rec.Info.Measured() {
		return false
	}
	_, still := mediainfo.Check(rec.Info, s.db.FileRuntime(ctx, rec.MediaItemID, rec.FileID))
	return !still
}
