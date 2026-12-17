package acquisition

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/app/transfers"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// Storage activity (ADR 0032): one list of everything changing what is on
// the library stores — offloads, after-watching runs, imports writing or
// waiting, re-match moves and source cleanups — each with its progress and
// the title it belongs to. It is read from the durable operations and the
// in-flight registry; it owns no state of its own.

// storageRecent is how long a finished operation stays listed unless it is
// dismissed first.
const storageRecent = 7 * 24 * time.Hour

// StorageOperation is one row.
type StorageOperation struct {
	// ID is "<kind>:<id>", which dismiss and cancel route on.
	ID     string `json:"id"`
	Kind   string `json:"kind"` // offload | after_watching | import | move | cleanup
	ItemID int64  `json:"itemId,omitempty"`
	Title  string `json:"title"`
	// Action and Scope are the second line: "Offload · Whole show".
	Action string `json:"action"`
	Scope  string `json:"scope,omitempty"`
	// State is running | waiting | queued | complete | failed | cancelled |
	// needs_review; StateLabel is what the row says about it.
	State      string `json:"state"`
	StateLabel string `json:"stateLabel"`
	Store      string `json:"store,omitempty"`
	StoreTo    string `json:"storeTo,omitempty"`
	// roots are the stores Store and StoreTo name, for the store filter.
	roots []int64
	// Done and Total are the progress, in Unit (bytes | files); Total 0 is
	// no measured progress.
	Done       int64  `json:"done,omitempty"`
	Total      int64  `json:"total,omitempty"`
	Unit       string `json:"unit,omitempty"`
	Summary    string `json:"summary,omitempty"`
	StartedAt  int64  `json:"startedAt"`
	UpdatedAt  int64  `json:"updatedAt"`
	FinishedAt int64  `json:"finishedAt,omitempty"`
	CanDismiss bool   `json:"canDismiss"`
	CanCancel  bool   `json:"canCancel"`
	// Reacquire is the scope a completed offload freed, for the title
	// page's Re-acquire link.
	Reacquire *OffloadRequest `json:"reacquire,omitempty"`
}

// StorageStoreRow is one store's capacity line.
type StorageStoreRow struct {
	RootID     int64   `json:"rootId"`
	Name       string  `json:"name"`
	Path       string  `json:"path"`
	DeviceID   string  `json:"deviceId"`
	DeviceKind string  `json:"deviceKind"`
	FreeBytes  *int64  `json:"freeBytes,omitempty"`
	TotalBytes *int64  `json:"totalBytes,omitempty"`
	FloorBytes int64   `json:"floorBytes"`
	BelowFloor bool    `json:"belowFloor"`
	State      string  `json:"state"` // ok | strained | saturated | unknown
	LatencyMs  float64 `json:"latencyMs,omitempty"`
	ReadBps    float64 `json:"readBps,omitempty"`
	WriteBps   float64 `json:"writeBps,omitempty"`
	Error      string  `json:"error,omitempty"`
}

// StorageActivity is GET /api/v1/activity/storage.
type StorageActivity struct {
	Stores     []StorageStoreRow  `json:"stores"`
	Operations []StorageOperation `json:"operations"`
}

// StorageFilter narrows the list.
type StorageFilter struct {
	ItemID int64  // one title (the title page)
	RootID int64  // one store
	Search string // title or release text
}

// ErrStorageOperation is a dismiss or cancel the operation does not offer.
var ErrStorageOperation = errors.New("storage operation")

