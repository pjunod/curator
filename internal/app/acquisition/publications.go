package acquisition

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pjunod/monarr/internal/app/pipeline"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// Publications are the import unit (pipeline contract v2, section 3.4): one
// per Runner generation, each with its own import, notify and cleanup
// lifecycle and a per-file outcome. A download row may have several (the
// completed one, a salvage, a late one).

// publicationManifest reads the manifest from the publication's own
// .runner-manifest.json, the commit marker of a publication directory (read
// without following a symlink, size-capped). A publication an earlier build
// recorded with a stored manifest body (a v1 delivery record, or the file as
// first read) falls back to that body when the file is gone, so it drains
// through its import and cleanup; nothing asks Runner for a v1 record any
// more. A directory with neither is not a publication yet: ok=false, and
// the next poll checks again.
func (s *Service) publicationManifest(pub sqlite.Publication) (ports.Manifest, bool, error) {
	raw, err := readManifestFile(pub.Path)
	switch {
	case err == nil:
		var m ports.Manifest
		if err := json.Unmarshal(raw, &m); err != nil {
			return m, false, fmt.Errorf("%w: %s is not a manifest: %v", errManifestInvalid, ports.ManifestFileName, err)
		}
		m.Source = "file"
		m, err = verifiedRecordedPublicationManifest(pub, m, false)
		if err != nil {
			return m, false, err
		}
		return m, true, nil
	case errors.Is(err, errManifestTooLarge):
		return ports.Manifest{}, false, fmt.Errorf("%w: %v", errManifestInvalid, err)
	case !errors.Is(err, os.ErrNotExist):
		return ports.Manifest{}, false, err
	}
	if pub.ManifestSource == "v1_record" || pub.ManifestSource == "file" {
		var m ports.Manifest
		if err := json.Unmarshal([]byte(pub.ManifestJSON), &m); err == nil && len(m.Files) > 0 {
			m.Source = pub.ManifestSource
			if err := verifyManifestShape(m, pub.Generation); err != nil {
				return m, false, fmt.Errorf("%w: %v", errManifestInvalid, err)
			}
			return m, true, nil
		}
	}
	return ports.Manifest{}, false, nil
}

// recordFileManifest stores the manifest an import or adoption read from
// the directory's .runner-manifest.json on a publication that had none
// (manifest_source 'none'), so the per-file cleanup's guard knows the
// directory must still carry it: a missing manifest file then stops the
// cleanup instead of letting it decide placed files without proof.
func (s *Service) recordFileManifest(ctx context.Context, pub sqlite.Publication, m ports.Manifest) error {
	if pub.ManifestSource != "none" || m.Source != "file" {
		return nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("publication manifest could not be encoded: %w", err)
	}
	if err := s.db.RecordPublicationFileManifest(ctx, pub.ID, string(raw), m.CrossVolume); err != nil {
		return fmt.Errorf("publication manifest could not be recorded: %w", err)
	}
	return nil
}

// errManifestInvalid is a manifest that says something impossible about
// itself (not JSON, unsafe paths, a digest that does not match its list):
// the publication can never be imported. Any other failure to read one (an
// I/O error, Runner briefly unreachable) is the environment's and waits.
var errManifestInvalid = errors.New("manifest refused")

// verifyManifestShape checks what a manifest says about itself, cheaply: a
// generation that matches the publication, safe relative paths, and a digest
// equal to the deployed algorithm over its own file list. It reads no bytes.
func verifyManifestShape(m ports.Manifest, generation string) error {
	if len(m.Files) == 0 {
		return fmt.Errorf("manifest lists no files")
	}
	if generation != "" && m.Generation != "" && m.Generation != generation {
		return fmt.Errorf("manifest generation %s does not match publication generation %s", m.Generation, generation)
	}
	for _, f := range m.Files {
		if !safeDeliveryRelativePath(f.Path) || f.Bytes < 0 {
			return fmt.Errorf("manifest file %q is not a safe relative path", f.Path)
		}
	}
	if m.Digest != "" {
		digest, err := ports.ManifestDigest(m.Files)
		if err != nil {
			return err
		}
		if digest != m.Digest {
			return fmt.Errorf("manifest digest %s does not match its file list (%s)", m.Digest, digest)
		}
	}
	return nil
}

// A copied (cross-volume) publication is verified against its manifest once,
// at import (contract section 2.5), and only the files Curator places: the
// placement copy hashes its stream against the manifest digest, and a
// same-filesystem link of a cross-volume file is hashed once
// (withCrossVolumePublication). A file Curator does not place is discarded or
// left unresolved without being read.

// enqueuePublicationImport offers one publication to the import workers.
func (s *Service) enqueuePublicationImport(ctx context.Context, dl sqlite.Download, cfg ports.ClientConfig, pubID int64) bool {
	return s.enqueuePublicationImportApproved(ctx, dl, cfg, pubID, false)
}

func (s *Service) enqueuePublicationImportApproved(ctx context.Context, dl sqlite.Download, cfg ports.ClientConfig, pubID int64, approved bool) bool {
	if deleted, e := s.db.DownloadDeletionRequested(ctx, dl.ID, dl.GenerationKey); e != nil || deleted {
		return false
	}

	if s.ImportRunning(dl.ID) {
		return false
	}
	if approved {
		// A person's explicit retry starts the publication over: no counted
		// attempts, no deadline until it starts again.
		if err := s.db.ResetPublicationForRetry(ctx, pubID); err != nil {
			return false
		}
	}
	if a, err := s.db.GetImportAttempt(ctx, dl.ID, dl.GenerationKey); err == nil && (a.Outcome == "completed" || approved) {
		pub, err := s.db.GetPublication(ctx, pubID)
		if err != nil {
			return false
		}
		// A row that already imported one publication (a salvage arriving
		// after the completed one, or the reverse) imports the next in a
		// fresh attempt epoch. So does a person's Resolve selection: it is an
		// explicit retry, and the epoch that left the file unresolved may
		// still hold that file's stage.
		if _, err := s.beginImportRetry(ctx, dl, pub.Kind); err != nil {
			s.log.Debug("publication import could not open a new attempt", "download", dl.ID, "err", err)
			return false
		}
	}
	return s.enqueueImportJobFor(ctx, dl, cfg, importJob{publicationID: pubID, approved: approved}, true)
}

// publicationImportKey marks an import run for a publication: the caller,
// not importDownloadFiles, writes its history and its notification, in the
// publication's completing transaction.
type publicationImportKey struct{}

func publicationImport(ctx context.Context) bool {
	v, _ := ctx.Value(publicationImportKey{}).(bool)
	return v
}

