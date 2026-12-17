package acquisition

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/app/health"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

const (
	CompletedRootsSetting = "completed_roots"
	JobCompletedScan      = "downloads.inventory"
	CompletedScanInterval = 5 * time.Minute
)

// Tests replace the observer to simulate mount changes without privileged
// remounts. Production observers verify the currently visible mounted storage.
var observeStorageIdentity = expectedStorageIdentity

// CompletedEntry accounts for every kind of directory entry, including loose
// archives, hidden files and symlinks. Bytes are logical file sizes, not a
// promise of reclaimable disk space (hardlinks and sparse files differ).
type CompletedEntry struct {
	Fingerprint     string `json:"fingerprint"`
	Path            string `json:"path"`
	Bytes           int64  `json:"bytes"`
	Files           int    `json:"files"`
	Status          string `json:"status"`
	Reason          string `json:"reason"`
	LegacyReview    bool   `json:"legacyReview,omitempty"`
	DeliveryManaged bool   `json:"deliveryManaged,omitempty"`
	// WholeDeletable: a publication's directory with no manifest evidence
	// left in it (every manifest file already removed, or an approved
	// directory with none) — an operator may delete it whole.
	WholeDeletable bool                      `json:"wholeDeletable,omitempty"`
	ReviewFiles    []CompletedReviewFile     `json:"reviewFiles,omitempty"`
	Receipts       []sqlite.CompletedReceipt `json:"receipts"`
}

// CompletedReviewFile is read-only inventory evidence for a legacy review
// batch. SnapshotIdentity binds the listed path and observed metadata for the
// report; it is not storage proof or deletion authority.
type CompletedReviewFile struct {
	Path             string    `json:"path"`
	SizeBytes        int64     `json:"sizeBytes"`
	ModifiedAt       time.Time `json:"modifiedAt"`
	Mode             string    `json:"mode"`
	SnapshotIdentity string    `json:"snapshotIdentity"`
}

// CompletedFileSelection carries the exact file snapshot the operator chose
// from a completed-storage inventory. Delivery deletion rechecks it against
// the immutable accepted manifest before unlinking one file.
type CompletedFileSelection struct {
	Path             string `json:"path"`
	SnapshotIdentity string `json:"snapshotIdentity"`
}

type CompletedRoot struct {
	FreeBytes               *int64           `json:"freeBytes,omitempty"`
	TotalBytes              *int64           `json:"totalBytes,omitempty"`
	RootIdentity            string           `json:"rootIdentity"`
	StorageIdentity         string           `json:"storageIdentity,omitempty"`
	ObservedStorageIdentity string           `json:"observedStorageIdentity,omitempty"`
	Path                    string           `json:"path"`
	CheckedAt               time.Time        `json:"checkedAt"`
	LastCompleteAt          time.Time        `json:"lastCompleteAt"`
	Error                   string           `json:"error"`
	Entries                 []CompletedEntry `json:"entries"`
	Bytes                   int64            `json:"bytes"`
}

type CompletedInventory struct {
	Roots     []CompletedRoot `json:"roots"`
	Bytes     int64           `json:"bytes"`
	Attention int             `json:"attention"`
}

func (s *Service) SetCompletedRoots(ctx context.Context, value string) error {
	s.completedMu.Lock()
	defer s.completedMu.Unlock()
	ctx, releaseStorage := s.lockStorageDecision(ctx)
	defer releaseStorage()
	for _, p := range strings.Split(value, "\n") {
		p = strings.TrimSpace(p)
		if p != "" && (!filepath.IsAbs(p) || canonicalCompletedPath(filepath.Clean(p)) == string(filepath.Separator)) {
			return fmt.Errorf("completed folders must be absolute paths below the filesystem root: %q", p)
		}
	}
	return s.db.SetMeta(ctx, CompletedRootsSetting, value)
}