// StorageActivity lists the stores and the operations.
func (s *Service) StorageActivity(ctx context.Context, f StorageFilter) (StorageActivity, error) {
	stores := s.StoreMap(ctx)
	out := StorageActivity{Stores: []StorageStoreRow{}, Operations: []StorageOperation{}}
	for _, st := range stores {
		row := StorageStoreRow{RootID: st.RootID, Name: st.Name, Path: st.Path, DeviceID: st.DeviceID, DeviceKind: st.DeviceKind,
			FreeBytes: st.FreeBytes, TotalBytes: st.TotalBytes, FloorBytes: st.FloorBytes, BelowFloor: st.BelowFloor(),
			State: string(st.State()), Error: st.Error}
		if st.NFS != nil {
			row.LatencyMs, row.ReadBps, row.WriteBps = st.NFS.LatencyMs, st.NFS.ReadBps, st.NFS.WriteBps
		}
		out.Stores = append(out.Stores, row)
	}
	since := time.Now().Add(-storageRecent).UnixMilli()
	nameOf := func(root int64) string {
		for _, st := range stores {
			if st.RootID == root {
				return st.Name
			}
		}
		return ""
	}
	storeOf := func(path string) storeRef {
		if st, ok := storeFor(stores, path); ok {
			return storeRef{name: st.Name, root: st.RootID}
		}
		return storeRef{}
	}
	titles := map[int64]string{}
	titleOf := func(id int64) string {
		if t, ok := titles[id]; ok {
			return t
		}
		t := ""
		if item, err := s.db.GetMediaItemFull(ctx, id); err == nil {
			t = item.Title
		}
		titles[id] = t
		return t
	}
	var ops []StorageOperation

	offloads, err := s.db.StorageOffloads(ctx, since)
	if err != nil {
		return out, err
	}
	for _, op := range offloads {
		if f.ItemID != 0 && op.ItemID != f.ItemID {
			continue
		}
		ops = append(ops, s.offloadRow(ctx, op, storeOf))
	}

	runs, err := s.db.ListAfterWatchingRuns(ctx, f.ItemID, since)
	if err != nil {
		return out, err
	}
	for _, run := range runs {
		row, ok, err := s.afterWatchingRow(ctx, run, titleOf, storeOf)
		if err != nil {
			return out, err
		}
		if ok {
			ops = append(ops, row)
		}
	}

	for _, imp := range s.StorageImports() {
		if f.ItemID != 0 && imp.ItemID != f.ItemID {
			continue
		}
		row := StorageOperation{ID: fmt.Sprintf("import:%d", imp.DownloadID), Kind: "import", ItemID: imp.ItemID,
			Title: s.importTitle(ctx, imp, titleOf), Action: "Import", State: "running", StateLabel: "Copying to library",
			Store: nameOf(imp.RootID), roots: []int64{imp.RootID}, Done: imp.Done, Total: imp.Bytes, Unit: "bytes"}
		if imp.State == "waiting" {
			row.State, row.StateLabel = "waiting", "Waiting for an import worker"
			if imp.Wait != "" {
				row.StateLabel = waitText(row.Store, imp.Wait)
			}
		}
		if live, ok := s.registry.Stage(imp.DownloadID); ok {
			row.StartedAt = live.StartedAt.UnixMilli()
		}
		row.UpdatedAt = time.Now().UnixMilli()
		if row.StartedAt == 0 {
			row.StartedAt = row.UpdatedAt
		}
		ops = append(ops, row)
	}

	moves, err := s.db.OpenRematchOperations(ctx)
	if err != nil {
		return out, err
	}
	for _, op := range moves {
		if f.ItemID != 0 && op.SourceItemID != f.ItemID && op.TargetItemID != f.ItemID {
			continue
		}
		ops = append(ops, moveRow(op, storeOf))
	}

	if f.ItemID == 0 {
		for _, t := range s.Transfers() {
			if t.Stage != transfers.StagePublicationCleanup {
				continue
			}
			row := StorageOperation{ID: fmt.Sprintf("cleanup:%d", t.DownloadID), Kind: "cleanup", Title: t.Title, Action: "Cleanup",
				Scope: "Sources", State: "running", StateLabel: "Removing sources", Store: "/processing",
				StartedAt: t.StartedAt.UnixMilli(), UpdatedAt: time.Now().UnixMilli()}
			if t.Total > 0 {
				row.Done, row.Total, row.Unit = t.Bytes, t.Total, "files"
			}
			ops = append(ops, row)
		}
	}

	needle := strings.ToLower(strings.TrimSpace(f.Search))
	for _, op := range ops {
		if f.RootID != 0 && !slices.Contains(op.roots, f.RootID) {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(op.Title), needle) {
			continue
		}
		out.Operations = append(out.Operations, op)
	}
	// Live work first (newest first), then the finished (newest first).
	sort.SliceStable(out.Operations, func(i, j int) bool {
		a, b := out.Operations[i], out.Operations[j]
		if live(a) != live(b) {
			return live(a)
		}
		return a.UpdatedAt > b.UpdatedAt
	})
	return out, nil
}