// runPublicationImport imports one publication file by file and records the
// outcome of every file (contract section 3.4).
func (s *Service) runPublicationImport(ctx context.Context, dl sqlite.Download, cfg ports.ClientConfig, pubID int64, approved bool) (err error) {
	pub, err := s.db.GetPublication(ctx, pubID)
	if err != nil {
		return err
	}
	if pub.DownloadID != dl.ID || (pub.State != "discovered" && pub.State != "importing" && (!approved || pub.State != "import_failed")) {
		return nil
	}
	// The publication must sit under a configured completed root on the
	// storage that root was recorded on: an unmounted share is an empty
	// directory, not a missing payload. Checked before anything is read.
	if roots, err := s.completedRoots(ctx, nil); err == nil {
		if _, _, err := deliveryRootAndRelative(pub.Path, roots); err != nil {
			// A configuration or mount problem, not the payload's: it waits,
			// held, until the completed roots cover it again.
			s.holdPublication(ctx, &dl, pub, "outside the configured completed roots: "+err.Error())
			return err
		}
	}
	if err := s.checkStorageIdentity(ctx, pub.Path); err != nil {
		s.holdPublication(ctx, &dl, pub, err.Error())
		return err
	}
	m, ok, err := s.publicationManifest(pub)
	if err != nil {
		if errors.Is(err, errManifestInvalid) {
			s.endPublication(ctx, dl, cfg, pub, nil, err.Error())
		} else {
			s.holdPublication(ctx, &dl, pub, "manifest unreadable for now: "+err.Error())
		}
		return err
	}
	if !ok {
		// Runner writes the manifest last; a short wait is a publication
		// mid-publish. Past noManifestGrace it is a hold, shown like any
		// other, still checked (on the retry ladder).
		if time.Since(pub.DiscoveredAt) > noManifestGrace {
			// A hold for this reason is not forever: Runner that has not
			// written it in six hours is not going to, and the want is
			// grabbed again.
			if pub.Held() && !pub.HeldSince.IsZero() && strings.HasPrefix(pub.Error, noManifestReasonPrefix) && time.Since(pub.HeldSince) > noManifestHoldLimit {
				s.endPublicationForRegrab(ctx, &dl, pub, fmt.Sprintf("no %s after %s; Runner never finished publishing", ports.ManifestFileName, noManifestHoldLimit))
				return nil
			}
			s.holdPublication(ctx, &dl, pub, fmt.Sprintf("%s%s; waiting for Runner to finish publishing", noManifestReasonPrefix, noManifestGrace))
		}
		return nil
	}
	files := make([]sqlite.PublicationFile, 0, len(m.Files))
	for _, f := range m.Files {
		pf := sqlite.PublicationFile{Path: f.Path, Bytes: f.Bytes, SHA256: f.SHA256}
		// Before any of it is read: cleanup knows by this that the file it
		// removes is the one this import dealt with.
		if info, e := os.Lstat(filepath.Join(pub.Path, filepath.FromSlash(f.Path))); e == nil && info.Mode().IsRegular() && info.Size() == f.Bytes {
			pf.SourceGeneration = deliveryFileGeneration(info)
		}
		files = append(files, pf)
	}
	if err := s.recordFileManifest(ctx, pub, m); err != nil {
		s.holdPublication(ctx, &dl, pub, err.Error())
		return err
	}
	if err := s.db.SeedPublicationFiles(ctx, pub.ID, files); err != nil {
		return err
	}
	// ManualApproval is honoured on this path (contract section 6): the row
	// waits for a person, and approving it imports this publication.
	if !approved && s.placementOutstanding(ctx, dl, pub) {
		// A person's placement of this publication's files is their approval:
		// a pass after a failure or a restart carries it out.
		approved = true
	}
	if cfg.ManualApproval && !approved {
		if pub.Kind == "completed" && dl.State != "awaiting_import" {
			s.advance(ctx, &dl, "awaiting_import", 1, "", stepAwaiting, "held for your approval before import")
		}
		return nil
	}
	item, err := s.db.GetMediaItemFull(ctx, dl.MediaItemID)
	if err != nil {
		return err
	}
	if pub.Kind == "completed" {
		s.startRunnerDoneTiming(ctx, dl)
	}
	failedAttempts, err := s.db.StartPublicationImport(ctx, pub.ID)
	if err != nil {
		return err
	}
	if failedAttempts >= sqlite.MaxPublicationImportAttempts {
		reason := fmt.Sprintf("attempts: %d import attempts failed on the payload (last: %s)", failedAttempts, orNone(pub.Error))
		s.endPublication(ctx, dl, cfg, pub, &m, reason)
		return fmt.Errorf("publication %d: %s", pub.ID, reason)
	}
	// Any error that leaves the publication in importing (a persistence
	// outage after files were placed, say) puts it back to discovered with
	// the error, so the poll offers it again; placements already committed
	// are reused, and its six-hour deadline (from this import's start) is
	// what ends it.
	defer func() {
		if err == nil {
			return
		}
		bg := context.WithoutCancel(ctx)
		if cur, gerr := s.db.GetPublication(bg, pub.ID); gerr == nil && cur.State == "importing" {
			if s.interruptedByCurator(ctx, dl, err) {
				s.returnInterruptedPublication(bg, &dl, pub, err.Error())
			} else {
				s.returnPublication(bg, &dl, pub, err.Error(), false)
			}
		}
	}()
	if pub.Kind == "completed" && dl.State != "importing" && !pub.Held() {
		dl.ImportPath, dl.SavePath = pub.Path, pub.RemotePath
		s.advance(ctx, &dl, "importing", 1, "", stepImporting, "importing publication "+filepath.Base(pub.Path))
	}
	// What to place: the media of the item's kind, not samples; or exactly
	// what a person selected in Resolve.
	// A file an earlier attempt (or a migrated v1 receipt) already resolved is
	// not offered again: only the rest is imported (plan M2 test (n)).
	resolved := map[string]bool{}
	if rows, err := s.db.ListPublicationFiles(ctx, pub.ID); err == nil {
		for _, r := range rows {
			if r.Outcome == "placed" || r.Outcome == "discarded" {
				resolved[r.Path] = true
			}
		}
	}
	var selected []string
	byAbs := map[string]ports.ManifestFile{}
	for _, f := range m.Files {
		abs := filepath.Clean(filepath.Join(pub.Path, filepath.FromSlash(f.Path)))
		byAbs[abs] = f
		if deliveryImportablePath(item.Kind, f.Path) && !isReleaseSample(f.Path) && !resolved[f.Path] {
			selected = append(selected, abs)
		}
	}
	manual := dl.Intent == GrabIntentManualAdditional
	// A person's episode choices hold for every attempt, approved or not: a
	// retry after a failure must not fall back to the name.
	episodeTargets := handoffEpisodeTargets(dl.Handoff)
	for i := len(dl.Handoff) - 1; i >= 0; i-- {
		entry := dl.Handoff[i]
		if entry.Step != stepManualQueued || len(entry.Paths) == 0 {
			continue
		}
		var mine []string
		for _, p := range entry.Paths {
			if _, ok := byAbs[filepath.Clean(p)]; ok {
				mine = append(mine, filepath.Clean(p))
			}
		}
		// An approved run imports exactly the newest selection; so does any
		// run when that selection is a person's placement of this
		// publication's files (a pass after a failure, a restart, or a
		// fresh attempt epoch after a refused plan).
		if approved || len(mine) > 0 {
			selected, manual = mine, true
		}
		break
	}
	if len(selected) == 0 {
		// Everything importable is already resolved, or there is nothing to
		// import (samples and sidecars only): settle it. With nothing in the
		// library completePublication ends it import_failed and grabs again.
		sidecars, err := s.publicationSidecars(ctx, item, pub, m, ImportResult{})
		if err != nil {
			s.holdPublication(ctx, &dl, pub, "the library cannot take a subtitle now: "+err.Error())
			return err
		}
		return s.completePublication(ctx, dl, cfg, item, pub, m, nil, ImportResult{}, &precedence{dl: dl, decided: map[string]precedenceVerdict{}}, sidecars, "")
	}
	// The files to import must be the ones the manifest names, by stat (a
	// missing or resized file is a publication that does not match its
	// manifest: it cannot be imported, and its want is grabbed again).
	for _, abs := range selected {
		info, statErr := os.Lstat(abs)
		switch {
		case statErr != nil && !errors.Is(statErr, os.ErrNotExist):
			return statErr
		case statErr != nil:
			reason := fmt.Sprintf("%v: %s is missing", errPayloadMismatch, abs)
			s.endPublication(ctx, dl, cfg, pub, &m, reason)
			return fmt.Errorf("%w: %s is missing", errPayloadMismatch, abs)
		case !info.Mode().IsRegular() || info.Size() != byAbs[abs].Bytes:
			reason := fmt.Sprintf("%v: %s is %d bytes, the manifest says %d", errPayloadMismatch, abs, info.Size(), byAbs[abs].Bytes)
			s.endPublication(ctx, dl, cfg, pub, &m, reason)
			return fmt.Errorf("%w: %s", errPayloadMismatch, reason)
		}
	}
	ictx, err := s.ensureImportContext(ctx, dl)
	if err != nil {
		return err
	}
	ictx = context.WithValue(ictx, publicationImportKey{}, true)
	ictx = withManualEpisodeTargets(ictx, episodeTargets)
	// Placements record which Runner generation they came from, so a resumed
	// import reuses only its own publication's committed placements.
	ictx = withAcceptedPublicationGeneration(ictx, pub.Generation)
	// Hash once: the manifest digest is the authority for every file's bytes;
	// the placement proves its copy against it as it writes.
	digests := make(map[string]string, len(m.Files))
	for abs, f := range byAbs {
		if f.SHA256 != "" {
			digests[abs] = f.SHA256
		}
	}
	ictx = withExpectedSourceDigests(ictx, digests)
	sizes := make(map[string]int64, len(m.Files))
	for abs, f := range byAbs {
		sizes[abs] = f.Bytes
	}
	ictx = withExpectedSourceSizes(ictx, sizes)
	if pub.CrossVolume || m.CrossVolume {
		ictx = withCrossVolumePublication(ictx)
	}
	prec := &precedence{dl: dl, decided: map[string]precedenceVerdict{}}
	if !manual {
		ictx = context.WithValue(ictx, precedenceKey{}, prec)
	} else {
		ictx = context.WithValue(ictx, precedenceKey{}, &precedence{dl: dl, decided: map[string]precedenceVerdict{}, recordOnly: true})
		prec = ictx.Value(precedenceKey{}).(*precedence)
	}
	result, importErr := s.importDownloadFiles(ictx, dl, pub.Path, selected, manual)
	if importErr != nil && errors.Is(importErr, sqlite.ErrImportPlanChanged) && !errors.Is(importErr, context.Canceled) {
		// The attempt epoch was sealed by an earlier attempt that never
		// completed (an older build's selection, a crash mid-import): its
		// plan cannot bind this one, and the same epoch would refuse every
		// retry ("explicit retry required") forever. As a stage is scratch
		// (ADR 0026 decision 18), so is the uncommitted plan: the next attempt
		// opens a fresh epoch. The return is counted, so the attempt cap
		// bounds it.
		reason := importErr.Error()
		if _, err := s.beginImportRetry(context.WithoutCancel(ctx), dl, pub.Kind); err != nil {
			reason += "; a fresh attempt could not be opened yet: " + err.Error()
		} else {
			reason += "; the next attempt starts a fresh epoch"
		}
		s.returnPublication(ctx, &dl, pub, reason, true)
		return importErr
	}
	if importErr != nil && (errors.Is(importErr, context.Canceled) || errors.Is(importErr, ErrImportControl)) {
		if s.interruptedByCurator(ctx, dl, importErr) {
			s.returnInterruptedPublication(ctx, &dl, pub, importErr.Error())
		} else {
			s.returnPublication(ctx, &dl, pub, importErr.Error(), false)
		}
		return importErr
	}
	if importErr != nil && missingLibraryDestination(importErr, item, dl.CopyID) {
		s.holdPublication(ctx, &dl, pub, "Library destination is missing. Restore or assign the folder, then retry import. "+importErr.Error())
		return importErr
	}
	if importErr != nil && errors.Is(importErr, ErrImportBlocked) {
		// The environment, not the payload: it waits, held, offered again on
		// the retry ladder; no deadline ends it while this is its last stop.
		s.holdPublication(ctx, &dl, pub, importErr.Error())
		return importErr
	}
	if importErr != nil && !errors.Is(importErr, ErrNoFilesImported) {
		switch {
		case errors.Is(importErr, errPayloadMismatch):
			// The bytes are not the ones Runner's manifest names: this
			// publication cannot be imported. What it already placed is
			// recorded; the want is grabbed again.
			s.endPublication(ctx, dl, cfg, pub, &m, importErr.Error())
		case errors.Is(importErr, errPlacementConflict):
			// The library moved under this placement: counted and spaced on
			// the retry ladder; committed placements are reused next time.
			s.returnPublication(ctx, &dl, pub, importErr.Error(), true)
		default:
			// Anything else (a busy database, an I/O error) is not counted;
			// the poll offers it again and its deadline bounds it.
			s.returnPublication(ctx, &dl, pub, importErr.Error(), false)
		}
		return importErr
	}
	// Subtitles go in with their video, in this import, before Cinema is
	// told (the notification is written by completePublication). A library
	// that cannot take one leaves the publication discovered; the next poll
	// retries, reusing the committed media placements.
	sidecars, err := s.publicationSidecars(ictx, item, pub, m, result)
	if err != nil {
		s.holdPublication(ctx, &dl, pub, "the library cannot take a subtitle now: "+err.Error())
		return err
	}
	return s.completePublication(ictx, dl, cfg, item, pub, m, selected, result, prec, sidecars, "")
}

