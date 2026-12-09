package acquisition

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/app/diskio"
	"github.com/pjunod/monarr/internal/app/transfers"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// Peers are listed with their own devices; a claim on a device Curator does
// not know is placed by the paths of that device's stores, and a peer with
// no report yet is still listed, with nothing placed.
func TestSystemIOWithPeersPlacesPeerClaims(t *testing.T) {
	s := &Service{}
	reg := diskio.NewRegistry()
	s.SetDiskIO(reg, nil)
	withStores(s, StoreInfo{RootID: 1, Name: "20T", Path: "/mnt/20t", DeviceID: "nas:/20T", DeviceKind: "usb", FreeBytes: i64(10), TotalBytes: i64(100)})
	reg.SetPeer("cinema", &diskio.Report{App: "cinema", GeneratedAt: time.Now(),
		Devices: []diskio.Device{
			{DeviceID: "cinema-disk", Stores: []diskio.Store{{Name: "TV", Path: "/elsewhere/tv"}, {Name: "20T", Path: "/mnt/20t/TV"}}},
			{DeviceID: "orphan", Stores: []diskio.Store{{Name: "x", Path: "/nowhere"}}},
		},
		Claims: []diskio.Claim{
			{App: "cinema", DeviceID: "nas:/20T", Class: diskio.ClassPlayback},
			{App: "cinema", DeviceID: "cinema-disk", Class: diskio.ClassPlayback},
			{App: "cinema", DeviceID: "orphan", Class: diskio.ClassScan},
		}}, nil)
	reg.SetPeer("other", nil, nil)

	view := s.SystemIOWithPeers(context.Background())
	if view.App != "curator" || len(view.Devices) != 1 || view.Devices[0].DeviceID != "nas:/20T" {
		t.Fatalf("own report: %+v", view.Report)
	}
	byName := map[string]PeerView{}
	for _, p := range view.Peers {
		byName[p.Name] = p
	}
	cin := byName["cinema"]
	if cin.FetchedAt == nil || len(cin.Devices) != 2 || len(cin.Claims) != 3 {
		t.Fatalf("cinema view: %+v", cin)
	}
	for i, want := range []string{"nas:/20T", "nas:/20T", ""} {
		if got := cin.Claims[i].CuratorDeviceID; got != want {
			t.Errorf("claim %d placed on %q, want %q", i, got, want)
		}
	}
	if other, ok := byName["other"]; !ok || len(other.Claims) != 0 || len(other.Devices) != 0 {
		t.Fatalf("a peer without a report: %+v", other)
	}
}

// A library scan holds one scan claim per device, released together.
func TestHoldScanClaimsOncePerDevice(t *testing.T) {
	s := &Service{}
	reg := diskio.NewRegistry()
	s.SetDiskIO(reg, nil)
	withStores(s,
		StoreInfo{RootID: 1, Name: "a", Path: "/a", DeviceID: "d1"},
		StoreInfo{RootID: 2, Name: "b", Path: "/b", DeviceID: "d1"},
		StoreInfo{RootID: 3, Name: "c", Path: "/c", DeviceID: "d2"})
	release := s.HoldScanClaims()
	claims := reg.Claims()
	if len(claims) != 2 {
		t.Fatalf("claims = %+v", claims)
	}
	for _, c := range claims {
		if c.Class != diskio.ClassScan || c.Kind != "library_scan" {
			t.Fatalf("claim = %+v", c)
		}
	}
	release()
	if n := len(reg.Claims()); n != 0 {
		t.Fatalf("%d claims left after release", n)
	}
	if s.deviceForPath("/b/Show") != "d1" || s.deviceForPath("/nope") != "" {
		t.Fatal("deviceForPath reads the cached map")
	}
}

