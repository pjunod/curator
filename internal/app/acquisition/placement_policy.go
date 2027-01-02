package acquisition

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/infra/probe"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// validateMeasuredPlacement runs under the import lock, after measurement and
// before staging/rename. Claim-based permission cannot authorize destruction.
func (s *Service) validateMeasuredPlacement(ctx context.Context, item domain.MediaItem, scope importScope, p sqlite.Placement, replace bool) error {
	if err := s.validateHouseholdImport(ctx, item, scope, p); err != nil {
		return err
	}
	if scope.ProfileID == 0 {
		return nil
	} // journal-only callers have no policy scope
	profile, err := s.db.GetProfile(ctx, scope.ProfileID)
	if err != nil {
		return err
	}
	langs := importLanguages(scope.Release, p.Source)
	measuredHDR := hdr.Evidence{}
	if p.Info.Measured() {
		measuredHDR = hdr.Measure(p.Info.HDRTier())
	}
	if measured, known := p.Info.AudioLanguages(); known {
		langs = measured
	}
	// Fresh fills retain measured facts even when they need a later upgrade.
	// Destructive replacements must satisfy policy before publication.
	if replace && (p.Provenance == mediainfo.ProvenanceImplausible || (!scope.Manual && (!profile.Acceptable(p.Quality) || !profile.LanguageAcceptable(langs)))) {
		s.recordLanguageMismatch(ctx, item.ID, p.Target, scope.Release, scope.Indexer, profile, p.Info)
		return importNoGainf("measured payload does not satisfy current floor, resolution or language policy")
	}
	files, err := s.db.ListFilesForItem(ctx, item.ID)
	if err != nil {
		return err
	}
	records, err := s.db.FileQualityRecords(ctx, item.ID)
	if err != nil {
		return err
	}
	byID := map[int64]sqlite.FileQuality{}
	for _, r := range records {
		byID[r.FileID] = r
	}
	targetAuthorized := p.PreviousSHA256 == "" || p.PreviousSHA256 == p.SHA256
	targetTracked := false
	for _, f := range files {
		if f.CopyID == scope.CopyID && f.Path == p.Target {
			targetTracked = true
		}
		if f.CopyID != scope.CopyID {
			continue
		}
		if f.Path != p.Target && scope.DeferCleanup && scope.PublishedDigests[f.Path] != "" {
			digest, e := s.libraryFileDigest(ctx, f.Path)
			if e != nil {
				return e
			}
			if digest == scope.PublishedDigests[f.Path] {
				continue
			}
		}
		overlap := len(p.EpisodeIDs) == 0 || f.Path == p.Target
		for _, e := range f.EpisodeIDs {
			if slices.Contains(p.EpisodeIDs, e) {
				overlap = true
			}
		}
		if !overlap {
			continue
		}
		// A receipt for the same bytes is idempotent; it does not replace them.
		// A tracked file already gone from disk leaves nothing to compare.
		if f.Path == p.Target {
			same, e := targetHoldsPlacement(ctx, p)
			if e != nil && !errors.Is(e, os.ErrNotExist) {
				return e
			}
			if e == nil && same {
				continue
			}
		}
		for _, e := range f.EpisodeIDs {
			if len(p.EpisodeIDs) > 0 && !slices.Contains(p.EpisodeIDs, e) {
				// A reviewed replacement operation publishes beside the old
				// target and later detaches only the selected episode links. The
				// shared source remains in place for its unselected episodes, so
				// it is safe for this placement to overlap that source record.
				// Ordinary imports still cannot replace a shared file implicitly.
				if scope.ReplacementOperationID != "" && filepath.Clean(f.Path) != filepath.Clean(p.Target) {
					continue
				}
				return importLibraryRefusalf("replacement overlaps protected sibling episode %d", e)
			}
		}
		r := byID[f.ID]
		if r.Provenance == mediainfo.ProvenanceImplausible {
			// A disbelieved file holds no episode (episodeStates,
			// DiskStateForItem), so it protects nothing. When it occupies the
			// destination itself, its bytes still need authorization to be
			// replaced; without it the want stays open and every grab is
			// refused here forever (Good Trouble S02E06, 2026-11-25).
			// Only bytes that would be overwritten need it: a row whose file is
			// already gone (or holds these same bytes) is a fresh fill.
			if f.Path == p.Target && !targetAuthorized {
				if err := authorizeDisbelievedTarget(ctx, s.db.EpisodesRuntime(ctx, item.ID, p.EpisodeIDs), p); err != nil {
					return err
				}
				targetAuthorized = true
			}
			continue
		}
		if scope.Manual && !replace && f.Path != p.Target {
			continue
		}
		if !r.Known {
			return importLibraryRefusalf("existing file quality is unverified")
		}
		allowed := profile.UpgradesAllowed && profile.Upgrade(p.Quality, langs, measuredHDR, r.Quality, r.SourceVerified(), r.AudioOf(), r.HDROf())
		if scope.Manual {
			allowed = profile.Upgrade(p.Quality, langs, measuredHDR, r.Quality, r.SourceVerified(), r.AudioOf(), r.HDROf()) || (quality.Better(p.Quality, r.Quality) && profile.LanguageAcceptable(langs))
		}
		if !allowed {
			return importNoGainf("measured %s cannot replace existing %s under current policy", p.Quality.Display(), r.Quality.Display())
		}
		// A claim permitting cleanup must be validated against these same facts.
		if !replace {
			return importLibraryRefusalf("replacement requires measured authorization")
		}
		if f.Path == p.Target {
			targetAuthorized = true
		}
	}
	if !targetAuthorized {
		if !targetTracked {
			return importLibraryRefusalf("existing destination bytes have no measured replacement authorization: this copy of the item does not track the file at %s", p.Target)
		}
		return importLibraryRefusalf("existing destination bytes have no measured replacement authorization")
	}
	return nil
}