func live(op StorageOperation) bool {
	switch op.State {
	case "running", "waiting", "queued":
		return true
	}
	return false
}

func scopeLabel(kind, scope string, season int, episodes []string) string {
	switch scope {
	case "season":
		return seasonLabel(season)
	case "episode":
		if len(episodes) > 0 {
			return episodeRange(episodes)
		}
		return "Episode"
	}
	if kind == string(domain.KindMovie) {
		return "Whole movie"
	}
	return "Whole show"
}

func (s *Service) offloadRow(ctx context.Context, op sqlite.OffloadOperation, storeOf func(string) storeRef) StorageOperation {
	var stored offloadStored
	_ = json.Unmarshal(op.Plan, &stored)
	var result offloadResult
	_ = json.Unmarshal(op.Result, &result)
	row := StorageOperation{ID: "offload:" + op.ID, Kind: "offload", ItemID: op.ItemID, Title: stored.Title, Action: "Offload",
		Scope: scopeLabel(stored.Kind, op.Scope, stored.Request.Season, stored.Labels), StartedAt: op.CreatedAt, UpdatedAt: op.UpdatedAt}
	if row.Title == "" {
		row.Title = stored.Label
	}
	if len(stored.Roots) > 0 {
		row.setStore(storeOf(stored.Roots[0]))
	}
	row.State, row.StateLabel = offloadRowState(op)
	switch {
	case op.State == "complete":
		row.FinishedAt = op.UpdatedAt
		row.Summary = fmt.Sprintf("%s · %s freed", plural(max(result.Files, op.FilesTotal), "file"), storageBytes(op.BytesFreed))
		row.CanDismiss = true
		again := OffloadRequest{Scope: stored.Request.Scope, Season: stored.Request.Season, EpisodeID: stored.Request.EpisodeID}
		if again.Scope == "" {
			again.Scope = op.Scope
		}
		row.Reacquire = &again
	case sqlite.OffloadOpen(op.State):
		row.CanCancel = true
		if st, err := s.GetOffload(ctx, op.ID); err == nil && op.FilesTotal > 0 {
			row.Done, row.Total, row.Unit = int64(st.FilesDone), int64(op.FilesTotal), "files"
		}
	default:
		row.FinishedAt = op.UpdatedAt
		row.CanDismiss = true
	}
	return row
}

func offloadRowState(op sqlite.OffloadOperation) (string, string) {
	switch op.State {
	case "queued":
		if op.LastError != "" {
			return "waiting", op.LastError
		}
		return "queued", "Queued"
	case "deleting":
		return "running", "Deleting files"
	case "waiting":
		return "waiting", orElse(op.LastError, "Waiting for the share")
	case "retrying":
		return "waiting", orElse(op.LastError, "Retrying a file")
	case "stopping":
		return "running", "Stopping"
	case "complete":
		return "complete", "Complete"
	case "cancelled":
		return "cancelled", "Stopped"
	case "needs_review":
		return "needs_review", orElse(op.LastError, "Needs review")
	}
	return "failed", orElse(op.LastError, "Failed")
}