func TestOffloadRowStateCoversEveryState(t *testing.T) {
	for _, tc := range []struct {
		state, lastErr, wantState, wantLabel string
	}{
		{"queued", "", "queued", "Queued"},
		{"queued", "Waiting on 20T: Curator is importing to it", "waiting", "Waiting on 20T: Curator is importing to it"},
		{"deleting", "", "running", "Deleting files"},
		{"waiting", "", "waiting", "Waiting for the share"},
		{"waiting", "share down", "waiting", "share down"},
		{"retrying", "", "waiting", "Retrying a file"},
		{"stopping", "", "running", "Stopping"},
		{"complete", "", "complete", "Complete"},
		{"cancelled", "", "cancelled", "Stopped"},
		{"needs_review", "", "needs_review", "Needs review"},
		{"failed", "", "failed", "Failed"},
		{"failed", "disk gone", "failed", "disk gone"},
	} {
		st, label := offloadRowState(sqlite.OffloadOperation{State: tc.state, LastError: tc.lastErr})
		if st != tc.wantState || label != tc.wantLabel {
			t.Errorf("%s/%q = %s %q, want %s %q", tc.state, tc.lastErr, st, label, tc.wantState, tc.wantLabel)
		}
	}
}

func TestMoveRow(t *testing.T) {
	storeOf := func(p string) storeRef {
		switch {
		case len(p) >= 5 && p[:5] == "/mnt/":
			return storeRef{"media", 1}
		case len(p) >= 5 && p[:5] == "/20t/":
			return storeRef{"20T", 2}
		}
		return storeRef{}
	}
	plan := func(v rematchStored) json.RawMessage { b, _ := json.Marshal(v); return b }
	queued := moveRow(sqlite.RematchOperation{ID: "m1", TargetItemID: 7, State: "queued", BytesDone: 1, BytesTotal: 10,
		Plan: plan(rematchStored{Preview: RematchPreview{Source: RematchItemRef{Title: "Old", Folder: "/mnt/Old"}, Target: RematchItemRef{Title: "New", Folder: "/20t/New"}}})}, storeOf)
	if queued.ID != "move:m1" || queued.Title != "New" || queued.Store != "media" || queued.StoreTo != "20T" ||
		!slices.Equal(queued.roots, []int64{1, 2}) || queued.State != "queued" || queued.Done != 1 || queued.Total != 10 || queued.Unit != "bytes" || !queued.CanCancel {
		t.Fatalf("queued move: %+v", queued)
	}
	same := moveRow(sqlite.RematchOperation{ID: "m2", State: "moving",
		Plan: plan(rematchStored{TargetPath: "/mnt/Else", Preview: RematchPreview{Source: RematchItemRef{Title: "Only source", Folder: "/mnt/Old"}}})}, storeOf)
	if same.Title != "Only source" || same.StoreTo != "" || same.State != "running" || same.StateLabel != "Moving files" {
		t.Fatalf("running move on one store: %+v", same)
	}
	stuck := moveRow(sqlite.RematchOperation{ID: "m3", State: "moving", LastError: "Waiting for the share"}, storeOf)
	if stuck.State != "waiting" || stuck.StateLabel != "Waiting for the share" {
		t.Fatalf("waiting move: %+v", stuck)
	}
}

