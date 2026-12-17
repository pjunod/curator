package acquisition

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// RemoveFileRequest preserves the old remove endpoint's shape. Bad and quality
// replacement decisions use the reviewed replacement workflow; Search and
// Blocklist remain for wire compatibility and are rejected below.
type RemoveFileRequest struct {
	// FromDisk deletes the bytes, not just the row. Default false is the
	// cautious reading of an ambiguous request; the UI sets it explicitly.
	FromDisk bool
	// Deprecated: use the reviewed replacement workflow to blocklist a source.
	Blocklist bool
	// Deprecated: replacement acquisition requires an explicit reviewed scope.
	Search bool
	// Reason is what the user (or the UI) says about it, kept in history.
	Reason string
}

// RemoveFileResult reports what actually happened, so the UI can say so rather
// than assuming every part succeeded.
type RemoveFileResult struct {
	Path            string `json:"path"`
	DeletedFromDisk bool   `json:"deletedFromDisk"`
	Blocklisted     string `json:"blocklisted,omitempty"` // release title, empty if none
	Searched        bool   `json:"searched"`
	// Note carries the one thing that did not work out, in the user's terms:
	// most often "monarr did not grab this file, so there is nothing to
	// blocklist". Not an error — the deletion still happened.
	Note string `json:"note,omitempty"`
}

// RemoveFile removes one library association, and optionally its bytes. Bad or
// replacement decisions must use the reviewed replacement workflow.
//
// Record the confirmed absence and its Cinema delivery together. If the DB
// write fails after unlink, the caller can retry using the original file ID;
// an already absent file follows the same path as a successful unlink.
func (s *Service) RemoveFile(ctx context.Context, itemID, fileID int64, req RemoveFileRequest) (RemoveFileResult, error) {
	if req.Search || req.Blocklist {
		return RemoveFileResult{}, ErrReplacementReviewRequired
	}
	ctx, releaseTarget, err := s.waitImportTarget(ctx, itemID, rematchLeaseWait)
	if err != nil {
		return RemoveFileResult{}, err
	}
	defer releaseTarget()

	rec, err := s.db.GetFileQuality(ctx, fileID)
	if err != nil {
		return RemoveFileResult{}, err
	}
	if rec.MediaItemID != itemID {
		// Not pedantry: the file id comes off a URL, and a mismatched pair
		// means somebody's stale tab is about to delete a stranger's file.
		return RemoveFileResult{}, fmt.Errorf("file %d does not belong to item %d: %w",
			fileID, itemID, ErrNotFound)
	}
	item, err := s.db.GetMediaItemFull(ctx, itemID)
	if err != nil {
		return RemoveFileResult{}, err
	}

	release, _ := s.db.FileSource(ctx, fileID)
	result := RemoveFileResult{Path: rec.Path}

	var deliveries []sqlite.OutboxWrite
	var coverage []sqlite.PrimaryCoverage
	var refreshed bool
	if req.FromDisk {
		// Find surviving files while the original still satisfies Curator and
		// before the removal can be dispatched to Cinema.
		if _, err := os.Lstat(rec.Path); err == nil && s.rescanItem != nil {
			refreshed = s.rescanItem(ctx, itemID) == nil
			if refreshed {
				item, err = s.db.GetMediaItemFull(ctx, itemID)
				if err != nil {
					return result, err
				}
			}
		}
		deliveries, coverage, err = s.planFileRemoval(ctx, item, fileID, rec.Path)
		if err != nil {
			return result, fmt.Errorf("prepare file removal: %w", err)
		}
		// Journal the exact-path probe before unlinking. If Curator stops
		// before recording the outcome, Cinema checks whether the path is
		// actually absent before removing its record.
		pending := slices.Clone(deliveries)
		for i := range pending {
			pending[i].NotBefore = time.Now().Add(30 * time.Second)
		}
		if len(pending) != 0 || len(coverage) != 0 {
			if err := s.db.PrepareFileRemoval(ctx, itemID, fileID, coverage, pending); err != nil {
				return result, fmt.Errorf("journal file removal: %w", err)
			}
		}
		switch err := os.Remove(rec.Path); {
		case err == nil:
			result.DeletedFromDisk = true
		case errors.Is(err, os.ErrNotExist):
			// Already gone. The row was the only thing left of it, and that
			// is now gone too, which is exactly what was asked for.
			result.DeletedFromDisk = true
		default:
			result.Note = fmt.Sprintf("removed from the library, but the file itself could not be deleted: %v", err)
			s.log.Warn("remove file: unlink failed", "path", rec.Path, "err", err)
		}
	}

	// A disconnected client must not interrupt recording a completed unlink.
	commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.db.DeleteFileWithDeliveries(commitCtx, itemID, fileID, result.DeletedFromDisk, len(coverage) != 0, deliveries); err != nil {
		return result, fmt.Errorf("remove file record: %w", err)
	}

	if result.DeletedFromDisk && !refreshed && s.rescanItem != nil {
		if err := s.rescanItem(ctx, itemID); err != nil {
			s.log.Warn("remove file: could not refresh remaining files", "item", itemID, "err", err)
			result.Note = "File removed, but Curator could not refresh the remaining files."
		}
	}

	_ = s.db.AddHistory(commitCtx, HistoryFileRemoved, itemID, release, map[string]any{
		"file":        filepath.Base(rec.Path),
		"fromDisk":    result.DeletedFromDisk,
		"blocklisted": result.Blocklisted != "",
		"reason":      req.Reason,
	})
	s.log.Info("file removed by user", "item", item.Title, "file", filepath.Base(rec.Path),
		"fromDisk", result.DeletedFromDisk, "blocklisted", result.Blocklisted)

	// The item just lost a file, so invalidate its cached wanted state.
	s.InvalidateWanted()
	return result, nil
}

