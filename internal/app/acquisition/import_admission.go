package acquisition

import (
	"context"
	"fmt"
	"strings"
	"time"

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

// floorRefusal reports why running this import now would take its store
// below the floor, counting the bytes of imports already admitted to the
// same store and of finished ones the last free-space reading predates. ""
// admits it. With admit, a passing ticket is marked admitted in the same
// critical section, so two workers cannot both spend the same headroom.
func (s *Service) floorRefusal(dest importDest, downloadID int64, admit *importTicket) string {
	if dest.free || dest.store.FloorBytes <= 0 || dest.store.FreeBytes == nil {
		if admit != nil {
			s.importMu.Lock()
			admit.admitted = true
			s.importMu.Unlock()
		}
		return ""
	}
	s.importMu.Lock()
	defer s.importMu.Unlock()
	pending := int64(0)
	for id, t := range s.importJobs {
		if id != downloadID && t.admitted && t.rootID == dest.store.RootID {
			pending += t.bytes
		}
	}
	recent := s.floorDone[:0]
	for _, d := range s.floorDone {
		if time.Since(d.at) > 5*time.Minute {
			continue // long since in every reading
		}
		recent = append(recent, d)
		if d.rootID == dest.store.RootID && !d.at.Before(dest.store.CheckedAt) {
			pending += d.bytes
		}
	}
	s.floorDone = recent
	left := *dest.store.FreeBytes - pending - dest.bytes
	if left >= dest.store.FloorBytes && admit != nil {
		admit.admitted = true
	}
	if left >= dest.store.FloorBytes {
		return ""
	}
	return fmt.Sprintf("is below its %s free-space floor (%s free)",
		storageBytes(dest.store.FloorBytes), storageBytes(*dest.store.FreeBytes))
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
	if job.reserved == dest.device {
		return true // promoted from this device's queue with its slot taken
	}
	if job.reserved != "" {
		// The store moved device since the slot was taken: give it back.
		s.unreserveLocked(job.reserved)
	}
	if slot.active < limit && len(slot.parked) == 0 {
		slot.active++
		return true
	}
	reason := fmt.Sprintf("is busy (%d of %d imports running)", slot.active, limit)
	if dest.store.State() == diskio.StateSaturated {
		reason = "is saturated"
	}
	if job.ticket != nil && s.importJobs[job.dl.ID] == job.ticket {
		job.ticket.wait = reason
	}
	slot.parked = append(slot.parked, job)
	return false
}

// releaseDevice frees the caller's slot and hands it to the next parked job
// of the device, which the caller then runs. If the device's limit has
// risen meanwhile, more parked jobs are promoted to idle workers.
func (s *Service) releaseDevice(device string) (importJob, bool) {
	stores := s.StoreMap(context.Background())
	limit := deviceLimit(stores, device)
	s.importMu.Lock()
	slot := s.deviceSlots[device]
	if slot == nil {
		s.importMu.Unlock()
		return importJob{}, false
	}
	slot.active--
	var next importJob
	more := false
	if len(slot.parked) > 0 && slot.active < limit {
		next = slot.parked[0]
		slot.parked = slot.parked[1:]
		slot.active++
		if next.ticket != nil {
			next.ticket.wait = ""
		}
		more = true
	}
	extra := s.takeRoomLocked(device, slot, limit)
	if slot.active <= 0 && len(slot.parked) == 0 {
		delete(s.deviceSlots, device)
	}
	s.importMu.Unlock()
	s.handOff(extra)
	return next, more
}

// takeRoomLocked reserves a slot for each parked job the device's current
// limit has room for. The caller hands them to workers with handOff.
func (s *Service) takeRoomLocked(device string, slot *deviceSlot, limit int) []importJob {
	var out []importJob
	for len(slot.parked) > 0 && slot.active < limit {
		job := slot.parked[0]
		slot.parked = slot.parked[1:]
		slot.active++
		job.reserved = device
		if job.ticket != nil {
			job.ticket.wait = ""
		}
		out = append(out, job)
	}
	return out
}

// handOff gives reserved jobs to idle workers. One that finds the queue
// full goes back to the head of its device's line with its slot returned.
func (s *Service) handOff(jobs []importJob) {
	for i, job := range jobs {
		select {
		case s.importCh <- job:
		default:
			s.importMu.Lock()
			for j := len(jobs) - 1; j >= i; j-- {
				back := jobs[j]
				device := back.reserved
				s.unreserveLocked(device)
				back.reserved = ""
				slot := s.deviceSlots[device]
				if slot == nil {
					slot = &deviceSlot{}
					s.deviceSlots[device] = slot
				}
				slot.parked = append([]importJob{back}, slot.parked...)
			}
			s.importMu.Unlock()
			return
		}
	}
}

func (s *Service) unreserveLocked(device string) {
	if slot := s.deviceSlots[device]; slot != nil && slot.active > 0 {
		slot.active--
	}
}

// promoteParked runs after a store-map refresh: a device whose limit rose
// (saturation cleared, kind or concurrency changed) takes on parked jobs
// at once instead of one per finished import.
func (s *Service) promoteParked(ctx context.Context) {
	stores := s.StoreMap(ctx)
	var extra []importJob
	s.importMu.Lock()
	for device, slot := range s.deviceSlots {
		extra = append(extra, s.takeRoomLocked(device, slot, deviceLimit(stores, device))...)
	}
	s.importMu.Unlock()
	s.handOff(extra)
}

// runAdmitted is what an import worker does with a dequeued job.
func (s *Service) runAdmitted(job importJob) {
	dest, ok := s.importDestination(job.ctx, job.dl)
	if !ok || dest.free || job.ctx.Err() != nil {
		if job.reserved != "" {
			// Promoted, but it takes no slot after all: pass the slot on.
			if next, more := s.releaseDevice(job.reserved); more {
				next.reserved = job.reserved
				s.handOff([]importJob{next})
			}
		}
		s.runImportTracked(job.ctx, job)
		return
	}
	s.importMu.Lock()
	t := job.ticket
	current := t != nil && s.importJobs[job.dl.ID] == t
	if current {
		t.rootID, t.bytes, t.itemID, t.release = dest.store.RootID, dest.bytes, job.dl.MediaItemID, job.dl.ReleaseTitle
	}
	s.importMu.Unlock()
	var admit *importTicket
	if current {
		admit = t
	}
	if job.reserved == "" { // a promoted job passed its floor before it parked
		if why := s.floorRefusal(dest, job.dl.ID, admit); why != "" {
			s.importMu.Lock()
			if current {
				t.wait = why
			}
			s.floorParked = append(s.floorParked, job)
			s.importMu.Unlock()
			return
		}
	}
	s.importMu.Lock()
	if current {
		t.wait = ""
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
		s.recordFloorDone(job)
		next, more := s.releaseDevice(device)
		if !more {
			return
		}
		job = next
	}
}

// recordFloorDone keeps a finished import's bytes against its store's floor
// until a free-space reading taken after it.
func (s *Service) recordFloorDone(job importJob) {
	if job.ticket == nil || job.ticket.rootID == 0 || job.ticket.bytes <= 0 {
		return
	}
	s.importMu.Lock()
	s.floorDone = append(s.floorDone, floorDone{rootID: job.ticket.rootID, bytes: job.ticket.bytes, at: time.Now()})
	s.importMu.Unlock()
}

// ImportWait is why a queued import is not running yet ("" when it is not
// waiting on its store or device).
func (s *Service) ImportWait(download int64) string {
	s.importMu.Lock()
	var root int64
	why := ""
	if t := s.importJobs[download]; t != nil && t.queued {
		root, why = t.rootID, t.wait
	}
	s.importMu.Unlock()
	if why == "" {
		return ""
	}
	name := ""
	for _, st := range s.StoreMap(context.Background()) {
		if st.RootID == root {
			name = st.Name
		}
	}
	return waitText(name, why)
}

// waitText words a store's condition with the store's current name: a
// ticket keeps only the condition, since the name can change while it waits.
func waitText(store, why string) string {
	if store == "" {
		return "Waiting on disk: its store " + why
	}
	return "Waiting on disk: " + store + " " + why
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
		if ok && s.floorRefusal(dest, job.dl.ID, nil) != "" {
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
	RootID     int64  // the store it writes to
	State      string // running | waiting
	Wait       string // the store's condition, for waitText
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
		out = append(out, StorageImport{DownloadID: id, State: st, Wait: t.wait, Bytes: t.bytes, RootID: t.rootID, ItemID: t.itemID, Release: t.release})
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
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	s := fmt.Sprintf("%.1f", v)
	s = strings.TrimSuffix(s, ".0")
	return s + " " + units[i]
}