// targetHoldsPlacement reports whether the destination already holds the bytes
// p would put there. Files of different sizes do not, and the prior file p
// recorded was settled when it was recorded; only another file of the very size
// is read.
func targetHoldsPlacement(ctx context.Context, p sqlite.Placement) (bool, error) {
	digest, _, _, err := fileDigestSnapshotUnlessRecorded(ctx, p.Target, func(info os.FileInfo) (string, bool, error) {
		switch {
		case info.Size() != p.Size:
			return "", true, nil
		case placementPublishedByIdentity(p, info):
			return p.SHA256, true, nil
		}
		return p.PreviousSHA256, p.PreviousSHA256 != "" && sameContentGeneration(p.TargetFileGeneration, info), nil
	})
	return err == nil && digest != "" && digest == p.SHA256, err
}

// authorizeDisbelievedTarget proves, from the bytes rather than the library
// row, that the file at the destination is still the implausible file the
// library disbelieved. The row is only a pointer: the bytes are proven to be
// the ones the placement previewed (PreviousSHA256 and its file generation),
// measured again, and publishPlacement re-proves PreviousSHA256 before
// anything is renamed, so bytes swapped after this measurement are refused
// there. A payload that is itself implausible never replaces anything.
func authorizeDisbelievedTarget(ctx context.Context, runtime int, p sqlite.Placement) error {
	if p.Provenance == mediainfo.ProvenanceImplausible || !p.Info.Measured() {
		// Never act on ignorance (ADR 0013 section 5): only a payload whose
		// bytes were measured and believed may destroy anything.
		return importNoGainf("measured payload is itself implausible or could not be measured; it cannot replace the disbelieved file at %s", p.Target)
	}
	digest, _, generation, err := priorFileDigest(ctx, p, p.Target)
	reviewed := generation != "" && (generation == p.TargetFileGeneration || (p.TargetAfterBackupGen != "" && generation == p.TargetAfterBackupGen))
	if err != nil || digest != p.PreviousSHA256 || !reviewed {
		return importPolicyRefusalf("disbelieved destination changed after placement preview: %s", p.Target)
	}
	info, _ := probe.File(p.Target)
	if !info.Measured() {
		return importLibraryRefusalf("disbelieved destination could not be measured again: %s", p.Target)
	}
	if _, implausible := mediainfo.Check(info, runtime); !implausible {
		return importLibraryRefusalf("the file at %s is recorded as implausible but now measures plausible; rescan it before replacing", p.Target)
	}
	return nil
}