// completedRoots uses explicit roots when configured, otherwise local mappings
// and persisted payload parents. No last-100-rows limit: an old receipt still explains bytes.
func (s *Service) completedRoots(ctx context.Context, receipts []sqlite.CompletedReceipt) ([]string, error) {
	value, err := s.db.GetMeta(ctx, CompletedRootsSetting)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	paths := strings.Split(value, "\n")
	// This is Curator's working tree in the deployed container, not Runner's
	// /processing tree. Account for all of it, including completed siblings.
	if strings.TrimSpace(value) == "" {
		if info, err := os.Stat("/working/monarr"); err == nil && info.IsDir() {
			// Persist discovery so an unavailable mount cannot silently change
			// the inventory scope or erase its last successful report.
			if err := s.db.SetMeta(ctx, CompletedRootsSetting, "/working/monarr"); err != nil {
				return nil, err
			}
			return []string{canonicalCompletedPath("/working/monarr")}, nil
		}
	}
	if strings.TrimSpace(value) == "" {
		clients, err := s.db.ListDownloadClients(ctx)
		if err != nil {
			return nil, err
		}
		for _, c := range clients {
			for _, m := range c.PathMappings {
				paths = append(paths, m.Local)
			}
		}
		for _, r := range receipts {
			if r.Protocol != "manual" && filepath.IsAbs(r.Path) {
				paths = append(paths, filepath.Dir(r.Path))
			}
		}
	}
	seen := map[string]bool{}
	var roots []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" || !filepath.IsAbs(p) {
			continue
		}
		p = filepath.Clean(p)
		if p == string(filepath.Separator) {
			continue
		}
		// Resolve root aliases only; descendants are never followed.
		p = canonicalCompletedPath(p)
		if !seen[p] {
			seen[p] = true
			roots = append(roots, p)
		}
	}
	// Prefer roots that cover other roots through filesystem aliases, then
	// collapse the aliases before applying ordinary ancestor deduplication.
	scores := map[string]int{}
	for _, root := range roots {
		for _, other := range roots {
			if within(root, storagePath(other, []string{root})) {
				scores[root]++
			}
		}
	}
	sort.Slice(roots, func(i, j int) bool {
		if scores[roots[i]] != scores[roots[j]] {
			return scores[roots[i]] > scores[roots[j]]
		}
		return roots[i] < roots[j]
	})
	out := []string{}
	for _, p := range roots {
		p = storagePath(p, out)
		covered := false
		for _, root := range out {
			if within(root, p) {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		out = append(out, "/pool/downloads")
	}
	sort.Strings(out)
	return out, nil
}

// CompletedInventory reads cached reports only. A failed scan keeps the last
// complete inventory, visibly stale, instead of making inaccessible bytes vanish.
func (s *Service) CompletedInventory(ctx context.Context) (CompletedInventory, error) {
	out := CompletedInventory{Roots: []CompletedRoot{}}
	reports, err := s.db.CompletedScans(ctx)
	if err != nil {
		return out, err
	}
	for _, raw := range reports {
		var root CompletedRoot
		if err := json.Unmarshal([]byte(raw), &root); err != nil {
			return out, err
		}
		// Older scans included the completed container as an empty row.
		// Hide it immediately, including when a failed scan retains the cache.
		visible := root.Entries[:0]
		for _, e := range root.Entries {
			if e.Status != "storage" {
				visible = append(visible, e)
			}
		}
		root.Entries = visible
		out.Roots = append(out.Roots, root)
		out.Bytes += root.Bytes
		for _, e := range root.Entries {
			if e.Status != "active" && e.Status != "retained" && e.Status != "storage" {
				out.Attention++
			}
		}
	}
	return out, nil
}

// ScanCompleted runs off the queue poll and importer workers. It is read-only:
// an unmatched folder is evidence of an accounting gap, never deletion authority.
func (s *Service) ScanCompleted(ctx context.Context) error {
	s.completedMu.Lock()
	defer s.completedMu.Unlock()
	return s.scanCompletedLocked(ctx)
}

func (s *Service) scanCompletedLocked(ctx context.Context) error {
	receipts, err := s.db.CompletedReceipts(ctx)
	if err != nil {
		return err
	}
	legacyPaths, err := s.db.StorageReviewPaths(ctx)
	if err != nil {
		return err
	}
	roots, err := s.completedRoots(ctx, receipts)
	if err != nil {
		return err
	}
	pubPaths, err := s.db.ListPublicationPaths(ctx)
	if err != nil {
		return err
	}
	publications := make(map[string]sqlite.Publication, len(pubPaths))
	for _, p := range pubPaths {
		// A record at a root or its storage container is not a payload's
		// (payloadContainer): it claims nothing, so it cannot fence every
		// folder beside it.
		if p.State != "removed" && !payloadContainer(p.Path, roots) {
			publications[storagePath(filepath.Clean(p.Path), roots)] = p
		}
	}
	unremoved, discardable, err := s.db.PublicationStorageFacts(ctx)
	if err != nil {
		return err
	}
	for path := range discardable {
		if canon := storagePath(path, roots); canon != path {
			discardable[canon] = true
		}
	}
	library, err := s.db.ListRootFolders(ctx)
	if err != nil {
		return err
	}
	prior, err := s.CompletedInventory(ctx)
	if err != nil {
		return err
	}
	previous := map[string]CompletedRoot{}
	for _, root := range prior.Roots {
		previous[root.Path] = root
	}
	clients, err := s.db.ListDownloadClients(ctx)
	if err != nil {
		return err
	}
	remove := map[int64]bool{}
	for _, c := range clients {
		remove[c.ID] = c.RemoveCompleted
	}
	// Canonicalize associations without following any descendant during walking.
	for i := range receipts {
		receipts[i].Path = storagePath(receipts[i].Path, roots)
	}
	for i := range legacyPaths {
		legacyPaths[i] = storagePath(legacyPaths[i], roots)
	}
	var failures []error
	for _, path := range roots {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		root := CompletedRoot{Path: path, CheckedAt: time.Now().UTC(), Entries: []CompletedEntry{}}
		var operationIdentity os.FileInfo
		if info, err := os.Stat(path); err != nil {
			root.Error = err.Error()
		} else {
			operationIdentity = info
			observed, identityErr := observeStorageIdentity(path)
			if identityErr != nil {
				root.Error = identityErr.Error()
			} else {
				root.StorageIdentity = observed
				root.ObservedStorageIdentity = observed
				if old, ok := previous[path]; ok && old.StorageIdentity != "" && old.StorageIdentity != observed && !canStrengthenStorageIdentity(path, old.StorageIdentity, observed) {
					root.Error = fmt.Sprintf("expected storage changed: expected %s; observed %s. Restore the expected storage for automatic recovery, or review this intentional change", displayStorageIdentity(old.StorageIdentity), displayStorageIdentity(observed))
				}
			}
		}
		for _, lib := range library {
			p := storagePath(lib.Path, roots)
			if within(p, path) || within(path, p) {
				root.Error = "completed folder overlaps a library root; correct the path configuration"
				break
			}
		}
		if root.Error == "" {
			// Inventory runs in the scheduler, not an HTTP request. Slow network
			// storage must be allowed to finish; shutdown cancellation and the
			// entry limit still bound work without discarding progress after 30s.
			root.Entries, root.Bytes, err = scanCompletedRoot(ctx, path, receipts, remove, scanFences{storageReview: legacyPaths, publications: publications, roots: roots, unremoved: unremoved, discardable: discardable})
			if err != nil {
				root.Error = err.Error()
			} else if info, err := os.Stat(path); err != nil || operationIdentity == nil || !os.SameFile(operationIdentity, info) {
				root.Error = "storage root changed during the scan"
			} else if observed, err := observeStorageIdentity(path); err != nil || observed != root.StorageIdentity {
				root.Error = "expected storage changed during the scan"
			}
		}
		if root.Error != "" {
			if old, ok := previous[path]; ok {
				root.Entries, root.Bytes, root.LastCompleteAt = old.Entries, old.Bytes, old.LastCompleteAt
				root.RootIdentity = old.RootIdentity
				root.StorageIdentity = old.StorageIdentity
			}
			failures = append(failures, fmt.Errorf("%s: %s", path, root.Error))
		} else {
			root.LastCompleteAt = root.CheckedAt
			root.FreeBytes, root.TotalBytes = completedCapacity(path)
		}
		raw, err := json.Marshal(root)
		if err != nil {
			return err
		}
		if err := s.db.SaveCompletedScan(ctx, path, string(raw)); err != nil {
			return err
		}
	}
	for _, old := range prior.Roots {
		selected := false
		for _, root := range roots {
			if root == old.Path {
				selected = true
				break
			}
		}
		if !selected {
			if err := s.db.ForgetCompletedScan(ctx, old.Path); err != nil {
				return err
			}
		}
	}
	return errors.Join(failures...)
}

// scanFences is what classifies an entry beyond its receipts: paths held for
// storage-change review, and the publications claiming directories.
type scanFences struct {
	storageReview []string
	publications  map[string]sqlite.Publication
	// roots are the completed roots, for publicationDirKey.
	roots []string
	// unremoved counts each publication's manifest files still on disk;
	// discardable is the files an operator may discard (nil: list them all).
	unremoved   map[int64]int
	discardable map[string]bool
}

func scanCompletedRoot(ctx context.Context, root string, receipts []sqlite.CompletedReceipt, remove map[int64]bool, fences ...scanFences) ([]CompletedEntry, int64, error) {
	return scanCompletedSelection(ctx, root, "", receipts, remove, fences...)
}

// A selected scan uses the same root identity and fingerprint format as the
// inventory, but never descends into unrelated payloads during deletion.
func scanCompletedSelection(ctx context.Context, root, selected string, receipts []sqlite.CompletedReceipt, remove map[int64]bool, fenceSets ...scanFences) ([]CompletedEntry, int64, error) {
	entries := []CompletedEntry{}
	var fences scanFences
	if len(fenceSets) > 0 {
		fences = fenceSets[0]
	}
	legacyPaths := fences.storageReview
	byPath := map[string]int{}
	fingerprints := map[string]hash.Hash{}
	var rootIdentity any
	count := 0
	var total int64
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if selected != "" && path != root && !within(selected, path) && !within(path, selected) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		count++
		if count > 100000 {
			return fmt.Errorf("scan incomplete: more than 100000 entries")
		}
		if path == root {
			info, err := d.Info()
			if err != nil {
				return err
			}
			rootIdentity = recoveryDirectoryIdentity(info)
			if !d.IsDir() {
				return fmt.Errorf("completed root is not a directory")
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "completed" && d.IsDir() {
			return nil // Walk its children, but do not list the storage container.
		}
		parts := strings.Split(rel, string(filepath.Separator))
		top := filepath.Join(root, parts[0])
		// completed is storage infrastructure when the working tree is the
		// configured root. Its children must each have their own explanation.
		if parts[0] == "completed" && len(parts) > 1 {
			top = filepath.Join(root, parts[0], parts[1])
		}
		i, ok := byPath[top]
		if !ok {
			i = len(entries)
			byPath[top] = i
			e := CompletedEntry{Path: top, Status: "untracked", Reason: "No download record; review or manually import these files", Receipts: []sqlite.CompletedReceipt{}}
			for _, legacyPath := range legacyPaths {
				if within(top, legacyPath) || within(legacyPath, top) {
					e.LegacyReview = true
					e.Status = "legacy_review"
					e.Reason = "The storage under this payload changed; review it file by file before import or deletion"
					break
				}
			}
			for _, r := range receipts {
				// Only a receipt at this payload or beneath it identifies the
				// payload. A shared storage parent cannot identify every child.
				if within(top, r.Path) {
					e.Receipts = append(e.Receipts, r)
					if r.LegacyReview {
						e.LegacyReview = true
					}
				}
			}
			classifyCompleted(&e, remove)
			// A publication claims its directory, any directory containing
			// it and anything inside it: those bytes leave only by the
			// per-file rule, whatever else fences them.
			if pub, ok := publicationOverlapping(fences.publications, top); ok {
				// Its own directory, by identity (publicationDirKey), not by
				// how the row happens to spell it.
				own := publicationDirKey(pub.Path, fences.roots) == publicationDirKey(top, fences.roots)
				classifyPublication(&e, pub, own)
				e.WholeDeletable = own && fences.unremoved != nil && fences.unremoved[pub.ID] == 0 &&
					pub.State != "discovered" && pub.State != "importing" && (pub.Cohort == "live" || !pub.CleanupApprovedAt.IsZero())
			}
			entries = append(entries, e)
			h := sha256.New()
			_, _ = fmt.Fprintf(h, "%v\n", rootIdentity)
			fingerprints[top] = h
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(fingerprints[top], "%q %v %d %d %d\n", path, recoveryDirectoryIdentity(info), info.Size(), info.ModTime().UnixNano(), info.Mode())
		if d.Type()&os.ModeSymlink != 0 {
			entries[i].Status, entries[i].Reason = "symlink", "Contains a symbolic link; target excluded from measured bytes"
		} else if info.Mode().IsRegular() {
			entries[i].Bytes += info.Size()
			entries[i].Files++
			total += info.Size()
			if entries[i].LegacyReview || entries[i].DeliveryManaged {
				entries[i].ReviewFiles = append(entries[i].ReviewFiles, CompletedReviewFile{
					Path: path, SizeBytes: info.Size(), ModifiedAt: info.ModTime().UTC(), Mode: info.Mode().String(),
					SnapshotIdentity: completedReviewFileIdentity(path, info),
				})
			}
		} else if !d.IsDir() {
			entries[i].Status, entries[i].Reason = "untracked", "Contains a special file; review required"
		}
		return nil
	})
	for i := range entries {
		entries[i].Fingerprint = hex.EncodeToString(fingerprints[entries[i].Path].Sum(nil))
		// A publication's directory offers only what may actually be
		// discarded: its unresolved files (placed ones leave automatically).
		if entries[i].DeliveryManaged && fences.discardable != nil {
			kept := entries[i].ReviewFiles[:0]
			for _, f := range entries[i].ReviewFiles {
				if fences.discardable[filepath.Clean(f.Path)] && !entries[i].WholeDeletable {
					kept = append(kept, f)
				}
			}
			entries[i].ReviewFiles = kept
		}
	}
	return entries, total, err
}

func classifyCompleted(e *CompletedEntry, remove map[int64]bool) {
	if len(e.Receipts) == 0 {
		return
	}
	for _, receipt := range e.Receipts {
		if receipt.LegacyReview {
			e.LegacyReview = true
			e.Status, e.Reason = "legacy_review", "The storage under this payload changed; review it file by file before import or deletion"
			return
		}
	}
	if len(e.Receipts) > 1 {
		e.Status, e.Reason = "ambiguous", "Multiple download associations; review before cleanup"
		return
	}
	r := e.Receipts[0]
	if r.DeliveryManaged {
		e.DeliveryManaged = true
		e.Status, e.Reason = "cleanup_pending", "Publication cleanup is per file; each file leaves by its recorded outcome"
		return
	}
	if !r.Live {
		e.Status, e.Reason = "untracked", "Activity record was cleared; historical association retained for review"
		return
	}
	switch r.State {
	case "imported":
		if r.PayloadRemoved {
			e.Status, e.Reason = "untracked", "Previously marked removed; files exist at this path again and need review"
		} else if !remove[r.ClientID] {
			e.Status, e.Reason = "retained", "Import finished; client cleanup is disabled or client was removed"
		} else {
			e.Status, e.Reason = "cleanup_pending", "Import finished but files remain; cleanup needs attention"
		}
	case "failed":
		e.Status, e.Reason = "failed", "Download or import failed; files retained for recovery"
	case "downloaded", "awaiting_import":
		e.Status, e.Reason = "awaiting_import", "Payload is waiting for import"
	default:
		e.Status, e.Reason = "active", "Associated with an active download or import"
	}
}

// classifyPublication explains a directory a publication claims: its files
// leave only by their recorded outcome (contract section 3.4), so the entry
// says which state holds it and why anything is still here. own reports the
// entry is the publication's own directory, not one containing it or inside
// it (storage identity: the row keeps its writer's spelling).
func classifyPublication(e *CompletedEntry, pub sqlite.Publication, own bool) {
	e.DeliveryManaged = true
	if !own {
		e.Status, e.Reason = "retained", "Contains or lies inside publication "+pub.Path+"; its files leave only by their recorded outcome"
		return
	}
	if (pub.State == "discovered" || pub.State == "importing") && !e.LegacyReview && len(e.Receipts) == 1 {
		receipt := e.Receipts[0]
		if receipt.Archived && receipt.DownloadID == pub.DownloadID && filepath.Clean(receipt.Path) == filepath.Clean(e.Path) {
			e.Status, e.Reason = "retained", fmt.Sprintf("Files kept when job #%d moved to History. Open the job to retry cleanup.", pub.DownloadID)
			return
		}
	}
	switch {
	case pub.Cohort == "historical" && pub.CleanupApprovedAt.IsZero():
		e.Status, e.Reason = "retained", "Historical publication (frozen at the pipeline v2 cutover); nothing deletes it until its review batch is approved"
	case pub.ManifestSource == "none" && pub.DownloadID == 0:
		// A record-only publication (no download row, no manifest): nothing
		// can clean it file by file. A live publication whose manifest is
		// read from its directory at import is not one of these.
		e.Status, e.Reason = "retained", "Approved for cleanup, but it has no manifest to remove it file by file; delete it from here"
	case pub.State == "discovered" || pub.State == "importing":
		e.Status, e.Reason = "awaiting_import", "Publication is waiting for import"
	case pub.State == "import_failed":
		e.Status, e.Reason = "failed", "Publication import failed; its files are decided and leave by the per-file cleanup"
	default:
		e.Status, e.Reason = "cleanup_pending", "Publication cleanup is per file; each file leaves by its recorded outcome"
	}
	if e.LegacyReview {
		e.Reason += " — the storage under it was replaced: held for review, nothing is deleted automatically"
	}
	if !pub.CleanupPausedAt.IsZero() {
		e.Reason += " — automatic cleanup paused by an operator"
	}
	if pub.Error != "" {
		e.Reason += " — " + pub.Error
	}
}

// publicationOverlapping finds a publication claiming path: the same
// directory, one containing it, or one inside it.
func publicationOverlapping(pubs map[string]sqlite.Publication, path string) (sqlite.Publication, bool) {
	if p, ok := pubs[path]; ok {
		return p, true
	}
	for dir, p := range pubs {
		if within(dir, path) || within(path, dir) {
			return p, true
		}
	}
	return sqlite.Publication{}, false
}

func completedReviewFileIdentity(path string, info os.FileInfo) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\n%v\n%d\n%d\n%s\n", path, recoveryDirectoryIdentity(info), info.Size(), info.ModTime().UnixNano(), info.Mode())
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Service) CompletedHealth(ctx context.Context) health.Result {
	inventory, err := s.CompletedInventory(ctx)
	if err != nil {
		return health.Warn("completed-folder inventory unavailable: %v", err)
	}
	if len(inventory.Roots) == 0 {
		return health.Warn("completed folders have not been scanned yet")
	}
	for _, root := range inventory.Roots {
		if root.Error != "" {
			return health.Warn("completed folder %s: %s", root.Path, root.Error)
		}
		if time.Since(root.LastCompleteAt) > 3*CompletedScanInterval {
			return health.Warn("completed-folder inventory is stale: %s", root.Path)
		}
	}
	if inventory.Attention > 0 {
		return health.Warn("%d completed-folder entries need attention; %d logical bytes accounted for — see Activity", inventory.Attention, inventory.Bytes)
	}
	return health.OK()
}

// Keep a missing root's cache key stable even when an ancestor is an alias
// (for example /var on macOS). This does not establish mount availability.
func canonicalCompletedPath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	return filepath.Join(canonicalCompletedPath(parent), filepath.Base(path))
}

