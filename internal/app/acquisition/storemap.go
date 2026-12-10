package acquisition

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pjunod/monarr/internal/app/diskio"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// The store map (ADR 0032): every library store (root folder) with the
// device it sits on, its free space, its limits and the NFS latency Curator
// observes on it.
//
// It is refreshed in the background (storeMapEvery) and read from memory, so
// nothing on an import, offload or request path ever waits on a statfs of a
// share that may be the very disk that is saturated.

const (
	storeMapEvery = 15 * time.Second
	// autoFloorCap and autoFloorShare give the automatic free-space floor:
	// the lesser of 100 GB and 2% of capacity, so a small store is not
	// parked behind a floor larger than it is.
	autoFloorCap   = int64(100 << 30)
	autoFloorShare = 0.02
	statfsTimeout  = 5 * time.Second
)

// StoreInfo is one store in the map.
type StoreInfo struct {
	RootID int64  `json:"rootId"`
	Path   string `json:"path"`
	// Name is a display label: the shortest end of Path no other store
	// shares. It changes when a root is added that shares it, so nothing
	// keys on it; filters and joins use RootID or Path.
	Name string `json:"name"`
	// DeviceID is the declared id, else "fs:<device number>" of the
	// store's filesystem (the identity Offload already uses per volume).
	DeviceID       string `json:"deviceId"`
	DeviceDeclared bool   `json:"deviceDeclared"`
	DeviceKind     string `json:"deviceKind"`
	FreeBytes      *int64 `json:"freeBytes,omitempty"`
	TotalBytes     *int64 `json:"totalBytes,omitempty"`
	// FloorBytes is the effective free-space floor; FloorAuto says it was
	// derived, not set.
	FloorBytes int64 `json:"floorBytes"`
	FloorAuto  bool  `json:"floorAuto"`
	// ImportConcurrency is this store's effective per-device import limit.
	ImportConcurrency int                `json:"importConcurrency"`
	ConcurrencyAuto   bool               `json:"concurrencyAuto"`
	NFS               *diskio.MountState `json:"nfs,omitempty"`
	CheckedAt         time.Time          `json:"checkedAt"`
	Error             string             `json:"error,omitempty"`
	fsDev             string
}

// BelowFloor reports whether the store has less free space than its floor
// (unknown free space is never "below").
func (s StoreInfo) BelowFloor() bool {
	return s.FreeBytes != nil && s.FloorBytes > 0 && *s.FreeBytes < s.FloorBytes
}

// State is the store's latency state; unknown when it is not on NFS or not
// yet observed.
func (s StoreInfo) State() diskio.State {
	if s.NFS == nil || s.NFS.State == "" {
		return diskio.StateUnknown
	}
	return s.NFS.State
}

// ErrInvalidStoreSettings is a store setting outside its allowed range.
var ErrInvalidStoreSettings = errors.New("invalid store settings")

func envImportWorkers() string { return os.Getenv("MONARR_IMPORT_WORKERS") }

type storeMap struct {
	mu       sync.Mutex
	stores   []StoreInfo
	at       time.Time
	registry *diskio.Registry
	monitor  *diskio.Monitor
	// workers is the global import worker count, the auto limit for a
	// device whose kind does not call for less.
	workers int
}

// SetDiskIO wires the claims registry and the latency monitor. Optional:
// without them nothing waits on claims and every store is "unknown".
func (s *Service) SetDiskIO(registry *diskio.Registry, monitor *diskio.Monitor) {
	s.stores.mu.Lock()
	s.stores.registry, s.stores.monitor = registry, monitor
	s.stores.mu.Unlock()
	registry.SetResolver(s.deviceForPath)
}

// DiskIO returns the claims registry (nil when not wired).
func (s *Service) DiskIO() *diskio.Registry {
	s.stores.mu.Lock()
	defer s.stores.mu.Unlock()
	return s.stores.registry
}

// autoConcurrency is the import limit of a device by its kind: a single USB
// disk takes one write stream before it seeks itself to a standstill (field
// data 2026-12-08: 18 TB USB at 100% busy, 6 MB/s), a lone spindle two, and
// an array or SSD everything the worker pool offers.
func autoConcurrency(kind string, workers int) int {
	switch kind {
	case "usb":
		return 1
	case "disk":
		return min(2, workers)
	}
	return workers
}

func autoFloor(total *int64) int64 {
	if total == nil || *total <= 0 {
		return autoFloorCap
	}
	return min(autoFloorCap, int64(float64(*total)*autoFloorShare))
}