// publicationSidecars decides the publication's non-media files: subtitles
// placed beside the video this import (or an earlier attempt) placed, the
// rest discarded. Files an earlier attempt resolved keep their outcome.
func (s *Service) publicationSidecars(ctx context.Context, item domain.MediaItem, pub sqlite.Publication, m ports.Manifest, result ImportResult) (map[string]sidecarDecision, error) {
	done, placed := map[string]bool{}, map[string]string{}
	if rows, err := s.db.ListPublicationFiles(ctx, pub.ID); err == nil {
		for _, r := range rows {
			if r.Outcome == "placed" || r.Outcome == "discarded" {
				done[r.Path] = true
			}
			if r.Outcome == "placed" {
				placed[r.Path] = r.LibraryPath
			}
		}
	} else {
		return nil, err
	}
	fresh := map[string]bool{}
	for _, o := range result.Files {
		if !o.Imported {
			continue
		}
		if rel, err := filepath.Rel(pub.Path, o.SourcePath); err == nil && filepath.IsLocal(rel) {
			placed[filepath.ToSlash(rel)] = o.Path
			fresh[filepath.ToSlash(rel)] = true
		}
	}
	return s.decidePublicationSidecars(ctx, item, pub, m, placed, done, fresh)
}

// A missing source is handled by manifest verification. A missing library
// path keeps the published source available for an operator to recover.
func missingLibraryDestination(err error, item domain.MediaItem, copyID int64) bool {
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || !errors.Is(pathErr, os.ErrNotExist) {
		return false
	}
	dest := item.Path
	for _, c := range item.Copies {
		if c.ID == copyID && c.Path != "" {
			dest = c.Path
			break
		}
	}
	return filepath.IsAbs(dest) && within(dest, pathErr.Path)
}

// noManifestGrace is how long a publication directory may lack its
// manifest (Runner writes it last) before the wait is a visible hold.
const noManifestGrace = 30 * time.Minute

// noManifestHoldLimit is how long a publication may be held for its missing
// manifest before it is ended and its want grabbed again.
const noManifestHoldLimit = sqlite.DeadlinePublication

// noManifestReasonPrefix starts the hold reason of a missing manifest.
var noManifestReasonPrefix = "no " + ports.ManifestFileName + " after "

// stepImportHeld is the handoff step of a publication the environment holds.
const stepImportHeld = "import_held"

// holdPublication holds a publication for the environment (it waits; see
// HoldPublicationForEnvironment) and, when the hold begins, records it once:
// the download row shows it and History has one row. Retries the hold keeps
// back record nothing more.
func (s *Service) holdPublication(ctx context.Context, dl *sqlite.Download, pub sqlite.Publication, reason string) {
	bg := context.WithoutCancel(ctx)
	started, err := s.db.HoldPublicationForEnvironment(bg, pub.ID, reason)
	if err != nil {
		s.log.Warn("publication hold not recorded", "publication", pub.ID, "err", err)
		return
	}
	if !started {
		return
	}
	s.log.Warn("publication held for the environment; it is retried on the ladder", "publication", pub.ID, "reason", reason)
	if pub.Kind == "completed" && dl.ID != 0 && dl.State != "imported" && dl.State != "notified" {
		s.advance(bg, dl, dlStateOr(*dl, pub, "downloaded"), dl.Progress, "import held: "+reason, stepImportHeld, "publication "+filepath.Base(pub.Path)+" held: "+reason)
	}
	_ = s.db.AddHistory(bg, "import_held", dl.MediaItemID, dl.ReleaseTitle, map[string]any{"publication": pub.Path, "reason": reason})
}

// interruptedByCurator reports whether an import stopped only because Curator
// stopped working it (shutdown, drain): its context was cancelled (wherever
// the cancellation surfaced), and the
// durable attempt shows no operator cancellation (ADR 0025: an operator's
// cancel is recorded on the attempt before the worker is signalled).
func (s *Service) interruptedByCurator(ctx context.Context, dl sqlite.Download, importErr error) bool {
	cancelled := errors.Is(importErr, context.Canceled) || ctx.Err() != nil
	if !cancelled || errors.Is(importErr, ErrImportControl) {
		return false
	}
	local, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	a, err := s.db.GetImportAttempt(local, dl.ID, dl.GenerationKey)
	return err == nil && a.Outcome == ""
}

// returnInterruptedPublication puts an import Curator itself stopped back to
// discovered without charging the stop to it: uncounted, and with a fresh
// deadline on its next start, so the overdue sweep cannot end it as stalled
// before it resumes (download 3523, 2026-12-09: a finished 61 GB stage was
// discarded and the title grabbed again).
func (s *Service) returnInterruptedPublication(ctx context.Context, dl *sqlite.Download, pub sqlite.Publication, reason string) {
	wasHeld, err := s.db.ReturnInterruptedPublication(context.WithoutCancel(ctx), pub.ID, reason)
	if err != nil {
		s.log.Warn("interrupted publication could not be returned", "publication", pub.ID, "err", err)
		return
	}
	s.publicationReturned(ctx, dl, pub, reason, wasHeld)
}

// returnPublication puts an interrupted import back to discovered (counted on
// the retry ladder when it failed on the payload, else uncounted). A hold it
// was in is over: that is recorded once, and the stale "import held:" error
// leaves the download row.
func (s *Service) returnPublication(ctx context.Context, dl *sqlite.Download, pub sqlite.Publication, reason string, counted bool) {
	bg := context.WithoutCancel(ctx)
	var wasHeld bool
	var err error
	if counted {
		wasHeld, err = s.db.RequeueFailedPublicationAttempt(bg, pub.ID, reason)
	} else {
		wasHeld, err = s.db.ReturnPublicationUncounted(bg, pub.ID, reason)
	}
	if err != nil {
		s.log.Warn("publication could not be returned", "publication", pub.ID, "err", err)
		return
	}
	s.publicationReturned(ctx, dl, pub, reason, wasHeld)
}

// publicationReturned records, once, that a returned publication's hold ended.
func (s *Service) publicationReturned(ctx context.Context, dl *sqlite.Download, pub sqlite.Publication, reason string, wasHeld bool) {
	bg := context.WithoutCancel(ctx)
	if !wasHeld {
		return
	}
	_ = s.db.AddHistory(bg, "import_hold_cleared", dl.MediaItemID, dl.ReleaseTitle, map[string]any{"publication": pub.Path, "held_since": pub.HeldSince.UnixMilli()})
	if pub.Kind == "completed" && dl.ID != 0 {
		if cur, gerr := s.db.GetDownload(bg, dl.ID); gerr == nil && strings.HasPrefix(cur.Error, "import held:") {
			s.advance(bg, &cur, cur.State, cur.Progress, "", stepImportHeld, "hold ended; retrying: "+reason)
			dl.Error, dl.Handoff = cur.Error, cur.Handoff
		}
	}
}