// storagePath recognizes the common bind-mount alias: the same completed
// directory is exposed as /downloads and under /working/monarr/completed.
// EvalSymlinks alone cannot recognize bind mounts; filesystem identity can.
func storagePath(path string, roots []string) string {
	path = canonicalCompletedPath(path)
	for parent := path; ; parent = filepath.Dir(parent) {
		info, err := os.Stat(parent)
		if err == nil {
			for _, root := range roots {
				for _, candidate := range []string{root, filepath.Join(root, "completed")} {
					other, err := os.Stat(candidate)
					if err == nil && storageSameFile(info, other) {
						rel, err := filepath.Rel(parent, path)
						if err == nil {
							return filepath.Join(candidate, rel)
						}
					}
				}
			}
		}
		if filepath.Dir(parent) == parent {
			break
		}
	}
	return path
}

func (s *Service) ownsDownloadPath(ctx context.Context, path string) bool {
	value, err := s.db.GetMeta(ctx, CompletedRootsSetting)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false
	}
	paths := strings.Split(value, "\n")
	if strings.TrimSpace(value) == "" {
		paths = []string{"/working/monarr"}
	}
	roots := []string{}
	for _, root := range paths {
		root = strings.TrimSpace(root)
		if filepath.IsAbs(root) {
			roots = append(roots, canonicalCompletedPath(root))
		}
	}
	// Ownership of a directory entry follows its parent, not the target of
	// a final symlink. Rooted removal unlinks that link without following it.
	path = filepath.Join(storagePath(filepath.Dir(path), roots), filepath.Base(path))
	for _, root := range roots {
		if path != root && within(root, path) {
			return true
		}
	}
	return false
}