// A watch-cleanup run is listed as waiting or needs review on its own, and
// otherwise by the offloads it started; a run that started none is hidden.
func TestAfterWatchingRow(t *testing.T) {
	svc, db, _ := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	root, err := db.AddRootFolder(ctx, t.TempDir(), domain.KindMixed)
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateMediaItem(ctx, domain.MediaItem{Kind: domain.KindSeries, Title: "Show", Path: root.Path + "/Show", RootFolderID: root.ID, QualityProfileID: 1})
	if err != nil {
		t.Fatal(err)
	}
	titleOf := func(int64) string { return "Show" }
	storeOf := func(string) storeRef { return storeRef{"media", 1} }
	row := func(run sqlite.AfterWatchingRun) (StorageOperation, bool) {
		t.Helper()
		r, ok, err := svc.afterWatchingRow(ctx, run, titleOf, storeOf)
		if err != nil {
			t.Fatal(err)
		}
		return r, ok
	}

	w, ok := row(sqlite.AfterWatchingRun{ID: 1, ItemID: id, State: "waiting", WaitDays: 1, Targets: 2})
	if !ok || w.State != "waiting" || w.StateLabel != "Waiting" || w.Scope != "Watched 1+ day ago" || w.Summary != "2 offloads to start" || w.Store != "media" {
		t.Fatalf("waiting: %+v", w)
	}
	r, ok := row(sqlite.AfterWatchingRun{ID: 2, ItemID: id, State: "needs_review", Detail: "Cinema keeps no history", WaitDays: 3})
	if !ok || r.State != "needs_review" || r.StateLabel != "Cinema keeps no history" || r.Scope != "Watched 3+ days ago" {
		t.Fatalf("needs review: %+v", r)
	}
	if _, ok := row(sqlite.AfterWatchingRun{ID: 3, ItemID: id, State: "started"}); ok {
		t.Fatal("a run with no offloads is not listed")
	}

	add := func(opID string, run int64, state string, plan string, updated int64) {
		t.Helper()
		if _, err := db.W.ExecContext(ctx, `INSERT INTO offload_operations(operation_id,request_id,fingerprint,state,media_item_id,scope,plan,result,files_total,bytes_total,bytes_freed,last_error,created_at,updated_at,after_watching_run_id)
			VALUES(?,?,?,?,?,?,?,?,0,0,0,'',1,?,?)`, opID, "req-"+opID, "fp", state, id, "episode", plan, `{}`, updated, run); err != nil {
			t.Fatal(err)
		}
	}
	add("a", 4, "complete", `{"labels":["S01E01","S01E02"]}`, 50)
	add("b", 4, "deleting", `{}`, 60)
	running, ok := row(sqlite.AfterWatchingRun{ID: 4, ItemID: id, State: "started", Mode: "episodes", UpdatedAt: 10})
	if !ok || running.State != "running" || running.Done != 1 || running.Total != 2 || running.Unit != "offloads" || running.CanDismiss || running.UpdatedAt != 60 {
		t.Fatalf("running: %+v", running)
	}
	add("c", 5, "complete", `{}`, 70)
	add("d", 5, "complete", `{}`, 80)
	seasons, _ := row(sqlite.AfterWatchingRun{ID: 5, ItemID: id, State: "started", Mode: "seasons"})
	if seasons.State != "complete" || seasons.Summary != "2 seasons offloaded" || seasons.FinishedAt != 80 {
		t.Fatalf("seasons: %+v", seasons)
	}
	add("e", 6, "failed", `{}`, 90)
	failed, _ := row(sqlite.AfterWatchingRun{ID: 6, ItemID: id, State: "started", Mode: "episodes"})
	if failed.State != "failed" || failed.StateLabel != "Not offloaded" || failed.Summary != "0 episodes offloaded" {
		t.Fatalf("failed: %+v", failed)
	}
}

// Parked on a floor, a job goes back to the workers once its store has room,
// its context ended (so a worker releases it), or its store is unknown; a
// full worker queue keeps it parked.
func TestReviveFloorParked(t *testing.T) {
	s := newAdmissionService()
	s.importCh = make(chan importJob, 1)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	s.floorParked = []importJob{
		{dl: sqlite.Download{ID: 1}, ctx: gone},
		{dl: sqlite.Download{ID: 2}, ctx: context.Background()},
	}
	s.reviveFloorParked(context.Background())
	if got := (<-s.importCh).dl.ID; got != 1 {
		t.Fatalf("offered %d first", got)
	}
	if len(s.floorParked) != 1 || s.floorParked[0].dl.ID != 2 {
		t.Fatalf("a full queue keeps the rest parked: %+v", s.floorParked)
	}
	s.reviveFloorParked(context.Background())
	if got := (<-s.importCh).dl.ID; got != 2 || len(s.floorParked) != 0 {
		t.Fatalf("then the next: %d, parked %d", got, len(s.floorParked))
	}
}

// The Storage view lists imports to library stores, running or waiting,
// with live progress from the transfer registry.
func TestStorageImports(t *testing.T) {
	s := newAdmissionService()
	reg := transfers.New()
	s.SetRegistry(reg)
	s.importJobs[1] = &importTicket{rootID: 1, bytes: 100, itemID: 9, release: "Show.S01E01"}
	s.importJobs[2] = &importTicket{rootID: 1, bytes: 50, queued: true, wait: "is busy"}
	s.importJobs[3] = &importTicket{queued: true} // no store yet: not listed
	h := reg.Begin(transfers.Transfer{DownloadID: 1, Stage: "importing"})
	h.Bytes(40, 200)
	defer h.End()

	got := map[int64]StorageImport{}
	for _, imp := range s.StorageImports() {
		got[imp.DownloadID] = imp
	}
	if len(got) != 2 {
		t.Fatalf("imports = %+v", got)
	}
	if r := got[1]; r.State != "running" || r.Done != 40 || r.Bytes != 200 || r.ItemID != 9 || r.Release != "Show.S01E01" || r.RootID != 1 {
		t.Fatalf("running: %+v", r)
	}
	if w := got[2]; w.State != "waiting" || w.Wait != "is busy" || w.Bytes != 50 || w.Done != 0 {
		t.Fatalf("waiting: %+v", w)
	}
	// A finished import's bytes are remembered against its store's floor.
	s.recordFloorDone(importJob{ticket: s.importJobs[1]})
	s.recordFloorDone(importJob{ticket: s.importJobs[3]})
	s.recordFloorDone(importJob{})
	if len(s.floorDone) != 1 || s.floorDone[0].rootID != 1 || s.floorDone[0].bytes != 100 {
		t.Fatalf("floorDone = %+v", s.floorDone)
	}
}