// endPublication ends a publication whose import cannot finish (out of
// attempts on the payload, past its deadline, files that do not match the
// manifest, a manifest that is impossible). Whatever it already placed is
// recorded, its subtitles placed and Cinema notified, exactly as a finished
// import; every other file is discarded with the reason; and the want is
// grabbed again (only what is still wanted). Without a usable manifest
// nothing can be recorded and it ends with a grab alone.
func (s *Service) endPublication(ctx context.Context, dl sqlite.Download, cfg ports.ClientConfig, pub sqlite.Publication, m *ports.Manifest, reason string) {
	ctx = context.WithoutCancel(ctx)
	if m == nil {
		mm, ok, err := s.publicationManifest(pub)
		switch {
		case err != nil && !errors.Is(err, errManifestInvalid):
			// Not knowing what it placed is not a reason to forget it: wait.
			s.holdPublication(ctx, &dl, pub, "ending it needs its manifest, unreadable for now: "+err.Error())
			return
		case err == nil && ok:
			m = &mm
		}
	}
	if m == nil {
		// No manifest at all (malformed, or never written): nothing of it can
		// have been placed from a manifest; it ends with a grab alone.
		s.endPublicationForRegrab(ctx, &dl, pub, reason)
		return
	}
	item, err := s.db.GetMediaItemFull(ctx, dl.MediaItemID)
	if err != nil {
		s.holdPublication(ctx, &dl, pub, "ending it needs its title, unreadable for now: "+err.Error())
		return
	}
	files := make([]sqlite.PublicationFile, 0, len(m.Files))
	for _, f := range m.Files {
		files = append(files, sqlite.PublicationFile{Path: f.Path, Bytes: f.Bytes, SHA256: f.SHA256})
	}
	if err := s.recordFileManifest(ctx, pub, *m); err != nil {
		s.holdPublication(ctx, &dl, pub, err.Error())
		return
	}
	if err := s.db.SeedPublicationFiles(ctx, pub.ID, files); err != nil {
		s.log.Warn("publication could not be ended", "publication", pub.ID, "err", err)
		return
	}
	var result ImportResult
	var selected []string
	for _, f := range m.Files {
		abs := filepath.Clean(filepath.Join(pub.Path, filepath.FromSlash(f.Path)))
		if !deliveryImportablePath(item.Kind, f.Path) || isReleaseSample(f.Path) {
			continue
		}
		selected = append(selected, abs)
		placements, err := s.db.CommittedImportPlacements(ctx, dl.ID, dl.GenerationKey, abs)
		if err != nil {
			s.holdPublication(ctx, &dl, pub, "ending it needs its placements, unreadable for now: "+err.Error())
			return
		}
		for _, p := range placements {
			if p.SourcePayloadGeneration != pub.Generation {
				continue
			}
			intact, err := committedPlacementIntact(ctx, p)
			if err != nil {
				// The library cannot say whether it holds this placement: a
				// file Curator placed is never recorded discarded on a guess.
				s.holdPublication(ctx, &dl, pub, "ending it needs to check "+p.Target+": "+err.Error())
				return
			}
			if !intact {
				continue
			}
			result.Files = append(result.Files, FileOutcome{Name: filepath.Base(abs), SourcePath: abs, Imported: true, Path: p.Target, PlacementID: p.ID})
			result.Imported++
			break
		}
	}
	if bound, err := s.ensureImportContext(ctx, dl); err == nil {
		ctx = bound
	}
	sidecars, err := s.publicationSidecars(ctx, item, pub, *m, result)
	if err != nil {
		sidecars = nil // a library that cannot take a subtitle now: not kept
	}
	prec := &precedence{dl: dl, decided: map[string]precedenceVerdict{}}
	if err := s.completePublication(ctx, dl, cfg, item, pub, *m, selected, result, prec, sidecars, reason); err != nil {
		s.log.Warn("publication could not be ended", "publication", pub.ID, "err", err)
	}
}

// endPublicationForRegrab ends a publication Curator could not import
// (stalled, or out of attempts) as import_failed and grabs its wantables
// again: a typed terminal that needs no one. A salvage publication ends
// without a grab (its row already failed and was replaced).
func (s *Service) endPublicationForRegrab(ctx context.Context, dl *sqlite.Download, pub sqlite.Publication, reason string) {
	ok, err := s.db.EndPublicationForRegrab(context.WithoutCancel(ctx), pub.ID, reason, *dl)
	if err != nil || !ok {
		if err != nil {
			s.log.Warn("publication could not be ended", "publication", pub.ID, "err", err)
		}
		return
	}
	s.log.Warn("publication import ended; its wantables are grabbed again", "publication", pub.ID, "reason", reason)
	if pub.Kind == "completed" && dl.State != "imported" && dl.State != "notified" {
		s.advance(context.WithoutCancel(ctx), dl, "failed", dl.Progress, "publication import_failed: "+reason, stepFailed, "publication "+pub.Path+" import_failed: "+reason+"; grabbing again")
	}
	_ = s.db.AddHistory(context.WithoutCancel(ctx), "import_failed", dl.MediaItemID, dl.ReleaseTitle, map[string]any{"reason": reason, "publication": pub.Path, "regrab": pub.Kind == "completed"})
}

// dlStateOr keeps a salvage's row state; a completed publication's row uses
// the given state.
func dlStateOr(dl sqlite.Download, pub sqlite.Publication, state string) string {
	if pub.Kind != "completed" {
		return dl.State
	}
	return state
}