// Injectable identity comparison permits bind-alias regression cases on hosts
// that cannot create bind mounts; production always uses os.SameFile.
var storageSameFile = os.SameFile

func (s *Service) checkStorageIdentity(ctx context.Context, path string) error {
	receipts, err := s.db.CompletedReceipts(ctx)
	if err != nil {
		return err
	}
	configured, err := s.completedRoots(ctx, receipts)
	if err != nil {
		return err
	}
	inventory, err := s.CompletedInventory(ctx)
	if err != nil {
		return err
	}
	byPath := make(map[string]CompletedRoot, len(inventory.Roots))
	for _, root := range inventory.Roots {
		byPath[root.Path] = root
	}
	path = storagePath(path, configured)
	matched := false
	for _, configuredRoot := range configured {
		if !within(configuredRoot, path) {
			continue
		}
		matched = true
		root, ok := byPath[configuredRoot]
		if !ok {
			return fmt.Errorf("automatic storage verification is pending for %s; cleanup will resume after a successful inventory scan", configuredRoot)
		}
		if root.Error != "" {
			return fmt.Errorf("storage verification is incomplete for %s: %s; cleanup will resume after storage is available", configuredRoot, root.Error)
		}
		if root.StorageIdentity == "" {
			return fmt.Errorf("automatic storage verification is pending for %s; cleanup will resume after a successful inventory scan", configuredRoot)
		}
		observed, err := observeStorageIdentity(root.Path)
		if err != nil {
			return fmt.Errorf("storage verification is unavailable for %s: %w; cleanup will retry automatically", configuredRoot, err)
		}
		if observed != root.StorageIdentity && !canStrengthenStorageIdentity(root.Path, root.StorageIdentity, observed) {
			return fmt.Errorf("expected storage changed at %s: expected %s; observed %s; restore the configured storage and automatic verification will resume", configuredRoot, displayStorageIdentity(root.StorageIdentity), displayStorageIdentity(observed))
		}
	}
	if !matched {
		return fmt.Errorf("path %s is outside configured completed storage; storage verification cannot authorize this operation", path)
	}
	return nil
}