func orElse(s, fallback string) string {
	if s != "" {
		return s
	}
	return fallback
}

func (s *Service) afterWatchingRow(ctx context.Context, run sqlite.AfterWatchingRun, titleOf func(int64) string, storeOf func(string) storeRef) (StorageOperation, bool, error) {
	row := StorageOperation{ID: fmt.Sprintf("after_watching:%d", run.ID), Kind: "after_watching", ItemID: run.ItemID,
		Title: titleOf(run.ItemID), Action: "Watch cleanup", StartedAt: run.StartedAt, UpdatedAt: run.UpdatedAt, CanDismiss: true}
	row.Scope = "After watching"
	if run.WaitDays > 0 {
		row.Scope = fmt.Sprintf("Watched %d+ %s ago", run.WaitDays, map[bool]string{true: "day", false: "days"}[run.WaitDays == 1])
	}
	if path, err := s.db.ImportDestination(ctx, run.ItemID, 0); err == nil {
		row.setStore(storeOf(path))
	}
	switch run.State {
	case "waiting":
		row.State, row.StateLabel = "waiting", orElse(run.Detail, "Waiting")
		row.Summary = plural(run.Targets, "offload") + " to start"
		return row, true, nil
	case "needs_review":
		row.State, row.StateLabel = "needs_review", orElse(run.Detail, "Needs review")
		return row, true, nil
	}
	ops, err := s.db.OffloadsForRun(ctx, run.ID)
	if err != nil {
		return row, false, err
	}
	if len(ops) == 0 {
		return row, false, nil
	}
	episodes, open, failed := 0, 0, 0
	var done, total int64
	for _, op := range ops {
		var result offloadResult
		_ = json.Unmarshal(op.Result, &result)
		var stored offloadStored
		_ = json.Unmarshal(op.Plan, &stored)
		switch {
		case op.State == "complete":
			episodes += max(len(result.Episodes), len(stored.Labels))
			done++
		case sqlite.OffloadOpen(op.State):
			open++
		default:
			failed++
		}
		total++
		if op.UpdatedAt > row.UpdatedAt {
			row.UpdatedAt = op.UpdatedAt
		}
	}
	unit := "episode"
	if run.Mode == "seasons" {
		unit = "season"
		episodes = int(done)
	}
	switch {
	case open > 0:
		row.State, row.StateLabel = "running", "Offloading"
		row.Done, row.Total, row.Unit = done, total, "offloads"
		row.CanDismiss = false
	case failed > 0 && done == 0:
		row.State, row.StateLabel = "failed", "Not offloaded"
		row.FinishedAt = row.UpdatedAt
	default:
		row.State, row.StateLabel = "complete", "Complete"
		row.FinishedAt = row.UpdatedAt
	}
	row.Summary = plural(episodes, unit) + " offloaded"
	return row, true, nil
}

func moveRow(op sqlite.RematchOperation, storeOf func(string) storeRef) StorageOperation {
	var stored rematchStored
	_ = json.Unmarshal(op.Plan, &stored)
	title := stored.Preview.Target.Title
	if title == "" {
		title = stored.Preview.Source.Title
	}
	row := StorageOperation{ID: "move:" + op.ID, Kind: "move", ItemID: op.TargetItemID, Title: title, Action: "Move", Scope: "Re-match",
		StartedAt: op.CreatedAt, UpdatedAt: op.UpdatedAt, CanCancel: true}
	row.setStore(storeOf(stored.Preview.Source.Folder))
	if to := storeOf(orElse(stored.TargetPath, stored.Preview.Target.Folder)); to.root != 0 && !slices.Contains(row.roots, to.root) {
		row.StoreTo, row.roots = to.name, append(row.roots, to.root)
	}
	switch op.State {
	case "queued", "":
		row.State, row.StateLabel = "queued", "Queued"
	default:
		row.State, row.StateLabel = "running", "Moving files"
		if op.LastError != "" {
			row.State, row.StateLabel = "waiting", op.LastError
		}
	}
	row.Done, row.Total, row.Unit = op.BytesDone, op.BytesTotal, "bytes"
	return row
}