// completePublication turns the importer's per-file result into the
// publication's per-file outcomes and records them, the publication's state,
// the row's advance, the history row and the notification in one write.
func (s *Service) completePublication(ctx context.Context, dl sqlite.Download, cfg ports.ClientConfig, item domain.MediaItem,
	pub sqlite.Publication, m ports.Manifest, selected []string, result ImportResult, prec *precedence, sidecars map[string]sidecarDecision, ended string) error {
	outcomes := map[string]FileOutcome{}
	for _, f := range result.Files {
		outcomes[filepath.Clean(f.SourcePath)] = f
	}
	// A file this attempt did not select keeps the outcome an earlier
	// attempt (or a person in Resolve) already recorded for it.
	prior := map[string]sqlite.PublicationFile{}
	if rows, err := s.db.ListPublicationFiles(ctx, pub.ID); err == nil {
		for _, r := range rows {
			prior[r.Path] = r
		}
	}
	selectedSet := map[string]bool{}
	for _, p := range selected {
		selectedSet[p] = true
	}
	var files []sqlite.PublicationFile
	var supersede []sqlite.SupersedeWrite
	// Every file gets a final outcome here (design principle 6): nothing is
	// left for a person. held counts the importable media the library now
	// holds for this publication (placed now or before, or already present
	// as a duplicate or a newer attempt's file).
	placed, held := 0, 0
	var refusals []string
	// blocked counts refusals about what the library already holds at the
	// destination; other counts every other refusal. Only a publication
	// refused for library reasons alone skips the next grab.
	blocked, other := 0, 0
	for _, f := range m.Files {
		abs := filepath.Clean(filepath.Join(pub.Path, filepath.FromSlash(f.Path)))
		pf := sqlite.PublicationFile{Path: f.Path, Bytes: f.Bytes, SHA256: f.SHA256}
		verdict := prec.decided[abs]
		pf.WantableID = verdict.wantable
		o, attempted := outcomes[abs]
		before, known := prior[f.Path]
		side, isSidecar := sidecars[f.Path]
		media := deliveryImportablePath(item.Kind, f.Path) && !isReleaseSample(f.Path)
		switch {
		case !selectedSet[abs] && isSidecar:
			// Decided by this import: a subtitle placed with its video, or a
			// file Curator does not keep.
			pf.Outcome, pf.DiscardReason, pf.Reason, pf.LibraryPath = side.outcome, side.discardReason, side.reason, side.libraryPath
			if side.outcome == "placed" {
				pf.PlacedSHA256 = f.SHA256
			}
		case !selectedSet[abs] && known && (before.Outcome == "placed" || before.Outcome == "discarded"):
			pf = before
			if media && (before.Outcome == "placed" || before.DiscardReason == "duplicate" || before.DiscardReason == "superseded") {
				held++
			}
		case !selectedSet[abs]:
			switch {
			case isReleaseSample(f.Path):
				pf.Outcome, pf.DiscardReason, pf.Reason = "discarded", "rejected", "release sample"
			case deliveryImportablePath(item.Kind, f.Path) && prec.recordOnly:
				// A person chose which files this import places (manual
				// approval, a manual import): the rest wait for that person,
				// who asked to decide.
				pf.Outcome, pf.Reason = "unresolved", "not selected for import; place or discard it in Resolve"
			case deliveryImportablePath(item.Kind, f.Path):
				pf.Outcome, pf.DiscardReason, pf.Reason = "discarded", "rejected", "not selected for this import; not kept"
			default:
				pf.Outcome, pf.DiscardReason, pf.Reason = "discarded", "rejected", "not media of this item's kind; not kept"
			}
		case !attempted && ended != "":
			pf.Outcome, pf.DiscardReason, pf.Reason = "discarded", "rejected", "not imported ("+ended+"); not kept"
		case !attempted:
			pf.Outcome, pf.DiscardReason, pf.Reason = "discarded", "rejected", "the import did not place it; not kept"
		case o.Imported:
			pf.Outcome, pf.LibraryPath, pf.PlacedSHA256 = "placed", o.Path, f.SHA256
			placed++
			held++
			if verdict.wantable != "" {
				supersede = append(supersede, sqlite.SupersedeWrite{WantableID: verdict.wantable, LibraryPath: o.Path})
			}
		case verdict.kind == "superseded":
			pf.Outcome, pf.DiscardReason, pf.Reason = "discarded", "superseded", verdict.reason
			held++
		case duplicateRefusal(o.Reason):
			pf.Outcome, pf.DiscardReason, pf.Reason = "discarded", "duplicate", o.Reason
			held++
		default:
			// The importer could not say where it belongs (an obfuscated name
			// with no episode mapping, an unknown episode, an allowlist miss):
			// not kept; if nothing of the publication is in the library, its
			// want is grabbed again below.
			pf.Outcome, pf.DiscardReason, pf.Reason = "discarded", "rejected", o.Reason
			if len(refusals) < 3 {
				refusals = append(refusals, f.Path+": "+o.Reason)
			}
			if media && o.LibraryBlocked {
				blocked++
			} else if media {
				other++
			}
		}
		files = append(files, pf)
	}
	w := sqlite.PublicationImportWrite{PublicationID: pub.ID, Files: files, Supersede: supersede, DownloadID: dl.ID}
	now := time.Now().UnixMilli()
	detail := fmt.Sprintf("imported %d file(s) from publication %s", placed, filepath.Base(pub.Path))
	if skipped := result.Skipped(); len(skipped) > 0 {
		detail += fmt.Sprintf("; %d not placed — %s", len(skipped), result.reasons(3))
	}
	if ended != "" && pub.Kind == "completed" {
		// An import that could not finish (out of attempts, past its
		// deadline, a payload that does not match its manifest): what it
		// placed is recorded and notified like any import; the rest of the
		// want is grabbed again (the grab worker skips what is no longer
		// wanted).
		w.RegrabWantables = dl.WantableIDs
	}
	if held == 0 {
		// The publication gave the library nothing: a typed failure whose
		// next step is the next grab, never a person.
		w.State = "import_failed"
		switch {
		case ended != "":
			w.Error = ended
		case len(refusals) > 0:
			w.Error = nothingImportable + strings.Join(refusals, "; ")
		default:
			w.Error = nothingImportable + "the publication holds no media of this item (samples and sidecars only)"
		}
		// What the library holds at the destination refused every file:
		// any other release meets the same verdict, so grabbing one now only
		// burns the indexer's allowance (the nightly Good Trouble loop of
		// 2026-11-19..25). The want stays wanted; the ordinary searches, under
		// the regrab budget, try again once the library has changed.
		libraryBlocked := ended == "" && blocked > 0 && other == 0
		regrab := pub.Kind == "completed" && !libraryBlocked
		if pub.Kind == "completed" {
			w.DownloadState, w.DownloadError = "failed", importFailedPrefix+w.Error
			next := "; grabbing again"
			if libraryBlocked {
				w.DownloadError = importFailedPrefix + libraryBlocksDestination + w.Error
				next = "; not grabbing again: the library blocks this destination"
				w.RegrabWantables = nil
			} else {
				w.RegrabWantables = dl.WantableIDs
			}
			w.Handoff = &sqlite.HandoffEntry{Step: stepFailed, At: now, Detail: detail + "; " + w.Error + next}
		}
		w.History = append(w.History, sqlite.HistoryWrite{Type: "import_failed", MediaItemID: dl.MediaItemID, ReleaseTitle: dl.ReleaseTitle,
			Data: map[string]any{"reason": w.Error, "publication": pub.Path, "placed": placed, "regrab": regrab, "libraryBlocked": libraryBlocked}})
	} else {
		w.State = "imported"
		if ended != "" {
			w.Error = "partly imported: " + ended
			detail += "; the rest was not imported (" + ended + "); grabbing what is still wanted"
		}
		if pub.Kind == "completed" {
			w.DownloadState = "imported"
			if placed == 0 && ended == "" {
				detail = "nothing placed: every file is already present at equal or better quality, or superseded"
			}
			w.Handoff = &sqlite.HandoffEntry{Step: stepImported, At: now, Detail: detail}
			w.TimingEnds = append(w.TimingEnds, sqlite.TimingStart{Kind: pipeline.RunnerDoneToImport, Transfer: pipeline.Key(dl.Transfer, dl.ID)})
		}
	}
	var event *ImportCompleted
	if placed > 0 {
		e := importedEvent(item, dl, result)
		e.PublicationID = pub.ID
		event = &e
		w.History = append(w.History, sqlite.HistoryWrite{Type: "imported", MediaItemID: item.ID, ReleaseTitle: dl.ReleaseTitle,
			Data: map[string]any{"files": result.Imported, "upgrade": result.Upgraded, "publication": pub.Path, "kind": pub.Kind}})
		generation := pub.Generation
		if generation == "" {
			generation = fmt.Sprintf("publication-%d", pub.ID)
		}
		outbox, starts, err := s.importOutbox(ctx, e, generation)
		if err != nil {
			return err
		}
		w.Outbox, w.TimingStarts = outbox, starts
	}
	if pub.LastStop == "environment" { // as read: held, or retried after a hold
		w.History = append(w.History, sqlite.HistoryWrite{Type: "import_hold_cleared", MediaItemID: dl.MediaItemID, ReleaseTitle: dl.ReleaseTitle,
			Data: map[string]any{"publication": pub.Path, "held_since": pub.HeldSince.UnixMilli()}})
	}
	disposition, _ := ctx.Value(activityDispositionContext{}).(bool)
	if disposition {
		w.DownloadState = ""
		w.DownloadError = ""
		w.Handoff = nil
		w.RegrabWantables = nil
		w.History = []sqlite.HistoryWrite{{Type: "job_files_resolved", MediaItemID: dl.MediaItemID, ReleaseTitle: dl.ReleaseTitle, Data: map[string]any{"downloadId": dl.ID, "generation": dl.GenerationKey, "transfer": dl.Transfer, "publicationId": pub.ID, "placed": placed, "message": "Installed files preserved; remaining job files selected for deletion"}}}
	}
	if err := s.db.CompletePublicationImport(ctx, w); err != nil {
		if errors.Is(err, sqlite.ErrPublicationMoved) {
			s.log.Info("publication moved on before this import completed; nothing written", "publication", pub.ID)
			return nil
		}
		return err
	}
	if disposition {
		return nil
	}
	if event != nil {
		s.publish(*event)
		s.InvalidateWanted()
	}
	if w.State == "imported" {
		// Only a completed publication decides the row: a salvage imports
		// under a row that stays failed (contract section 3.1).
		closeAttempt := func() error { return s.completeBoundImport(ctx, detail) }
		if pub.Kind != "completed" {
			closeAttempt = func() error { return s.settleBoundImport(ctx) }
		}
		if err := closeAttempt(); err != nil {
			s.log.Warn("import attempt could not be closed", "download", dl.ID, "err", err)
		}
		// Every file has an outcome: they leave now (contract section 3.4).
		s.afterPublicationImported(ctx, pub.ID)
	} else {
		// A typed failure: the attempt is settled, its want grabbed again in
		// the same write, and its discarded files leave.
		if err := s.settleBoundImport(ctx); err != nil {
			s.log.Warn("import attempt could not be settled", "download", dl.ID, "err", err)
		}
		s.afterPublicationImported(ctx, pub.ID)
	}
	if w.State == "import_failed" {
		s.publish(ImportFailed{MediaItemID: dl.MediaItemID, Release: dl.ReleaseTitle, Reason: w.Error})
	}
	s.log.Info("publication imported", "publication", pub.ID, "kind", pub.Kind, "placed", placed, "state", w.State)
	return nil
}

// The download error a completed publication's import failure writes. The
// regrab budget reads them back (graburn.go): a deterministic refusal of a
// fetched release spends its bytes; a library-blocked one holds the want for
// the window. Local faults (holds, stalls, out of attempts) carry neither.
const (
	importFailedPrefix       = "publication import_failed: "
	nothingImportable        = "nothing importable: "
	libraryBlocksDestination = "the library blocks the destination; "
)

// duplicateRefusal reports whether the importer declined a file because the
// library already holds as good or better: discarded{duplicate}.
func duplicateRefusal(reason string) bool {
	return strings.Contains(reason, "does not improve") || strings.Contains(reason, "protected by current policy") ||
		strings.Contains(reason, "already present")
}

// importOutbox builds every notification an import sends, as outbox rows the
// caller writes in the import's own transaction (contract section 4.1): there
// is no bus hop to drop one.
//
// A notifier whose message is the work (Cinema) gets one sub-delivery per
// directory, keyed <transfer>/<generation>/<dir-hash> and carrying the media
// files placed under that directory; each is delivered, retried and read back
// on its own. Every other notifier gets one row, attempted once. The
// import_to_cinema_visible timing starts here when there is a sub-delivery to
// end it.
func (s *Service) importOutbox(ctx context.Context, e ImportCompleted, generation string) ([]sqlite.OutboxWrite, []sqlite.TimingStart, error) {
	notifiers, err := s.db.ListNotifiers(ctx)
	if err != nil {
		return nil, nil, err
	}
	return ImportOutbox(notifiers, e, generation)
}

