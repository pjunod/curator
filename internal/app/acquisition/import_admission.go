package acquisition

import (
	"context"
	"fmt"
	"strings"

	"github.com/pjunod/monarr/internal/app/diskio"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// Import admission per store and device (ADR 0032).
//
// Both limits are applied by the worker that dequeues a job, before it takes
// any lock or writes a byte:
//
//   - The free-space floor. A job that would take its store below the floor
//     (counting the bytes of imports already admitted to that store) is
//     parked with its reason, and the store-map refresh re-offers it to the
//     workers once there is room. It is not refused at enqueue: a manual
//     import or a retry treats a refused enqueue as a failure, and running
//     out of room is a wait, not a failure.
//   - The per-device concurrency. A job whose device is at its limit is
//     parked on that device, in arrival order; when a slot frees, the worker
//     releasing it runs the next parked job of that device.
//
// Either way the worker moves on at once, so imports to other disks never
// queue behind a full or saturated one, and a parked job holds no worker,
// lock or claim. A restart loses nothing: client-backed imports are offered
// again by the next sweep and manual ones by startup recovery.
//
// Imports that move no bytes onto the store (a hard link or rename within the
// same filesystem) take neither limit.

// importDest is where one job writes.
type importDest struct {
	store  StoreInfo
	device string
	bytes  int64
	free   bool // a same-filesystem link: no bytes written
}

type deviceSlot struct {
	active int
	parked []importJob
}

// importDestination resolves the store a job writes to. ok is false when
// the title has no folder in a registered store, and the job runs unlimited
// (it fails or waits on its own terms, as before).
func (s *Service) importDestination(ctx context.Context, dl sqlite.Download) (importDest, bool) {
	if dl.MediaItemID == 0 {
		return importDest{}, false
	}
	path, err := s.db.ImportDestination(ctx, dl.MediaItemID, dl.CopyID)
	if err != nil || path == "" {
		return importDest{}, false
	}
	store, ok := storeFor(s.StoreMap(ctx), path)
	if !ok {
		return importDest{}, false
	}
	d := importDest{store: store, device: store.DeviceID, bytes: dl.Size}
	src := dl.ImportPath
	if src == "" {
		src = dl.SavePath
	}
	if src != "" && store.fsDev != "" && storeDeviceNumber(src) == store.fsDev {
		d.free = true
	}
	return d, true
}

// floorRefusal reports why queuing this import now would take its store
// below the floor, counting the bytes of imports already queued or running
// to the same store. "" admits it.
func (s *Service) floorRefusal(dest importDest, downloadID int64) string {
	if dest.free || dest.store.FloorBytes <= 0 || dest.store.FreeBytes == nil {
		return ""
	}
	s.importMu.Lock()
	pending := int64(0)
	for id, t := range s.importJobs {
		if id != downloadID && t.admitted && t.rootID == dest.store.RootID {
			pending += t.bytes
		}
	}
	s.importMu.Unlock()
	left := *dest.store.FreeBytes - pending - dest.bytes
	if left >= dest.store.FloorBytes {
		return ""
	}
	return fmt.Sprintf("Waiting on disk: %s is below its %s free-space floor (%s free)",
		dest.store.Name, storageBytes(dest.store.FloorBytes), storageBytes(*dest.store.FreeBytes))
}

// admitToDevice takes a device slot for job, or parks it. It reports whether
// the caller should run the job now.
func (s *Service) admitToDevice(dest importDest, job importJob) bool {
	stores := s.StoreMap(context.WithoutCancel(job.ctx))
	limit := deviceLimit(stores, dest.device)
	s.importMu.Lock()
	defer s.importMu.Unlock()
	if s.deviceSlots == nil {
		s.deviceSlots = map[string]*deviceSlot{}
	}
	slot := s.deviceSlots[dest.device]
	if slot == nil {
		slot = &deviceSlot{}
		s.deviceSlots[dest.device] = slot
	}
	if slot.active < limit && len(slot.parked) == 0 {
		slot.active++
		return true
	}
	reason := fmt.Sprintf("Waiting on disk: %s is busy (%d of %d imports running)", dest.store.Name, slot.active, limit)
	if dest.store.State() == diskio.StateSaturated {
		reason = fmt.Sprintf("Waiting on disk: %s is saturated", dest.store.Name)
	}
	if job.ticket != nil && s.importJobs[job.dl.ID] == job.ticket {
		job.ticket.wait = reason
	}
	slot.parked = append(slot.parked, job)
	return false
}

// releaseDevice frees the caller's slot and hands it to the next parked job
// of the device, which the caller then runs.
func (s *Service) releaseDevice(device string) (importJob, bool) {
	stores := s.StoreMap(context.Background())
	limit := deviceLimit(stores, device)
	s.importMu.Lock()
	defer s.importMu.Unlock()
	slot := s.deviceSlots[device]
	if slot == nil {
		return importJob{}, false
	}
	slot.active--
	if len(slot.parked) > 0 && slot.active < limit {
		next := slot.parked[0]
		slot.parked = slot.parked[1:]
		slot.active++
		if next.ticket != nil {
			next.ticket.wait = ""
		}
		return next, true
	}
	if slot.active <= 0 && len(slot.parked) == 0 {
		delete(s.deviceSlots, device)
	}
	return importJob{}, false
}

// runAdmitted is what an import worker does with a dequeued job.
func (s *Service) runAdmitted(job importJob) {
	dest, ok := s.importDestination(job.ctx, job.dl)
	if !ok || dest.free || job.ctx.Err() != nil {
		s.runImportTracked(job.ctx, job)
		return
	}
	s.importMu.Lock()
	t := job.ticket
	current := t != nil && s.importJobs[job.dl.ID] == t
	if current {
		t.rootID, t.bytes, t.store, t.itemID, t.release = dest.store.RootID, dest.bytes, dest.store.Name, job.dl.MediaItemID, job.dl.ReleaseTitle
	}
	s.importMu.Unlock()
	if why := s.floorRefusal(dest, job.dl.ID); why != "" {
		s.importMu.Lock()
		if current {
			t.wait = why
		}
		s.floorParked = append(s.floorParked, job)
		s.importMu.Unlock()
		return
	}
	s.importMu.Lock()
	if current {
		t.admitted, t.wait = true, ""
	}
	s.importMu.Unlock()
	if !s.admitToDevice(dest, job) {
		return
	}
	device := dest.device
	for {
		release := s.DiskIO().Hold(diskio.Claim{DeviceID: device, Class: diskio.ClassImport, Kind: "import",
			Title: job.dl.ReleaseTitle, BytesEst: job.dl.Size})
		s.runImportTracked(job.ctx, job)
		release()
		next, more := s.releaseDevice(device)
		if !more {
			return
		}
		job = next
	}
}

// ImportWait is why a queued import is not running yet ("" when it is not
// waiting on its store or device).
func (s *Service) ImportWait(download int64) string {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	if t := s.importJobs[download]; t != nil && t.queued {
		return t.wait
	}
	return ""
}

// reviveFloorParked re-offers jobs parked on a floor to the workers once
// their store has room (called after each store-map refresh).
func (s *Service) reviveFloorParked(ctx context.Context) {
	s.importMu.Lock()
	parked := s.floorParked
	s.floorParked = nil
	s.importMu.Unlock()
	var keep []importJob
	for _, job := range parked {
		if job.ctx.Err() != nil {
			s.offerImport(job, &keep) // let a worker release its ownership
			continue
		}
		dest, ok := s.importDestination(ctx, job.dl)
		if ok && s.floorRefusal(dest, job.dl.ID) != "" {
			keep = append(keep, job)
			continue
		}
		s.offerImport(job, &keep)
	}
	if len(keep) > 0 {
		s.importMu.Lock()
		s.floorParked = append(keep, s.floorParked...)
		s.importMu.Unlock()
	}
}

func (s *Service) offerImport(job importJob, keep *[]importJob) {
	select {
	case s.importCh <- job:
	default:
		*keep = append(*keep, job)
	}
}

// StorageImport is one import the Storage activity view shows: running,
// parked on its device, or refused by its store's floor.
type StorageImport struct {
	DownloadID int64
	ItemID     int64
	Release    string
	Store      string
	State      string // running | waiting
	Wait       string
	Bytes      int64
	Done       int64
}

// StorageImports lists imports writing to, or waiting on, library stores.
func (s *Service) StorageImports() []StorageImport {
	s.importMu.Lock()
	out := make([]StorageImport, 0, len(s.importJobs))
	for id, t := range s.importJobs {
		if t.rootID == 0 {
			continue
		}
		st := "running"
		if t.queued {
			st = "waiting"
		}
		out = append(out, StorageImport{DownloadID: id, State: st, Wait: t.wait, Bytes: t.bytes, Store: t.store, ItemID: t.itemID, Release: t.release})
	}
	s.importMu.Unlock()
	for i := range out {
		if live, ok := s.registry.Stage(out[i].DownloadID); ok && live.Stage == "importing" {
			out[i].Done = live.Bytes
			if live.Total > 0 {
				out[i].Bytes = live.Total
			}
		}
	}
	return out
}

func storageBytes(n int64) string {
	units := []string{"B", "KB", "MB", "GB", "TB", "PB"}
	v := float64(n)
	i := 0
	for v >= 1000 && i < len(units)-1 {
		v /= 1000
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	s := fmt.Sprintf("%.1f", v)
	s = strings.TrimSuffix(s, ".0")
	return s + " " + units[i]
}