// importTitle is the title and the episode(s) an import is for, the way the
// Storage view names it ("Quem Ama Cuida S01E162").
func (s *Service) importTitle(ctx context.Context, imp StorageImport, titleOf func(int64) string) string {
	title := titleOf(imp.ItemID)
	if title == "" {
		return imp.Release
	}
	dl, err := s.db.GetDownload(ctx, imp.DownloadID)
	if err != nil || len(dl.ReservedEpisodes) == 0 {
		if err == nil && dl.Season > 0 {
			return fmt.Sprintf("%s S%02d", title, dl.Season)
		}
		return title
	}
	item, err := s.db.GetMediaItemFull(ctx, imp.ItemID)
	if err != nil {
		return title
	}
	var labels []string
	for _, sn := range item.Seasons {
		for _, e := range sn.Episodes {
			for _, id := range dl.ReservedEpisodes {
				if e.ID == id {
					labels = append(labels, episodeLabel(e))
				}
			}
		}
	}
	sort.Strings(labels)
	if len(labels) == 0 {
		return title
	}
	return title + " " + episodeRange(labels)
}

// DismissStorageOperation hides a finished operation from the lists.
func (s *Service) DismissStorageOperation(ctx context.Context, id string) error {
	kind, ref, _ := strings.Cut(id, ":")
	switch kind {
	case "offload":
		return s.DismissOffload(ctx, ref)
	case "after_watching":
		n, err := strconv.ParseInt(ref, 10, 64)
		if err != nil {
			return fmt.Errorf("%w: no such run", ErrStorageOperation)
		}
		return s.db.DismissAfterWatchingRun(ctx, n)
	case "move":
		return s.DismissRematch(ctx, ref)
	}
	return fmt.Errorf("%w: %s cannot be dismissed", ErrStorageOperation, kind)
}

// DismissFinishedStorage dismisses every finished operation the filter
// lists (the Storage view's "Dismiss finished"), and reports how many. It
// reads the same list as the GET so the rows hidden are the rows shown.
// Live work and rows that need review stay. A row that was dismissed or
// restarted since the list was read is skipped; any other error stops the
// batch and is returned with the count dismissed so far.
func (s *Service) DismissFinishedStorage(ctx context.Context, f StorageFilter) (int, error) {
	act, err := s.StorageActivity(ctx, f)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, op := range act.Operations {
		if !finished(op) {
			continue
		}
		if err := s.DismissStorageOperation(ctx, op.ID); err != nil {
			if errors.Is(err, sqlite.ErrNotFound) || errors.Is(err, ErrInvalidOffload) || errors.Is(err, ErrInvalidRematch) {
				continue // dismissed or restarted meanwhile
			}
			return n, err
		}
		n++
	}
	return n, nil
}

// finished is a row Dismiss finished hides: dismissable, no longer live,
// and not waiting on a decision.
func finished(op StorageOperation) bool {
	return op.CanDismiss && !live(op) && op.State != "needs_review"
}

// CancelStorageOperation stops an operation that can be stopped.
func (s *Service) CancelStorageOperation(ctx context.Context, id string) error {
	kind, ref, _ := strings.Cut(id, ":")
	switch kind {
	case "offload":
		return s.StopOffload(ctx, ref)
	case "move":
		return s.CancelRematch(ctx, ref)
	}
	return fmt.Errorf("%w: %s cannot be cancelled here", ErrStorageOperation, kind)
}

// storeRef is the store a path is on: its name, shown, and its root, which
// the store filter matches.
type storeRef struct {
	name string
	root int64
}

func (op *StorageOperation) setStore(st storeRef) {
	op.Store = st.name
	if st.root != 0 {
		op.roots = append(op.roots, st.root)
	}
}