// ImportOutbox is importOutbox over a given notifier list: the rows an
// import with this generation writes.
func ImportOutbox(notifiers []ports.NotifierConfig, e ImportCompleted, generation string) ([]sqlite.OutboxWrite, []sqlite.TimingStart, error) {
	whole := ImportNotification(e)
	wholePayload, err := json.Marshal(whole)
	if err != nil {
		return nil, nil, err
	}
	transfer := pipeline.Key(e.Transfer, e.DownloadID)
	var out []sqlite.OutboxWrite
	subs := false
	for _, cfg := range notifiers {
		if !cfg.Enabled || !cfg.OnImport {
			continue
		}
		if !ports.QueuedNotifier(cfg) {
			out = append(out, sqlite.OutboxWrite{NotifierID: cfg.ID, DownloadID: e.DownloadID, MediaItemID: e.MediaItemID, PublicationID: e.PublicationID,
				Event: "import", Payload: string(wholePayload)})
			continue
		}
		for _, dir := range e.Dirs {
			expected := CapExpected(e.Expected[dir])
			n := subDeliveryNotification(whole, dir, expected)
			payload, err := json.Marshal(n)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, sqlite.OutboxWrite{NotifierID: cfg.ID, DownloadID: e.DownloadID, MediaItemID: e.MediaItemID, PublicationID: e.PublicationID,
				Directory: dir, IdempotencyKey: ports.ScanSubDeliveryKey(transfer, generation, dir), ExpectedFiles: expected,
				Event: "import", Payload: string(payload)})
			subs = true
		}
	}
	var starts []sqlite.TimingStart
	if subs && e.DownloadID != 0 {
		starts = append(starts, sqlite.TimingStart{Kind: pipeline.ImportToCinemaVisible, Transfer: transfer, DownloadID: e.DownloadID})
	}
	return out, starts, nil
}

// subDeliveryNotification narrows an import's notification to one directory.
func subDeliveryNotification(whole ports.Notification, dir string, expected []ports.ExpectedFile) ports.Notification {
	n := whole
	info := *whole.Import
	info.Dirs = []string{dir}
	info.Paths = nil
	for _, p := range whole.Import.Paths {
		if filepath.Dir(p) == dir {
			info.Paths = append(info.Paths, p)
		}
	}
	info.ExpectedFiles = nil
	if len(expected) > 0 {
		info.ExpectedFiles = map[string][]ports.ExpectedFile{dir: expected}
	}
	n.Import = &info
	return n
}

// CapExpected keeps the expected files Cinema will accept in one request, with
// at most ports.MaxExpectedFiles, within ports.MaxExpectedFileBytes as JSON.
// Cinema refuses a request over either with a 400, which retrying cannot fix,
// so a directory never scanned would be the price of naming every file. Over
// the limit, the largest files win (the episodes, not the extras), then the
// newest; the delivery log says how many of the directory's files that
// verified. Order is by path, as the files were given.
func CapExpected(files []ports.ExpectedFile) []ports.ExpectedFile {
	if len(files) <= ports.MaxExpectedFiles && ports.ExpectedFilesJSONSize(files) <= ports.MaxExpectedFileBytes {
		return files
	}
	ranked := append([]ports.ExpectedFile(nil), files...)
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].Bytes != ranked[j].Bytes {
			return ranked[i].Bytes > ranked[j].Bytes
		}
		if ranked[i].MtimeNs != ranked[j].MtimeNs {
			return ranked[i].MtimeNs > ranked[j].MtimeNs
		}
		return ranked[i].Path < ranked[j].Path
	})
	var out []ports.ExpectedFile
	size := 2 // the brackets
	for _, f := range ranked {
		if len(out) == ports.MaxExpectedFiles {
			break
		}
		n := ports.ExpectedFilesJSONSize([]ports.ExpectedFile{f}) - 2
		if len(out) > 0 {
			n++ // the comma
		}
		if size+n > ports.MaxExpectedFileBytes {
			continue
		}
		out, size = append(out, f), size+n
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// legacyGeneration names an import that did not come from a publication: a
// legacy client's payload or a manual import has no generation, and the same
// row can be imported twice, so each import gets its own.
func legacyGeneration() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "import-" + hex.EncodeToString(b[:])
}

// ImportNotification is the notification an import sends: one shape for the
// dispatcher's bus path and for the outbox written with the import.
func ImportNotification(e ImportCompleted) ports.Notification {
	var book *ports.BookImportInfo
	if e.MediaItemKind == "book" && e.BookMedium != "" && e.BookWorkID != "" && e.BookEditionID != "" {
		book = &ports.BookImportInfo{
			Title: e.BookTitle, Author: e.BookAuthor, Medium: e.BookMedium,
			WorkID: e.BookWorkID, EditionID: e.BookEditionID, CoverURL: e.BookCoverURL,
		}
	}
	return ports.Notification{
		Event: "import", Title: "Import completed", Body: e.Release,
		Fields: map[string]string{
			"files":   fmt.Sprintf("%d", e.Files),
			"upgrade": fmt.Sprintf("%v", e.Upgrade),
		},
		Import: &ports.ImportInfo{
			MediaItemID: e.MediaItemID, DownloadID: e.DownloadID, Paths: e.Paths, Dirs: e.Dirs,
			Kind: e.MediaItemKind, Title: e.Title, Book: book, TmdbID: e.TmdbID, ImdbID: e.ImdbID, Transfer: e.Transfer,
			PublicationID: e.PublicationID, ExpectedFiles: e.Expected,
		},
	}
}

// ---- precedence: the destination-conflict policy (contract section 3.4) ----

// precedenceKey carries the policy into importDownloadFiles for publication
// imports. Other imports (legacy clients, manual imports) carry none.
type precedenceKey struct{}

type precedence struct {
	dl         sqlite.Download
	recordOnly bool // manual: record the wantable, decide nothing
	mu         sync.Mutex
	decided    map[string]precedenceVerdict
}

type precedenceVerdict struct {
	wantable string
	kind     string // "" (current) | superseded
	reason   string
}

// precedenceRefusal declines a file that is not the current attempt's.
type precedenceRefusal struct{ verdict precedenceVerdict }

func (e precedenceRefusal) Error() string { return e.verdict.reason }

// checkPrecedence decides, before a file is placed, whether it is the
// current attempt's for its wantable — by Curator's own acquisition record,
// never by generation ids or publication time. A file from another attempt
// is discarded{superseded}: the current attempt imports, or fails and is
// grabbed again. With no record at all the import decides by quality.
func (s *Service) checkPrecedence(ctx context.Context, item domain.MediaItem, copyID int64, src string, season int, episodes []int, episodeIDs []int64) error {
	p, ok := ctx.Value(precedenceKey{}).(*precedence)
	if !ok || p == nil {
		return nil
	}
	keys, primary := wantableKeys(item, copyID, season, episodes)
	verdict := precedenceVerdict{wantable: primary}
	defer func() {
		p.mu.Lock()
		p.decided[filepath.Clean(src)] = verdict
		p.mu.Unlock()
	}()
	if p.recordOnly {
		return nil
	}
	attempts, err := s.db.WantableAttempts(ctx, keys)
	if err != nil {
		return err
	}
	var cur sqlite.WantableAttempt
	for _, k := range keys {
		a, ok := attempts[k]
		if ok && (cur.DownloadID == 0 || a.DecidedAt.After(cur.DecidedAt) || (a.DecidedAt.Equal(cur.DecidedAt) && a.DownloadID > cur.DownloadID)) {
			cur = a
		}
	}
	switch cur.DownloadID {
	case p.dl.ID, 0:
		// This download is the attempt Curator chose, or no attempt is on
		// record for the want (a legacy row): the import decides by quality.
		return nil
	default:
		other, err := s.db.GetDownload(ctx, cur.DownloadID)
		holds := false
		if err == nil {
			holds, err = s.db.LibraryHoldsDownloadFile(ctx, item.ID, copyID, episodeIDs, other.GenerationKey)
			if err != nil {
				return err
			}
		}
		switch {
		case holds:
			verdict.kind, verdict.reason = "superseded", fmt.Sprintf("superseded by download %d, whose file is in the library", cur.DownloadID)
		case err == nil && attemptLive(other):
			// The want's current attempt is another download still on its
			// way: it imports, or fails and is grabbed again.
			verdict.kind, verdict.reason = "superseded", fmt.Sprintf("superseded by download %d, the want's current attempt", cur.DownloadID)
		default:
			// The current attempt is dead (failed, gone, or imported without
			// its file in the library): this file is not superseded by
			// anything; the import decides it by quality.
			return nil
		}
	}
	return importPolicyRefusal{err: precedenceRefusal{verdict}}
}

// attemptLive reports a download that may still deliver its want: not
// failed, not finished, not cancelled by a person.
func attemptLive(dl sqlite.Download) bool {
	switch dl.State {
	case "failed", "imported", "notified", "removed":
		return false
	}
	return !operatorCancelled(&dl) && !dl.Superseded
}