// SetItemRescan connects the library's scoped scan to intentional disk deletions.
func (s *Service) SetItemRescan(rescan func(context.Context, int64) error) {
	s.rescanItem = rescan
}

// planFileRemoval finds playable survivors of the same movie or episodes.
// Cinema can verify a survivor under the same library root in the removal
// request, so a delayed scan cannot prune the title before indexing it.
func (s *Service) planFileRemoval(ctx context.Context, item domain.MediaItem, fileID int64, path string) ([]sqlite.OutboxWrite, []sqlite.PrimaryCoverage, error) {
	var coverage []sqlite.PrimaryCoverage
	expected := map[int64]ports.ExpectedFile{}
	index := slices.IndexFunc(item.Files, func(f domain.MediaFile) bool { return f.ID == fileID })
	if index >= 0 && item.Kind != domain.KindBook {
		removed := item.Files[index]
		scopes := removed.EpisodeIDs
		if item.Kind == domain.KindMovie {
			scopes = []int64{0}
		}
		qualities, err := s.db.FileQualityRecords(ctx, item.ID)
		if err != nil {
			return nil, nil, err
		}
		implausible := make(map[int64]bool)
		for _, q := range qualities {
			if q.Provenance == mediainfo.ProvenanceImplausible {
				implausible[q.FileID] = true
			}
		}
		coveredByPrimary := map[int64]bool{}
		extra := map[int64][]int64{}
		for _, f := range item.Files {
			if f.ID == fileID || f.Path == path || implausible[f.ID] {
				continue
			}
			for _, scope := range scopes {
				if scope != 0 && !slices.Contains(f.EpisodeIDs, scope) {
					continue
				}
				if _, ok := expected[f.ID]; !ok {
					info, err := os.Lstat(f.Path)
					if err != nil || !info.Mode().IsRegular() {
						break
					}
					expected[f.ID] = ports.ExpectedFile{Path: f.Path, Bytes: info.Size(), MtimeNs: info.ModTime().UnixNano()}
				}
				if f.CopyID == 0 {
					coveredByPrimary[scope] = true
				} else {
					extra[scope] = append(extra[scope], f.ID)
				}
			}
		}
		if removed.CopyID == 0 {
			for scope, files := range extra {
				if !coveredByPrimary[scope] {
					for _, id := range files {
						coverage = append(coverage, sqlite.PrimaryCoverage{FileID: id, EpisodeID: scope})
					}
				}
			}
		}
	}
	notifiers, err := s.db.ListNotifiers(ctx)
	if err != nil {
		return nil, nil, err
	}
	roots, err := s.db.ListRootFolders(ctx)
	if err != nil {
		return nil, nil, err
	}
	dir := filepath.Dir(path)
	root := offloadRootOf(roots, path)
	// Keep the probe inside the original file's library. One alternate is
	// enough for a movie. For a multi-episode file, include exact surviving
	// paths for the affected episodes, within Cinema's request limits.
	var survivors []ports.ExpectedFile
	scopePaths := []string{path}
	for _, f := range item.Files {
		e, ok := expected[f.ID]
		if !ok {
			continue
		}
		parent := commonParent(append(scopePaths, e.Path))
		if parent != filepath.Dir(path) && (root == "" || offloadRootOf(roots, e.Path) != root ||
			parent != root && !strings.HasPrefix(parent, root+string(filepath.Separator))) {
			continue
		}
		next := append(survivors, e)
		if ports.ExpectedFilesJSONSize(next) > ports.MaxExpectedFileBytes {
			continue
		}
		survivors, scopePaths, dir = next, append(scopePaths, e.Path), parent
		if item.Kind == domain.KindMovie || len(survivors) == ports.MaxExpectedFiles {
			break
		}
	}
	info := &ports.ImportInfo{
		MediaItemID: item.ID, Kind: string(item.Kind), Title: item.Title, TmdbID: item.IDs.TMDB, ImdbID: item.IDs.IMDB,
		Dirs: []string{dir}, RemovedPaths: []string{path},
	}
	if len(survivors) != 0 {
		info.Paths = scopePaths[1:]
		info.ExpectedFiles = map[string][]ports.ExpectedFile{dir: survivors}
	}
	// Cinema's removed_paths contract uses the moved event for removal-only
	// requests as well as moves.
	event := ports.Notification{Event: ports.FileRemovedEvent, Title: "File removed: " + item.Title, Import: info}
	payload, err := json.Marshal(event)
	if err != nil {
		return nil, nil, err
	}
	key := fmt.Sprintf("delete-file/%d/%s", fileID, rand.Text())
	var deliveries []sqlite.OutboxWrite
	for _, cfg := range notifiers {
		if cfg.Enabled && cfg.OnImport && ports.QueuedNotifier(cfg) {
			deliveries = append(deliveries, sqlite.OutboxWrite{
				NotifierID: cfg.ID, MediaItemID: item.ID, Directory: dir, ExpectedFiles: survivors,
				IdempotencyKey: key, Event: event.Event, Payload: string(payload),
			})
		}
	}
	return deliveries, coverage, nil
}

// HistoryFileRemoved records a user deleting a file by hand. It is in history
// rather than only in the log because "where did my file go" is a question
// asked days later, by which point the log has rotated.
const HistoryFileRemoved = "file_removed"