// StoreMap returns the last refreshed map, refreshing it first when it has
// never been read (or is older than twice the refresh period).
func (s *Service) StoreMap(ctx context.Context) []StoreInfo {
	s.stores.mu.Lock()
	fresh := !s.stores.at.IsZero() && time.Since(s.stores.at) < 2*storeMapEvery
	out := append([]StoreInfo(nil), s.stores.stores...)
	s.stores.mu.Unlock()
	if fresh {
		return s.withLatency(out)
	}
	if err := s.RefreshStoreMap(ctx); err != nil {
		s.log.Warn("store map refresh failed", "err", err)
	}
	s.stores.mu.Lock()
	out = append([]StoreInfo(nil), s.stores.stores...)
	s.stores.mu.Unlock()
	return s.withLatency(out)
}

// withLatency attaches the monitor's current view to each store.
func (s *Service) withLatency(stores []StoreInfo) []StoreInfo {
	s.stores.mu.Lock()
	mon := s.stores.monitor
	s.stores.mu.Unlock()
	if mon == nil {
		return stores
	}
	for i := range stores {
		if st, ok := mon.For(stores[i].Path); ok {
			stores[i].NFS = &st
		}
	}
	return stores
}

// RefreshStoreMap rereads the roots, their settings and their capacity.
func (s *Service) RefreshStoreMap(ctx context.Context) error {
	roots, err := s.db.ListRootFolders(ctx)
	if err != nil {
		return err
	}
	settings, err := s.db.ListStoreSettings(ctx)
	if err != nil {
		return err
	}
	workers := importWorkerCount(envImportWorkers())
	now := time.Now()
	s.stores.mu.Lock()
	previous := map[int64]StoreInfo{}
	for _, st := range s.stores.stores {
		previous[st.RootID] = st
	}
	s.stores.mu.Unlock()
	out := make([]StoreInfo, 0, len(roots))
	for _, r := range roots {
		st := settings[r.ID]
		info := StoreInfo{RootID: r.ID, Path: r.Path, DeviceKind: st.DeviceKind, CheckedAt: now}
		free, total, dev, statErr := boundedStatfs(r.Path)
		info.FreeBytes, info.TotalBytes, info.fsDev = free, total, dev
		if statErr != "" {
			info.Error = statErr
			// A slow or failed read is not a different disk with unknown
			// room: keep the last good reading, so the device keeps its
			// identity (its slots and claims) and its floor keeps holding.
			if prev, ok := previous[r.ID]; ok && prev.fsDev != "" {
				dev, info.fsDev = prev.fsDev, prev.fsDev
				info.FreeBytes, info.TotalBytes = prev.FreeBytes, prev.TotalBytes
				info.CheckedAt = prev.CheckedAt
			}
		}
		info.DeviceID = strings.TrimSpace(st.DeviceID)
		info.DeviceDeclared = info.DeviceID != ""
		if !info.DeviceDeclared {
			// An NFS store is named by its export, as every app that mounts
			// it sees it; a local one by its filesystem.
			if nfs, ok := s.nfsMount(r.Path); ok && nfs.Source != "" {
				info.DeviceID = nfs.Source
			} else if dev != "" {
				info.DeviceID = "fs:" + dev
			} else {
				info.DeviceID = fmt.Sprintf("store:%d", r.ID)
			}
		}
		if st.FreeFloorBytes != nil {
			info.FloorBytes = *st.FreeFloorBytes
		} else {
			info.FloorBytes, info.FloorAuto = autoFloor(total), true
		}
		if st.ImportConcurrency != nil {
			info.ImportConcurrency = *st.ImportConcurrency
		} else {
			info.ImportConcurrency, info.ConcurrencyAuto = autoConcurrency(st.DeviceKind, workers), true
		}
		out = append(out, info)
	}
	paths := make([]string, len(out))
	for i := range out {
		paths[i] = out[i].Path
	}
	for i, name := range storeNames(paths) {
		out[i].Name = name
	}
	s.stores.mu.Lock()
	s.stores.stores, s.stores.at, s.stores.workers = out, now, workers
	s.stores.mu.Unlock()
	return nil
}