// wantableKeys are the wantable ids a file answers to, most specific first:
// the episode, then its season pack; the movie or book. primary names the
// file's own wantable.
func wantableKeys(item domain.MediaItem, copyID int64, season int, episodes []int) ([]string, string) {
	suffix := ""
	if copyID != 0 {
		suffix = fmt.Sprintf(":c%d", copyID)
	}
	switch item.Kind {
	case domain.KindMovie:
		k := fmt.Sprintf("movie:%d%s", item.ID, suffix)
		return []string{k}, k
	case domain.KindBook:
		k := fmt.Sprintf("book:%d%s", item.ID, suffix)
		return []string{k}, k
	}
	var keys []string
	for _, e := range episodes {
		keys = append(keys, fmt.Sprintf("episode:%d:%d:%d%s", item.ID, season, e, suffix))
	}
	primary := ""
	if len(keys) > 0 {
		primary = keys[0]
	}
	keys = append(keys, fmt.Sprintf("season:%d:%d%s", item.ID, season, suffix))
	return keys, primary
}

// ---- the historical cohort (contract section 3.4) --------------------------

// historicalMinAge keeps a directory Runner is publishing right now out of
// the backlog.
const historicalMinAge = 10 * time.Minute

// historicalNoManifestReason explains a frozen directory with no manifest and
// no download row (the same text migration 0073 writes).
const historicalNoManifestReason = "frozen at the pipeline v2 cutover with no manifest and no download row: Curator cannot import or clean it file by file; the M7 review decides it, and once approved it can be deleted whole from Storage"

// MarkHistoricalCohort records, once, at the first M2 start, every directory
// under the completed roots that no publication claims, as a historical
// publication no automatic deletion touches until the M7 review approves it.
// It returns how many it recorded; a second call does nothing.
func (s *Service) MarkHistoricalCohort(ctx context.Context) (int, error) {
	if v, err := s.db.GetMeta(ctx, sqlite.PipelineCutoverSetting); err == nil && v != "" {
		return 0, nil
	}
	roots, err := s.completedRoots(ctx, nil)
	if err != nil {
		return 0, err
	}
	claimed, err := s.db.ExistingPublicationPaths(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, root := range roots {
		dirs, err := payloadDirs(root)
		if err != nil {
			s.log.Warn("historical cohort: completed root unreadable; it is not marked", "root", root, "err", err)
			continue
		}
		for _, path := range dirs {
			if claimed[path] {
				continue
			}
			info, err := os.Stat(path)
			if err != nil || time.Since(info.ModTime()) < historicalMinAge {
				continue
			}
			id, err := s.db.InsertPublication(ctx, sqlite.PublicationWrite{Kind: "completed", Path: path, Cohort: "historical", Source: "none"})
			if err != nil {
				return n, err
			}
			// No manifest and no row: nothing can import it, so it is not
			// "discovered" (M4 review finding 3); the M7 review decides it.
			if err := s.db.SetPublicationState(ctx, id, "import_failed", historicalNoManifestReason); err != nil {
				return n, err
			}
			n++
		}
	}
	if err := s.db.SetMeta(ctx, sqlite.PipelineCutoverSetting, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return n, err
	}
	total, _ := s.db.CountHistoricalPublications(ctx)
	s.log.Info("pipeline v2 cutover: historical cohort frozen", "directories_marked", n, "historical_publications", total)
	return n, nil
}

// publicationManaged reports whether a row or a path belongs to a
// publication. Whole-directory legacy cleanup never touches those: a
// publication's files leave only by their recorded per-file outcome
// (contract section 3.4; M4), and the historical cohort not at all until
// approved.
func (s *Service) publicationManaged(ctx context.Context, downloadID int64, path string) bool {
	if downloadID > 0 {
		pubs, err := s.db.ListPublicationsForDownload(ctx, downloadID)
		if err != nil || len(pubs) > 0 {
			return true
		}
	}
	if path != "" {
		_, ok, err := s.publicationClaiming(ctx, path)
		if err != nil || ok {
			return true
		}
	}
	return false
}

// publicationDirKey is a publication directory's identity: its parent's
// storage path (symlinked and bind-mounted ancestors resolved, as
// storagePath does) with its own name kept. A row keeps its writer's
// spelling and a symlinked or bind-mounted completed root gives one directory
// several; this key is the same for all of them. A directory that is itself
// a link keys as that link, never as its target, so a link's target is never
// taken for the publication.
func publicationDirKey(path string, roots []string) string {
	path = filepath.Clean(path)
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	return filepath.Join(storagePath(parent, roots), filepath.Base(path))
}

// samePublicationDirectory reports whether a and b name one publication
// directory (publicationDirKey).
func (s *Service) samePublicationDirectory(ctx context.Context, a, b string) (bool, error) {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true, nil
	}
	roots, err := s.completedRoots(ctx, nil)
	if err != nil {
		return false, err
	}
	return publicationDirKey(a, roots) == publicationDirKey(b, roots), nil
}

// publicationClaiming finds the publication that claims path: its own
// directory, a directory containing it, or one inside it (compared on
// storage paths, so aliases of the completed roots match).
func (s *Service) publicationClaiming(ctx context.Context, path string) (sqlite.Publication, bool, error) {
	path = filepath.Clean(path)
	if p, ok, err := s.db.PublicationByPath(ctx, path); err != nil || (ok && p.State != "removed") {
		return p, ok, err
	}
	pubs, err := s.db.ListPublicationPaths(ctx)
	if err != nil {
		return sqlite.Publication{}, false, err
	}
	roots, err := s.completedRoots(ctx, nil)
	if err != nil {
		return sqlite.Publication{}, false, err
	}
	target := storagePath(path, roots)
	for _, p := range pubs {
		if payloadContainer(p.Path, roots) {
			continue // not a payload's record: it claims nothing beside it
		}
		dir := storagePath(filepath.Clean(p.Path), roots)
		if dir == target || within(dir, target) || within(target, dir) {
			return p, true, nil
		}
	}
	return sqlite.Publication{}, false, nil
}

// ResolvePublicationFile is a person's decision on one unresolved file:
// place it (import exactly that file), discard it (discarded{rejected}; the
// bytes leave only through the per-file cleanup), or keep it as it is.
func (s *Service) ResolvePublicationFile(ctx context.Context, downloadID, publicationID int64, relPath, action string) error {
	if action == "place" {
		return s.PlacePublicationFiles(ctx, downloadID, publicationID, PlaceRequest{Files: []PlaceFile{{Path: relPath, Season: -1}}})
	}
	pub, err := s.db.GetPublication(ctx, publicationID)
	if err != nil {
		return err
	}
	if pub.DownloadID != downloadID {
		return ErrNotFound
	}
	files, err := s.db.ListPublicationFiles(ctx, pub.ID)
	if err != nil {
		return err
	}
	var file *sqlite.PublicationFile
	for i := range files {
		if files[i].Path == relPath {
			file = &files[i]
		}
	}
	if file == nil || (file.Outcome != "unresolved" && file.Outcome != "pending") {
		return fmt.Errorf("%w: %q is not an unresolved file of this publication", ErrInvalidResolution, relPath)
	}
	unlock := s.lockDownload(downloadID)
	defer unlock()
	dl, err := s.db.GetDownload(ctx, downloadID)
	if err != nil {
		return err
	}
	switch action {
	case "discard":
		file.Outcome, file.DiscardReason, file.Reason = "discarded", "rejected", "discarded by an operator in Resolve"
	case "keep":
		file.Reason = "kept by an operator in Resolve"
	default:
		return fmt.Errorf("%w: unknown action %q", ErrInvalidResolution, action)
	}
	if err := s.db.SetPublicationFileOutcome(ctx, *file); err != nil {
		return err
	}
	_ = s.db.AddHistory(ctx, "publication_file_resolved", dl.MediaItemID, dl.ReleaseTitle,
		map[string]any{"publication": pub.Path, "file": relPath, "action": action})
	if err := s.settleResolvedPublication(ctx, dl, pub); err != nil {
		return err
	}
	if action == "discard" {
		// The discarded file leaves through the per-file cleanup, with its
		// checks; a historical publication waits for its review batch. Say
		// so when it stayed: "discarded" must not read as "deleted".
		res, err := s.cleanupPublicationLocked(withOperatorCleanup(ctx, "operator discard in Resolve"), pub.ID)
		if err != nil {
			return fmt.Errorf("%w; the file stays for now: %w", ErrDiscardedButKept, err)
		}
		for _, k := range res.Kept {
			if strings.HasPrefix(k, relPath+": ") {
				return fmt.Errorf("%w: %s", ErrDiscardedButKept, k)
			}
		}
		if res.Skipped != "" {
			return fmt.Errorf("%w; deletion waits: %s", ErrDiscardedButKept, res.Skipped)
		}
	}
	return nil
}

// PlaceFile is one runner-delivery file a person places, relative to the
// publication, with the episode(s) it is (none: its name decides).
type PlaceFile struct {
	Path     string
	Season   int
	Episodes []int
}

// PlaceRequest places files of one publication into an item and copy (zero:
// the download's own). Every file goes in one admission and one import, so
// a season pack's files picked together are placed together.
type PlaceRequest struct {
	MediaItemID int64
	CopyID      int64
	Files       []PlaceFile
}

// errImportBusy refuses a placement while this delivery's import runs: the
// selection it would record must not race the running attempt's.
var errImportBusy = fmt.Errorf("%w: an import of this delivery is running; place once it has finished", ErrInvalidResolution)