// A worker's path through admission: refused by the floor it parks with the
// reason; on a busy device it parks behind the device; otherwise it runs
// under an import claim, records its bytes and frees its slot.
func TestRunAdmittedParksOrRuns(t *testing.T) {
	svc, db, _ := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	root, err := db.AddRootFolder(ctx, t.TempDir(), domain.KindMixed)
	if err != nil {
		t.Fatal(err)
	}
	item, err := db.CreateMediaItem(ctx, domain.MediaItem{Kind: domain.KindMovie, Title: "Film", Path: root.Path + "/Film", RootFolderID: root.ID, QualityProfileID: 1})
	if err != nil {
		t.Fatal(err)
	}
	reg := diskio.NewRegistry()
	svc.SetDiskIO(reg, nil)
	store := StoreInfo{RootID: root.ID, Name: "Media", Path: root.Path, DeviceID: "d", ImportConcurrency: 1, FreeBytes: i64(100), FloorBytes: 80}
	withStores(svc, store)
	job := func(id int64) importJob {
		tk := &importTicket{queued: true, rootID: root.ID, cancel: func() {}}
		svc.importMu.Lock()
		if svc.importJobs == nil {
			svc.importJobs = map[int64]*importTicket{}
		}
		svc.importJobs[id] = tk
		svc.importMu.Unlock()
		// No such download row: the import itself ends at once.
		return importJob{dl: sqlite.Download{ID: id, MediaItemID: item, Size: 50, ReleaseTitle: "Film.2026"}, ctx: ctx, ticket: tk}
	}

	svc.runAdmitted(job(901))
	if got := svc.ImportWait(901); got != "Waiting on disk: Media is below its 80 B free-space floor (100 B free)" {
		t.Fatalf("floor wait = %q", got)
	}
	if len(svc.floorParked) != 1 {
		t.Fatalf("parked on the floor: %+v", svc.floorParked)
	}

	store.FloorBytes = 0
	withStores(svc, store)
	svc.importMu.Lock()
	svc.deviceSlots = map[string]*deviceSlot{"d": {active: 1}}
	svc.importMu.Unlock()
	svc.runAdmitted(job(902))
	if got := svc.ImportWait(902); got != "Waiting on disk: Media is busy (1 of 1 imports running)" {
		t.Fatalf("device wait = %q", got)
	}

	// The slot frees: the parked job runs on this worker, then the device idles.
	svc.importMu.Lock()
	svc.deviceSlots["d"].active = 0
	svc.deviceSlots["d"].parked = nil
	svc.importMu.Unlock()
	svc.runAdmitted(job(903))
	svc.importMu.Lock()
	_, busy := svc.deviceSlots["d"]
	_, still := svc.importJobs[903]
	done := len(svc.floorDone)
	svc.importMu.Unlock()
	if busy || still || done != 1 || len(reg.Claims()) != 0 {
		t.Fatalf("after running: slot %v, ticket %v, floorDone %d, claims %+v", busy, still, done, reg.Claims())
	}

	// A promoted job whose context ended passes its reserved slot on.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	svc.importMu.Lock()
	svc.deviceSlots["d"] = &deviceSlot{active: 1}
	svc.importMu.Unlock()
	j := job(904)
	j.ctx, j.reserved = gone, "d"
	svc.runAdmitted(j)
	svc.importMu.Lock()
	_, busy = svc.deviceSlots["d"]
	svc.importMu.Unlock()
	if busy {
		t.Fatal("the cancelled job's slot is released")
	}
}