// RunStoreMap refreshes the map until ctx ends.
func (s *Service) RunStoreMap(ctx context.Context) {
	t := time.NewTicker(storeMapEvery)
	defer t.Stop()
	for {
		if err := s.RefreshStoreMap(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("store map refresh failed", "err", err)
		}
		s.reviveFloorParked(ctx)
		s.promoteParked(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// storeNames labels each store by the shortest trailing part of its path
// that no other store's path ends with: /mnt/a/movies and /mnt/b/movies are
// "a/movies" and "b/movies", while a lone /mnt/a/books stays "books". A path
// whose every ending is shared is shown whole.
func storeNames(paths []string) []string {
	parts := make([][]string, len(paths))
	for i, p := range paths {
		parts[i] = strings.FieldsFunc(filepath.Clean(p), func(r rune) bool { return r == filepath.Separator })
	}
	suffix := func(p []string, k int) string { return strings.Join(p[max(0, len(p)-k):], "/") }
	names := make([]string, len(paths))
	for i, p := range parts {
		names[i] = filepath.Clean(paths[i])
		for k := 1; k <= len(p); k++ {
			want, shared := suffix(p, k), false
			for j, q := range parts {
				if j != i && suffix(q, k) == want {
					shared = true
					break
				}
			}
			if !shared {
				names[i] = want
				break
			}
		}
	}
	return names
}

// boundedStatfs reads capacity without letting a hung share hold the caller.
func boundedStatfs(path string) (free, total *int64, dev string, problem string) {
	type res struct {
		free, total *int64
		dev         string
	}
	ch := make(chan res, 1)
	go func() {
		f, t := completedCapacity(path)
		ch <- res{f, t, storeDeviceNumber(path)}
	}()
	select {
	case r := <-ch:
		if r.free == nil {
			return nil, nil, r.dev, "capacity unreadable"
		}
		return r.free, r.total, r.dev, ""
	case <-time.After(statfsTimeout):
		return nil, nil, "", "the share did not answer within 5 s"
	}
}

// storeFor returns the store holding path (longest root prefix).
func storeFor(stores []StoreInfo, path string) (StoreInfo, bool) {
	var best StoreInfo
	found := false
	clean := filepath.Clean(path)
	bestLen := -1
	for _, st := range stores {
		root := filepath.Clean(st.Path)
		prefix := strings.TrimSuffix(root, string(filepath.Separator)) + string(filepath.Separator)
		if (clean == root || strings.HasPrefix(clean, prefix)) && len(root) > bestLen {
			best, found, bestLen = st, true, len(root)
		}
	}
	return best, found
}

// deviceLimit is a device's import limit: the least any of its stores
// allows, and 1 while Curator observes the device saturated.
func deviceLimit(stores []StoreInfo, device string) int {
	limit := 0
	state := diskio.StateUnknown
	for _, st := range stores {
		if st.DeviceID != device {
			continue
		}
		if limit == 0 || st.ImportConcurrency < limit {
			limit = st.ImportConcurrency
		}
		state = diskio.Worse(state, st.State())
	}
	if limit < 1 {
		limit = 1
	}
	if state == diskio.StateSaturated {
		return 1
	}
	return limit
}

// deviceStores groups stores by device, devices in name order.
func deviceStores(stores []StoreInfo) [][]StoreInfo {
	by := map[string][]StoreInfo{}
	var ids []string
	for _, st := range stores {
		if _, ok := by[st.DeviceID]; !ok {
			ids = append(ids, st.DeviceID)
		}
		by[st.DeviceID] = append(by[st.DeviceID], st)
	}
	sort.Slice(ids, func(i, j int) bool { return by[ids[i]][0].Name < by[ids[j]][0].Name })
	out := make([][]StoreInfo, 0, len(ids))
	for _, id := range ids {
		out = append(out, by[id])
	}
	return out
}

// StoreSettingsFor is what Settings edits for one store.
func (s *Service) SetStoreSettings(ctx context.Context, set sqlite.StoreSettings) error {
	set.DeviceID = strings.TrimSpace(set.DeviceID)
	switch set.DeviceKind {
	case "", "usb", "disk", "raid", "ssd":
	default:
		return fmt.Errorf("%w: device kind must be usb, disk, raid or ssd", ErrInvalidStoreSettings)
	}
	if len(set.DeviceID) > 64 || strings.ContainsAny(set.DeviceID, " \t\n") {
		return fmt.Errorf("%w: a device id is up to 64 characters without spaces, such as qnap:usb-20t", ErrInvalidStoreSettings)
	}
	if set.FreeFloorBytes != nil && *set.FreeFloorBytes < 0 {
		return fmt.Errorf("%w: the free-space floor cannot be negative", ErrInvalidStoreSettings)
	}
	if set.ImportConcurrency != nil && (*set.ImportConcurrency < 1 || *set.ImportConcurrency > 64) {
		return fmt.Errorf("%w: concurrent imports is between 1 and 64", ErrInvalidStoreSettings)
	}
	if err := s.db.SetStoreSettings(ctx, set); err != nil {
		return err
	}
	return s.RefreshStoreMap(ctx)
}

// nfsMount is the latency monitor's view of the NFS mount holding path.
func (s *Service) nfsMount(path string) (diskio.MountState, bool) {
	s.stores.mu.Lock()
	mon := s.stores.monitor
	s.stores.mu.Unlock()
	if mon == nil {
		return diskio.MountState{}, false
	}
	return mon.For(path)
}