// PlacePublicationFiles is Resolve's place for one or more files of a
// publication, optionally into another item (the download follows it) while
// nothing of the delivery is in the library yet. Everything is validated
// under the download lock first; the target, the selection and the
// publication's return to discovered are then written in one transaction,
// and the import is queued as an explicit retry.
func (s *Service) PlacePublicationFiles(ctx context.Context, downloadID, publicationID int64, req PlaceRequest) error {
	if len(req.Files) == 0 {
		return fmt.Errorf("%w: no files to place", ErrInvalidResolution)
	}
	pub, err := s.db.GetPublication(ctx, publicationID)
	if err != nil {
		return err
	}
	if pub.DownloadID != downloadID {
		return ErrNotFound
	}
	unlock, ok := s.tryLockDownload(downloadID)
	if !ok {
		return errImportBusy
	}
	defer unlock()
	if s.ImportRunning(downloadID) {
		return errImportBusy
	}
	dl, err := s.db.GetDownload(ctx, downloadID)
	if err != nil {
		return err
	}
	if deleted, e := s.db.DownloadDeletionRequested(ctx, dl.ID, dl.GenerationKey); e != nil {
		return e
	} else if deleted {
		return fmt.Errorf("this job is being deleted; file placement is no longer available")
	}
	files, err := s.db.ListPublicationFiles(ctx, pub.ID)
	if err != nil {
		return err
	}
	itemID, copyID := dl.MediaItemID, dl.CopyID
	if req.MediaItemID != 0 {
		itemID, copyID = req.MediaItemID, req.CopyID
	}
	item, err := s.db.GetMediaItemFull(ctx, itemID)
	if err != nil {
		return err
	}
	if copyID != 0 {
		if _, err := s.db.GetMediaCopy(ctx, itemID, copyID); err != nil {
			return fmt.Errorf("%w: copy %d is not a copy of this item", ErrInvalidResolution, copyID)
		}
	}
	if itemID != dl.MediaItemID {
		if err := s.placementFence(ctx, dl, files); err != nil {
			return err
		}
	}
	byPath := make(map[string]sqlite.PublicationFile, len(files))
	for _, f := range files {
		byPath[f.Path] = f
	}
	entry := sqlite.HandoffEntry{Step: stepManualQueued, At: time.Now().UnixMilli(), Placement: true,
		TargetMediaItemID: itemID, TargetCopyID: copyID}
	var names []string
	seen := map[string]bool{}
	for _, f := range req.Files {
		row, ok := byPath[f.Path]
		if !ok || (row.Outcome != "unresolved" && row.Outcome != "pending") {
			return fmt.Errorf("%w: %q is not an unresolved file of this publication", ErrInvalidResolution, f.Path)
		}
		if seen[f.Path] {
			return fmt.Errorf("%w: %q is listed twice", ErrInvalidResolution, f.Path)
		}
		seen[f.Path] = true
		if !deliveryImportablePath(item.Kind, f.Path) {
			return fmt.Errorf("%w: only media of this item's kind can be placed; keep or discard %q", ErrInvalidResolution, f.Path)
		}
		abs := filepath.Clean(filepath.Join(pub.Path, filepath.FromSlash(f.Path)))
		entry.Paths = append(entry.Paths, abs)
		name := f.Path
		if len(f.Episodes) > 0 {
			if item.Kind != domain.KindSeries {
				return fmt.Errorf("%w: episodes apply only to a series", ErrInvalidResolution)
			}
			if err := s.knownEpisodes(ctx, item.ID, f.Season, f.Episodes); err != nil {
				return fmt.Errorf("%w: %s: %w", ErrInvalidResolution, f.Path, err)
			}
			if entry.EpisodeTargets == nil {
				entry.EpisodeTargets = map[string]sqlite.HandoffEpisodeTarget{}
			}
			entry.EpisodeTargets[abs] = sqlite.HandoffEpisodeTarget{Season: f.Season, Episodes: append([]int(nil), f.Episodes...)}
			name += " as " + episodeToken(f.Season, f.Episodes)
		}
		names = append(names, name)
	}
	entry.Detail = "operator placed " + strings.Join(names, ", ")
	if itemID != dl.MediaItemID {
		entry.Detail += fmt.Sprintf(" (moved from item %d)", dl.MediaItemID)
	}
	var cfg ports.ClientConfig
	if dl.ClientID != 0 {
		if cfg, err = s.db.GetDownloadClient(ctx, dl.ClientID); err != nil {
			return err
		}
	}
	dl.MediaItemID, dl.CopyID = itemID, copyID
	dl.Handoff = append(dl.Handoff, entry)
	if err := s.db.CommitPublicationPlacement(ctx, dl, pub.ID); err != nil {
		return err
	}
	if !s.enqueuePublicationImportApproved(ctx, dl, cfg, pub.ID, true) {
		// The placement is recorded: whichever pass imports this publication
		// next imports exactly these files into this target.
		return fmt.Errorf("placement recorded, but the import worker is busy; start it with Import in Activity")
	}
	return nil
}

// placementOutstanding reports that the newest manual selection of a
// download is a person's placement naming a file of this publication that is
// not resolved yet.
func (s *Service) placementOutstanding(ctx context.Context, dl sqlite.Download, pub sqlite.Publication) bool {
	for i := len(dl.Handoff) - 1; i >= 0; i-- {
		entry := dl.Handoff[i]
		if entry.Step != stepManualQueued || len(entry.Paths) == 0 {
			continue
		}
		if !entry.Placement {
			return false
		}
		rows, err := s.db.ListPublicationFiles(ctx, pub.ID)
		if err != nil {
			return false
		}
		open := map[string]bool{}
		for _, r := range rows {
			if r.Outcome == "unresolved" || r.Outcome == "pending" {
				open[filepath.Clean(filepath.Join(pub.Path, filepath.FromSlash(r.Path)))] = true
			}
		}
		for _, p := range entry.Paths {
			if open[filepath.Clean(p)] {
				return true
			}
		}
		return false
	}
	return false
}

// placementFence refuses to move a delivery to another item once any of it
// is in the library: a file a publication recorded as placed, or a
// placement any attempt of this download committed (a partial or failed one
// included).
func (s *Service) placementFence(ctx context.Context, dl sqlite.Download, files []sqlite.PublicationFile) error {
	for _, f := range files {
		if f.Outcome == "placed" && isPublicationMedia(f.Path) {
			return fmt.Errorf("%w: this runner delivery already placed %s into its own title; its files stay with that title", ErrInvalidResolution, f.Path)
		}
	}
	n, err := s.db.CountCommittedPlacements(ctx, dl.ID, dl.GenerationKey)
	if err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("%w: this runner delivery already put %d file(s) into its own title; its files stay with that title", ErrInvalidResolution, n)
	}
	return nil
}

// ErrDiscardedButKept says a Discard was recorded but the bytes stayed (the
// per-file evidence did not hold, or deletion has to wait): the file is not
// deleted, and the reason says why.
var ErrDiscardedButKept = errors.New("discarded, but kept")

// ErrInvalidResolution refuses a Resolve decision that does not apply.
var ErrInvalidResolution = errors.New("invalid resolution")

// settleResolvedPublication marks an import_failed publication imported once
// no media file of it is left unresolved, and its completed row with it.
func (s *Service) settleResolvedPublication(ctx context.Context, dl sqlite.Download, pub sqlite.Publication) error {
	if pub.State != "import_failed" {
		return nil
	}
	item, err := s.db.GetMediaItemFull(ctx, dl.MediaItemID)
	if err != nil {
		return err
	}
	files, err := s.db.ListPublicationFiles(ctx, pub.ID)
	if err != nil {
		return err
	}
	for _, f := range files {
		if (f.Outcome == "unresolved" && f.Reason != "kept by an operator in Resolve" || f.Outcome == "pending") &&
			deliveryImportablePath(item.Kind, f.Path) && !isReleaseSample(f.Path) {
			return nil
		}
	}
	if err := s.db.SetPublicationState(ctx, pub.ID, "imported", ""); err != nil {
		return err
	}
	if pub.Kind == "completed" && dl.State == "failed" && dl.RunnerOutcome == ports.OutcomeCompleted {
		s.advance(ctx, &dl, "imported", 1, "", stepImported, "every file of publication "+filepath.Base(pub.Path)+" is resolved")
	}
	return nil
}

// ImportLibraryBlocked reports whether a download's error says its import
// failed because what the library holds at the destination refused every
// file: another release would meet the same verdict (a binge plan target
// stops grabbing on it).
func ImportLibraryBlocked(downloadError string) bool {
	return strings.Contains(downloadError, libraryBlocksDestination)
}

// ImportOnlyCutShort reports whether a download's error says its import failed
// because the one file it brought was cut short. That can be a transfer that
// stopped, so it is no reason to blocklist the release: releaseMemory counts
// it, and refuses the post when it happens again.
func ImportOnlyCutShort(downloadError string) bool {
	refusals, ok := strings.CutPrefix(downloadError, importFailedPrefix+nothingImportable)
	return ok && !strings.Contains(refusals, "; ") && strings.Contains(refusals, ": "+mediainfo.TruncatedReasonPrefix)
}

// ImportFoundNothing reports whether a download's error says its publication
// imported nothing (the release's content, not a client or indexer, was at
// fault).
func ImportFoundNothing(downloadError string) bool {
	return strings.HasPrefix(downloadError, importFailedPrefix)
}
