package acquisition

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/app/diskio"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

func i64(v int64) *int64 { return &v }
func iptr(v int) *int    { return &v }

// withStores installs a store map that StoreMap serves as fresh, without
// reading the database or statfs-ing any disk.
func withStores(s *Service, stores ...StoreInfo) {
	s.stores.mu.Lock()
	s.stores.stores, s.stores.at = stores, time.Now()
	s.stores.mu.Unlock()
}

// newAdmissionService is a bare Service for the in-memory admission state.
func newAdmissionService() *Service {
	s := &Service{}
	s.importJobs = map[int64]*importTicket{}
	return s
}

func TestAutoConcurrencyAndFloor(t *testing.T) {
	for _, tc := range []struct {
		kind    string
		workers int
		want    int
	}{
		{"usb", 8, 1},
		{"disk", 8, 2},
		{"disk", 1, 1},
		{"raid", 8, 8},
		{"ssd", 8, 8},
		{"", 4, 4},
	} {
		if got := autoConcurrency(tc.kind, tc.workers); got != tc.want {
			t.Errorf("autoConcurrency(%q, %d) = %d, want %d", tc.kind, tc.workers, got, tc.want)
		}
	}
	for _, tc := range []struct {
		total *int64
		want  int64
	}{
		{nil, autoFloorCap},
		{i64(0), autoFloorCap},
		{i64(-1), autoFloorCap},
		{i64(1_000_000_000_000), 20_000_000_000},        // 2% of 1 TB
		{i64(20_000_000_000_000), autoFloorCap},         // 2% of 20 TB is above the cap
		{i64(5_368_709_120_000), autoFloorCap},          // exactly the cap
		{i64(100_000_000_000), 2_000_000_000},           // a small store gets a small floor
		{i64(4_000_000_000_000), int64(80_000_000_000)}, // 2% of 4 TB
		{i64(6_000_000_000_000), autoFloorCap},          // capped
	} {
		if got := autoFloor(tc.total); got != tc.want {
			t.Errorf("autoFloor(%v) = %d, want %d", tc.total, got, tc.want)
		}
	}
}

func TestStoreForTakesTheLongestRoot(t *testing.T) {
	stores := []StoreInfo{
		{RootID: 1, Path: "/mnt/media"},
		{RootID: 2, Path: "/mnt/media/tv"},
		{RootID: 3, Path: "/mnt/media/tv-kids/"},
	}
	for _, tc := range []struct {
		path string
		want int64 // 0 = none
	}{
		{"/mnt/media/movies/Dune (2021)", 1},
		{"/mnt/media/tv/Show", 2},
		{"/mnt/media/tv", 2},
		{"/mnt/media/tv-kids/Bluey", 3},
		{"/mnt/media/tvx/Show", 1}, // a sibling sharing a prefix is not inside tv
		{"/mnt/other/Show", 0},
		{"/mnt/media/../other", 0},
	} {
		st, ok := storeFor(stores, tc.path)
		if (tc.want == 0) == ok || (ok && st.RootID != tc.want) {
			t.Errorf("storeFor(%q) = %d,%v; want %d", tc.path, st.RootID, ok, tc.want)
		}
	}
	// A root of "/" holds everything no longer root holds; a longer root
	// written with a trailing slash still wins by its cleaned length.
	wide := []StoreInfo{{RootID: 2, Path: "/mnt/media/"}, {RootID: 1, Path: "/mnt/media/tv"}, {RootID: 9, Path: "/"}}
	for path, want := range map[string]int64{"/srv/Show": 9, "/mnt/media/Film": 2, "/mnt/media/tv/Show": 1} {
		if st, ok := storeFor(wide, path); !ok || st.RootID != want {
			t.Errorf("storeFor(%q) = %d,%v; want %d", path, st.RootID, ok, want)
		}
	}
}

func TestDeviceLimit(t *testing.T) {
	saturated := &diskio.MountState{State: diskio.StateSaturated}
	strained := &diskio.MountState{State: diskio.StateStrained}
	for _, tc := range []struct {
		name   string
		stores []StoreInfo
		want   int
	}{
		{"the least of the device's stores", []StoreInfo{
			{DeviceID: "d", ImportConcurrency: 4}, {DeviceID: "d", ImportConcurrency: 2}, {DeviceID: "other", ImportConcurrency: 1},
		}, 2},
		{"an unknown device runs one at a time", []StoreInfo{{DeviceID: "other", ImportConcurrency: 4}}, 1},
		{"a zero limit is one", []StoreInfo{{DeviceID: "d", ImportConcurrency: 0}}, 1},
		{"saturated is one", []StoreInfo{
			{DeviceID: "d", ImportConcurrency: 4}, {DeviceID: "d", ImportConcurrency: 4, NFS: saturated},
		}, 1},
		{"strained keeps the limit", []StoreInfo{{DeviceID: "d", ImportConcurrency: 4, NFS: strained}}, 4},
		{"saturation elsewhere does not count", []StoreInfo{
			{DeviceID: "d", ImportConcurrency: 3}, {DeviceID: "other", ImportConcurrency: 3, NFS: saturated},
		}, 3},
	} {
		if got := deviceLimit(tc.stores, "d"); got != tc.want {
			t.Errorf("%s: deviceLimit = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestFloorRefusalCountsAdmittedImportsToTheSameStore(t *testing.T) {
	s := newAdmissionService()
	const gb = int64(1 << 30)
	store := StoreInfo{RootID: 1, Name: "Media", FreeBytes: i64(150 * gb), FloorBytes: 100 * gb}
	dest := importDest{store: store, device: "d", bytes: 40 * gb}

	if why := s.floorRefusal(dest, 10, nil); why != "" {
		t.Fatalf("110 GB left is above the 100 GB floor: %q", why)
	}
	// Another admitted import to the same store takes its share first.
	s.importJobs[11] = &importTicket{rootID: 1, bytes: 20 * gb, admitted: true}
	why := s.floorRefusal(dest, 10, nil)
	if why != "is below its 100 GB free-space floor (150 GB free)" {
		t.Fatalf("refusal = %q", why)
	}
	// Not admitted, another store, or the job itself: not counted.
	s.importJobs[11].admitted = false
	s.importJobs[12] = &importTicket{rootID: 2, bytes: 100 * gb, admitted: true}
	s.importJobs[10] = &importTicket{rootID: 1, bytes: 40 * gb, admitted: true}
	if why := s.floorRefusal(dest, 10, nil); why != "" {
		t.Fatalf("only other admitted imports to the same store count: %q", why)
	}
	// Exactly at the floor is admitted.
	s.importJobs[11].admitted, s.importJobs[11].bytes = true, 10*gb
	if why := s.floorRefusal(dest, 10, nil); why != "" {
		t.Fatalf("landing exactly on the floor is admitted: %q", why)
	}
	s.importJobs[11].bytes++
	if s.floorRefusal(dest, 10, nil) == "" {
		t.Fatal("one byte below the floor is refused")
	}
	for name, d := range map[string]importDest{
		"a same-filesystem link writes nothing": {store: store, bytes: 1000 * gb, free: true},
		"no floor":                              {store: StoreInfo{RootID: 1, FreeBytes: i64(0)}, bytes: gb},
		"unknown free space":                    {store: StoreInfo{RootID: 1, FloorBytes: 100 * gb}, bytes: gb},
	} {
		if why := s.floorRefusal(d, 10, nil); why != "" {
			t.Errorf("%s: refused %q", name, why)
		}
	}
}

func TestAdmitToDeviceParksInArrivalOrderAndHandsOff(t *testing.T) {
	s := newAdmissionService()
	usb := StoreInfo{RootID: 1, Name: "USB", DeviceID: "usb", ImportConcurrency: 1}
	withStores(s, usb, StoreInfo{RootID: 2, Name: "Array", DeviceID: "array", ImportConcurrency: 2})
	dest := importDest{store: usb, device: "usb"}
	job := func(id int64) importJob {
		tk := &importTicket{queued: true, rootID: 1}
		s.importJobs[id] = tk
		return importJob{dl: sqlite.Download{ID: id}, ctx: context.Background(), ticket: tk}
	}
	j1, j2, j3 := job(1), job(2), job(3)
	if !s.admitToDevice(dest, j1) {
		t.Fatal("a free device admits")
	}
	if s.admitToDevice(dest, j2) || s.admitToDevice(dest, j3) {
		t.Fatal("a device at its limit parks")
	}
	if got := s.ImportWait(2); got != "Waiting on disk: USB is busy (1 of 1 imports running)" {
		t.Fatalf("parked reason = %q", got)
	}
	// Another device is not held up.
	arr := StoreInfo{RootID: 2, Name: "Array", DeviceID: "array", ImportConcurrency: 2}
	if !s.admitToDevice(importDest{store: arr, device: "array"}, job(4)) {
		t.Fatal("imports to another device never queue behind a full one")
	}

	next, ok := s.releaseDevice("usb")
	if !ok || next.dl.ID != 2 {
		t.Fatalf("the first parked job runs next: %v %+v", ok, next.dl)
	}
	if s.ImportWait(2) != "" {
		t.Fatal("the handed-off job no longer waits")
	}
	next, ok = s.releaseDevice("usb")
	if !ok || next.dl.ID != 3 {
		t.Fatalf("then the second: %v %+v", ok, next.dl)
	}
	if _, ok := s.releaseDevice("usb"); ok {
		t.Fatal("nothing left to hand off")
	}
	s.importMu.Lock()
	_, kept := s.deviceSlots["usb"]
	s.importMu.Unlock()
	if kept {
		t.Fatal("an idle device's slot is dropped")
	}
	if _, ok := s.releaseDevice("never-used"); ok {
		t.Fatal("releasing an unknown device hands nothing off")
	}
}

func TestAdmitToDeviceParkedJobsGoFirstAndSaturationLimitsToOne(t *testing.T) {
	s := newAdmissionService()
	store := StoreInfo{RootID: 1, Name: "NAS", DeviceID: "nas", ImportConcurrency: 2,
		NFS: &diskio.MountState{State: diskio.StateSaturated}}
	withStores(s, store)
	dest := importDest{store: store, device: "nas"}
	mk := func(id int64) importJob {
		tk := &importTicket{queued: true, rootID: 1}
		s.importJobs[id] = tk
		return importJob{dl: sqlite.Download{ID: id}, ctx: context.Background(), ticket: tk}
	}
	if !s.admitToDevice(dest, mk(1)) {
		t.Fatal("first admitted")
	}
	if s.admitToDevice(dest, mk(2)) {
		t.Fatal("a saturated device runs one import")
	}
	if got := s.ImportWait(2); got != "Waiting on disk: NAS is saturated" {
		t.Fatalf("reason = %q", got)
	}
	// The device recovers: limit 2, one running, one parked. A newcomer still
	// parks behind the parked job rather than overtaking it.
	store.NFS = nil
	withStores(s, store)
	if s.admitToDevice(dest, mk(3)) {
		t.Fatal("a newcomer must not overtake a parked job")
	}
	next, ok := s.releaseDevice("nas")
	if !ok || next.dl.ID != 2 {
		t.Fatalf("parked job 2 first: %+v", next.dl)
	}
}

func TestSetStoreSettingsValidatesAndRefreshes(t *testing.T) {
	svc, db, _ := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "Media")
	root, err := db.AddRootFolder(ctx, mkdir(t, dir), domain.KindMixed)
	if err != nil {
		t.Fatal(err)
	}
	for name, set := range map[string]sqlite.StoreSettings{
		"kind":             {RootID: root.ID, DeviceKind: "floppy"},
		"device id spaces": {RootID: root.ID, DeviceID: "my disk"},
		"device id length": {RootID: root.ID, DeviceID: strings.Repeat("x", 65)},
		"negative floor":   {RootID: root.ID, FreeFloorBytes: i64(-1)},
		"zero concurrency": {RootID: root.ID, ImportConcurrency: iptr(0)},
		"concurrency > 64": {RootID: root.ID, ImportConcurrency: iptr(65)},
	} {
		if err := svc.SetStoreSettings(ctx, set); !errors.Is(err, ErrInvalidStoreSettings) {
			t.Errorf("%s: err = %v, want ErrInvalidStoreSettings", name, err)
		}
	}
	if err := svc.SetStoreSettings(ctx, sqlite.StoreSettings{RootID: root.ID + 100}); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("unknown root: %v", err)
	}

	find := func() StoreInfo {
		t.Helper()
		for _, st := range svc.StoreMap(ctx) {
			if st.RootID == root.ID {
				return st
			}
		}
		t.Fatal("store missing from the map")
		return StoreInfo{}
	}
	if err := svc.SetStoreSettings(ctx, sqlite.StoreSettings{RootID: root.ID, DeviceID: "  qnap:usb-20t ", DeviceKind: "usb",
		FreeFloorBytes: i64(5_000_000_000), ImportConcurrency: iptr(3)}); err != nil {
		t.Fatal(err)
	}
	st := find()
	if st.DeviceID != "qnap:usb-20t" || !st.DeviceDeclared || st.DeviceKind != "usb" || st.FloorBytes != 5_000_000_000 || st.FloorAuto ||
		st.ImportConcurrency != 3 || st.ConcurrencyAuto || st.Name != "Media" {
		t.Fatalf("declared settings not applied: %+v", st)
	}
	// Null limits go back to auto; an undeclared device is the filesystem.
	if err := svc.SetStoreSettings(ctx, sqlite.StoreSettings{RootID: root.ID, DeviceKind: "usb"}); err != nil {
		t.Fatal(err)
	}
	st = find()
	if st.DeviceDeclared || !strings.HasPrefix(st.DeviceID, "fs:") || !st.FloorAuto || st.FloorBytes != autoFloor(st.TotalBytes) ||
		!st.ConcurrencyAuto || st.ImportConcurrency != 1 {
		t.Fatalf("auto settings not applied: %+v", st)
	}
}

func mkdir(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestOffloadYield(t *testing.T) {
	const gb = int64(1 << 30)
	media := StoreInfo{RootID: 1, Name: "Media", DeviceID: "dev1", FreeBytes: i64(500 * gb), FloorBytes: 100 * gb}
	full := StoreInfo{RootID: 2, Name: "Full", DeviceID: "dev2", FreeBytes: i64(10 * gb), FloorBytes: 100 * gb}
	newSvc := func() (*Service, *diskio.Registry) {
		s := &Service{}
		reg := diskio.NewRegistry()
		s.SetDiskIO(reg, nil)
		withStores(s, media, full)
		return s, reg
	}

	if got := (&Service{}).offloadYield([]string{"dev1"}); got != "" {
		t.Fatalf("without a registry nothing waits: %q", got)
	}
	for _, tc := range []struct {
		name    string
		claim   diskio.Claim
		devices []string
		want    string
	}{
		{"an import on the device", diskio.Claim{DeviceID: "dev1", Class: diskio.ClassImport}, []string{"dev1"}, "Waiting on Media: Curator is importing to it"},
		{"a playback on the device", diskio.Claim{DeviceID: "dev1", Class: diskio.ClassPlayback}, []string{"dev1"}, "Waiting on Media: Curator is playing from it"},
		{"a scan does not block", diskio.Claim{DeviceID: "dev1", Class: diskio.ClassScan}, []string{"dev1"}, ""},
		{"another offload does not block", diskio.Claim{DeviceID: "dev1", Class: diskio.ClassOffload}, []string{"dev1"}, ""},
		{"another device does not block", diskio.Claim{DeviceID: "dev2", Class: diskio.ClassImport}, []string{"dev1"}, ""},
		{"below its floor an import does not block", diskio.Claim{DeviceID: "dev2", Class: diskio.ClassImport}, []string{"dev2"}, ""},
		{"below its floor a playback still blocks", diskio.Claim{DeviceID: "dev2", Class: diskio.ClassPlayback}, []string{"dev2"}, "Waiting on Full: Curator is playing from it"},
		{"any of the devices", diskio.Claim{DeviceID: "dev1", Class: diskio.ClassImport}, []string{"dev2", "dev1"}, "Waiting on Media: Curator is importing to it"},
		{"a device outside the map is named by its id", diskio.Claim{DeviceID: "fs:77", Class: diskio.ClassImport}, []string{"fs:77"}, "Waiting on fs:77: Curator is importing to it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, reg := newSvc()
			release := reg.Hold(tc.claim)
			if got := s.offloadYield(tc.devices); got != tc.want {
				t.Fatalf("yield = %q, want %q", got, tc.want)
			}
			release()
			if got := s.offloadYield(tc.devices); got != "" {
				t.Fatalf("after release: %q", got)
			}
		})
	}

	t.Run("a fresh peer claim blocks", func(t *testing.T) {
		s, reg := newSvc()
		reg.SetPeer("cinema", &diskio.Report{App: "cinema", Claims: []diskio.Claim{
			{App: "cinema", DeviceID: "dev1", Class: diskio.ClassPlayback, Kind: "playback"},
		}}, nil)
		if got := s.offloadYield([]string{"dev1"}); got != "Waiting on Media: Cinema is playing from it" {
			t.Fatalf("yield = %q", got)
		}
		// A failed read keeps nothing new; a peer that was never read never blocks.
		reg.RetainPeers(nil)
		reg.SetPeer("cinema", nil, errors.New("down"))
		if got := s.offloadYield([]string{"dev1"}); got != "" {
			t.Fatalf("a peer with no report must not block: %q", got)
		}
	})
}

func TestOffloadWaitReason(t *testing.T) {
	for _, tc := range []struct {
		claim diskio.Claim
		want  string
	}{
		{diskio.Claim{Class: diskio.ClassImport}, "Waiting on Media: Curator is importing to it"},
		{diskio.Claim{App: "curator", Class: diskio.ClassPlayback}, "Waiting on Media: Curator is playing from it"},
		{diskio.Claim{App: "cinema", Class: diskio.ClassPlayback}, "Waiting on Media: Cinema is playing from it"},
		{diskio.Claim{App: "cinema", Class: diskio.ClassImport}, "Waiting on Media: Cinema is importing to it"},
		{diskio.Claim{App: "x", Class: "custom"}, "Waiting on Media: X has higher-priority work on it"},
	} {
		if got := offloadWaitReason("Media", tc.claim); got != tc.want {
			t.Errorf("offloadWaitReason(%+v) = %q, want %q", tc.claim, got, tc.want)
		}
	}
}

func TestScopeLabelAndOffloadRow(t *testing.T) {
	for _, tc := range []struct {
		kind, scope string
		season      int
		eps         []string
		want        string
	}{
		{"series", "season", 2, nil, "Season 2"},
		{"series", "season", 0, nil, "Specials"},
		{"series", "episode", 0, []string{"S01E01", "S01E03"}, "S01E01–E03"},
		{"series", "episode", 0, nil, "Episode"},
		{"movie", "item", 0, nil, "Whole movie"},
		{"series", "item", 0, nil, "Whole show"},
	} {
		if got := scopeLabel(tc.kind, tc.scope, tc.season, tc.eps); got != tc.want {
			t.Errorf("scopeLabel(%q,%q,%d,%v) = %q, want %q", tc.kind, tc.scope, tc.season, tc.eps, got, tc.want)
		}
	}

	svc, _, _ := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	storeOf := func(p string) storeRef {
		if strings.HasPrefix(p, "/mnt/media/") {
			return storeRef{"media", 1}
		}
		return storeRef{}
	}
	done := svc.offloadRow(ctx, sqlite.OffloadOperation{ID: "op1", ItemID: 9, State: "complete", Scope: "season",
		Plan:   []byte(`{"title":"Show","kind":"series","request":{"scope":"season","season":3},"roots":["/mnt/media/Show"]}`),
		Result: []byte(`{"files":3}`), FilesTotal: 2, BytesFreed: 5 << 29, CreatedAt: 10, UpdatedAt: 20}, storeOf)
	if done.ID != "offload:op1" || done.Kind != "offload" || done.Title != "Show" || done.Action != "Offload" || done.Scope != "Season 3" ||
		done.Store != "media" || done.State != "complete" || done.StateLabel != "Complete" || done.FinishedAt != 20 ||
		done.Summary != "3 files · 2.5 GB freed" || !done.CanDismiss || done.CanCancel {
		t.Fatalf("complete row: %+v", done)
	}
	one := svc.offloadRow(ctx, sqlite.OffloadOperation{ID: "op2", State: "complete", Scope: "item",
		Plan: []byte(`{"label":"Dune (2021)","kind":"movie"}`), Result: []byte(`{}`), FilesTotal: 1, BytesFreed: 500}, storeOf)
	if one.Title != "Dune (2021)" || one.Scope != "Whole movie" || one.Summary != "1 file · 500 B freed" || one.Store != "" {
		t.Fatalf("movie row: %+v", one)
	}
	queued := svc.offloadRow(ctx, sqlite.OffloadOperation{ID: "op3", State: "queued", Scope: "episode", LastError: "Waiting on Media: Cinema is playing from it",
		Plan: []byte(`{"title":"Show","kind":"series","episodeLabels":["S01E02"]}`)}, storeOf)
	if queued.State != "waiting" || queued.StateLabel != "Waiting on Media: Cinema is playing from it" || queued.Scope != "S01E02" ||
		!queued.CanCancel || queued.CanDismiss || queued.FinishedAt != 0 {
		t.Fatalf("queued row: %+v", queued)
	}
	failed := svc.offloadRow(ctx, sqlite.OffloadOperation{ID: "op4", State: "failed", Scope: "item", UpdatedAt: 30, Plan: []byte(`{"kind":"series"}`)}, storeOf)
	if failed.State != "failed" || failed.StateLabel != "Failed" || !failed.CanDismiss || failed.CanCancel || failed.FinishedAt != 30 || failed.Scope != "Whole show" {
		t.Fatalf("failed row: %+v", failed)
	}
}

func TestStorageActivityFiltersAndOrders(t *testing.T) {
	svc, db, seriesID := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	mediaDir := mkdir(t, filepath.Join(t.TempDir(), "Media"))
	mediaRoot, err := db.AddRootFolder(ctx, mediaDir, domain.KindMixed)
	if err != nil {
		t.Fatal(err)
	}
	movieID, err := db.CreateMediaItem(ctx, domain.MediaItem{Kind: domain.KindMovie, Title: "Dune", SortTitle: "dune", Year: 2021,
		IDs: domain.ExternalIDs{TMDB: 438631}, Path: filepath.Join(mediaDir, "Dune (2021)")})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	insert := func(id, state string, item int64, plan string, updated int64) {
		t.Helper()
		if _, err := db.W.ExecContext(ctx, `INSERT INTO offload_operations(operation_id,request_id,fingerprint,state,media_item_id,scope,plan,result,created_at,updated_at)
			VALUES(?,?,'fp',?,?,'item',?,'{}',?,?)`, id, "req-"+id, state, item, plan, updated, updated); err != nil {
			t.Fatal(err)
		}
	}
	// A finished show offload an hour ago; a live movie offload two hours
	// old; a finished one too old to list; a dismissed one.
	insert("show-done", "complete", seriesID, `{"title":"Test Show","kind":"series"}`, now-time.Hour.Milliseconds())
	insert("dune-live", "deleting", movieID, `{"title":"Dune","kind":"movie","roots":["`+filepath.Join(mediaDir, "Dune (2021)")+`"]}`, now-2*time.Hour.Milliseconds())
	insert("ancient", "complete", seriesID, `{"title":"Test Show","kind":"series"}`, now-(8*24*time.Hour).Milliseconds())
	insert("hidden", "complete", seriesID, `{"title":"Test Show","kind":"series"}`, now)
	if _, err := db.W.ExecContext(ctx, `UPDATE offload_operations SET dismissed_at=1 WHERE operation_id='hidden'`); err != nil {
		t.Fatal(err)
	}
	runID, err := db.SaveAfterWatchingRun(ctx, sqlite.AfterWatchingRun{ItemID: seriesID, State: "waiting", Mode: "episodes", WaitDays: 1,
		Targets: 2, Detail: "Waiting on Media: Cinema is playing from it"})
	if err != nil {
		t.Fatal(err)
	}

	ids := func(f StorageFilter) []string {
		t.Helper()
		out, err := svc.StorageActivity(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, op := range out.Operations {
			got = append(got, op.ID)
		}
		return got
	}
	run := "after_watching:" + strconv.FormatInt(runID, 10)
	if got := ids(StorageFilter{}); !slices.Equal(got, []string{run, "offload:dune-live", "offload:show-done"}) {
		t.Fatalf("live first (newest first), then finished: %q", got)
	}
	if got := ids(StorageFilter{ItemID: seriesID}); !slices.Equal(got, []string{run, "offload:show-done"}) {
		t.Fatalf("one title: %q", got)
	}
	if got := ids(StorageFilter{Search: "  DUNE "}); !slices.Equal(got, []string{"offload:dune-live"}) {
		t.Fatalf("search: %q", got)
	}
	if got := ids(StorageFilter{RootID: mediaRoot.ID}); !slices.Equal(got, []string{"offload:dune-live"}) {
		t.Fatalf("store: %q", got)
	}
	if got := ids(StorageFilter{RootID: mediaRoot.ID + 1000}); len(got) != 0 {
		t.Fatalf("an unknown store matches nothing: %q", got)
	}

	out, err := svc.StorageActivity(ctx, StorageFilter{ItemID: seriesID})
	if err != nil {
		t.Fatal(err)
	}
	row := out.Operations[0]
	if row.Kind != "after_watching" || row.Title != "Test Show" || row.State != "waiting" || row.StateLabel != "Waiting on Media: Cinema is playing from it" ||
		row.Scope != "Watched 1+ day ago" || row.Summary != "2 offloads to start" || !row.CanDismiss {
		t.Fatalf("waiting run row: %+v", row)
	}
	found := false
	for _, st := range out.Stores {
		found = found || st.Name == "Media"
	}
	if !found {
		t.Fatalf("stores listed: %+v", out.Stores)
	}

	// Dismissing the run hides it.
	if err := svc.DismissStorageOperation(ctx, run); err != nil {
		t.Fatal(err)
	}
	if got := ids(StorageFilter{ItemID: seriesID}); !slices.Equal(got, []string{"offload:show-done"}) {
		t.Fatalf("after dismiss: %q", got)
	}
}

// Dismiss finished hides only the finished rows the filter lists: live
// work, a waiting run and rows outside the filter stay.
func TestDismissFinishedStorage(t *testing.T) {
	svc, db, seriesID := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	movieID, err := db.CreateMediaItem(ctx, domain.MediaItem{Kind: domain.KindMovie, Title: "Dune", SortTitle: "dune", Year: 2021,
		IDs: domain.ExternalIDs{TMDB: 438631}, Path: filepath.Join(t.TempDir(), "Dune (2021)")})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	insert := func(id, state string, item int64, title string) {
		t.Helper()
		if _, err := db.W.ExecContext(ctx, `INSERT INTO offload_operations(operation_id,request_id,fingerprint,state,media_item_id,scope,plan,result,created_at,updated_at)
			VALUES(?,?,'fp',?,?,'item',?,'{}',?,?)`, id, "req-"+id, state, item, `{"title":"`+title+`","kind":"series"}`, now, now); err != nil {
			t.Fatal(err)
		}
	}
	insert("show-done", "complete", seriesID, "Test Show")
	insert("show-failed", "failed", seriesID, "Test Show")
	insert("dune-done", "complete", movieID, "Dune")
	insert("dune-live", "deleting", movieID, "Dune")
	insert("show-review", "needs_review", seriesID, "Test Show")
	runID, err := db.SaveAfterWatchingRun(ctx, sqlite.AfterWatchingRun{ItemID: seriesID, State: "waiting", Mode: "episodes", WaitDays: 1, Targets: 2})
	if err != nil {
		t.Fatal(err)
	}
	ids := func() []string {
		t.Helper()
		out, err := svc.StorageActivity(ctx, StorageFilter{})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, op := range out.Operations {
			got = append(got, op.ID)
		}
		slices.Sort(got)
		return got
	}
	run := "after_watching:" + strconv.FormatInt(runID, 10)

	n, err := svc.DismissFinishedStorage(ctx, StorageFilter{Search: "dune"})
	if err != nil || n != 1 {
		t.Fatalf("search dune: n=%d err=%v, want 1", n, err)
	}
	if got := ids(); !slices.Equal(got, []string{run, "offload:dune-live", "offload:show-done", "offload:show-failed", "offload:show-review"}) {
		t.Fatalf("after filtered dismiss: %q", got)
	}
	n, err = svc.DismissFinishedStorage(ctx, StorageFilter{})
	if err != nil || n != 2 {
		t.Fatalf("everything: n=%d err=%v, want 2", n, err)
	}
	if got := ids(); !slices.Equal(got, []string{run, "offload:dune-live", "offload:show-review"}) {
		t.Fatalf("live work, the waiting run and a row needing review stay: %q", got)
	}
	if n, err := svc.DismissFinishedStorage(ctx, StorageFilter{}); err != nil || n != 0 {
		t.Fatalf("nothing left: n=%d err=%v", n, err)
	}
}

func TestStorageOperationRouting(t *testing.T) {
	svc, _, _ := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	for _, id := range []string{"import:5", "cleanup:1", "after_watching:x", "bogus:1", "nocolon"} {
		if err := svc.DismissStorageOperation(ctx, id); !errors.Is(err, ErrStorageOperation) {
			t.Errorf("dismiss %q: %v, want ErrStorageOperation", id, err)
		}
	}
	for _, id := range []string{"import:5", "cleanup:1", "after_watching:1", "bogus:1"} {
		if err := svc.CancelStorageOperation(ctx, id); !errors.Is(err, ErrStorageOperation) {
			t.Errorf("cancel %q: %v, want ErrStorageOperation", id, err)
		}
	}
	// Supported kinds are routed to their owners, which know the id.
	for _, id := range []string{"after_watching:999", "offload:missing", "move:missing"} {
		err := svc.DismissStorageOperation(ctx, id)
		if err == nil || errors.Is(err, ErrStorageOperation) {
			t.Errorf("dismiss %q must reach its owner: %v", id, err)
		}
	}
	for _, id := range []string{"offload:missing", "move:missing"} {
		err := svc.CancelStorageOperation(ctx, id)
		if err == nil || errors.Is(err, ErrStorageOperation) {
			t.Errorf("cancel %q must reach its owner: %v", id, err)
		}
	}
}

// A finished import's bytes count against its store's floor until a
// free-space reading taken after it lands; older entries age out.
func TestFloorRefusalCountsFinishedImportsTheReadingPredates(t *testing.T) {
	s := newAdmissionService()
	const gb = int64(1 << 30)
	read := time.Now().Add(-time.Minute)
	store := StoreInfo{RootID: 1, Name: "Media", FreeBytes: i64(150 * gb), FloorBytes: 100 * gb, CheckedAt: read}
	dest := importDest{store: store, device: "d", bytes: 40 * gb}
	s.floorDone = []floorDone{{rootID: 1, bytes: 20 * gb, at: time.Now()}}
	if why := s.floorRefusal(dest, 10, nil); why == "" {
		t.Fatal("an import finished after the reading still holds its bytes")
	}
	// A reading taken after it already shows the space gone.
	dest.store.CheckedAt = time.Now().Add(time.Second)
	if why := s.floorRefusal(dest, 10, nil); why != "" {
		t.Fatalf("a later reading includes the finished import: %q", why)
	}
	// Another store's finished import does not count; a stale one is pruned.
	dest.store.CheckedAt = read
	s.floorDone = []floorDone{{rootID: 2, bytes: 100 * gb, at: time.Now()}, {rootID: 1, bytes: 100 * gb, at: time.Now().Add(-10 * time.Minute)}}
	if why := s.floorRefusal(dest, 10, nil); why != "" {
		t.Fatalf("only recent imports to the same store count: %q", why)
	}
	if len(s.floorDone) != 1 {
		t.Fatalf("stale entries are pruned: %+v", s.floorDone)
	}
	// admit marks the ticket in the same check.
	tk := &importTicket{rootID: 1, bytes: 40 * gb}
	s.importJobs[10] = tk
	if why := s.floorRefusal(dest, 10, tk); why != "" || !tk.admitted {
		t.Fatalf("a passing check admits: %q %v", why, tk.admitted)
	}
}

// When a device's limit rises, a refresh promotes its parked jobs to idle
// workers at once; a full queue returns them to the head of the line.
func TestPromoteParkedWhenTheLimitRises(t *testing.T) {
	s := newAdmissionService()
	store := StoreInfo{RootID: 1, Name: "NAS", DeviceID: "nas", ImportConcurrency: 1}
	withStores(s, store)
	dest := importDest{store: store, device: "nas"}
	mk := func(id int64) importJob {
		tk := &importTicket{queued: true, rootID: 1}
		s.importJobs[id] = tk
		return importJob{dl: sqlite.Download{ID: id}, ctx: context.Background(), ticket: tk}
	}
	if !s.admitToDevice(dest, mk(1)) || s.admitToDevice(dest, mk(2)) || s.admitToDevice(dest, mk(3)) || s.admitToDevice(dest, mk(4)) {
		t.Fatal("limit 1: one runs, three park")
	}
	s.importCh = make(chan importJob, 1)
	store.ImportConcurrency = 4
	withStores(s, store)
	s.promoteParked(context.Background())

	got := <-s.importCh
	if got.dl.ID != 2 || got.reserved != "nas" || s.ImportWait(2) != "" {
		t.Fatalf("the first parked job goes to a worker with its slot: %+v", got)
	}
	s.importMu.Lock()
	slot := s.deviceSlots["nas"]
	active, parked := slot.active, len(slot.parked)
	ids := []int64{}
	for _, j := range slot.parked {
		ids = append(ids, j.dl.ID)
	}
	s.importMu.Unlock()
	if active != 2 || parked != 2 || !slices.Equal(ids, []int64{3, 4}) {
		t.Fatalf("the queue held one: active %d, parked %v", active, ids)
	}
	// The worker runs it: its reserved slot is honoured, not taken twice.
	if !s.admitToDevice(dest, got) {
		t.Fatal("a promoted job runs on its reserved slot")
	}
	s.importMu.Lock()
	active = s.deviceSlots["nas"].active
	s.importMu.Unlock()
	if active != 2 {
		t.Fatalf("active = %d after the promoted job started", active)
	}
	// Finishing one promotes the rest as far as the queue allows.
	s.importCh = make(chan importJob, 4)
	next, more := s.releaseDevice("nas")
	if !more || next.dl.ID != 3 {
		t.Fatalf("job 3 runs next on the freed slot: %+v", next.dl)
	}
	if extra := <-s.importCh; extra.dl.ID != 4 || extra.reserved != "nas" {
		t.Fatalf("job 4 goes to an idle worker: %+v", extra)
	}
}

// A store whose share stops answering keeps its device and last reading,
// so its slots, claims and floor still hold.
func TestRefreshStoreMapKeepsTheLastReadingWhenAStoreDoesNotAnswer(t *testing.T) {
	svc, db, _ := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	dir := mkdir(t, filepath.Join(t.TempDir(), "Media"))
	root, err := db.AddRootFolder(ctx, dir, domain.KindMixed)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RefreshStoreMap(ctx); err != nil {
		t.Fatal(err)
	}
	find := func() StoreInfo {
		for _, st := range svc.StoreMap(ctx) {
			if st.RootID == root.ID {
				return st
			}
		}
		t.Fatal("store missing")
		return StoreInfo{}
	}
	before := find()
	if before.fsDev == "" || before.FreeBytes == nil {
		t.Skip("this filesystem reports no device or free space")
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := svc.RefreshStoreMap(ctx); err != nil {
		t.Fatal(err)
	}
	after := find()
	if after.Error == "" || after.fsDev != before.fsDev || after.DeviceID != before.DeviceID ||
		after.FreeBytes == nil || *after.FreeBytes != *before.FreeBytes || !after.CheckedAt.Equal(before.CheckedAt) {
		t.Fatalf("an unreadable store keeps its last reading:\nbefore %+v\nafter  %+v", before, after)
	}
}

// Stores whose folders share a name are told apart by as much of their path
// as it takes; a store with a name of its own keeps the short one.
func TestStoreNamesTellLookalikeStoresApart(t *testing.T) {
	for _, tc := range []struct {
		paths, want []string
	}{
		{[]string{"/mnt/disk1/movies", "/mnt/disk1/tv", "/mnt/disk2/tv", "/mnt/disk3/books"},
			[]string{"movies", "disk1/tv", "disk2/tv", "books"}},
		{[]string{"/a/x/media/tv", "/b/x/media/tv/"}, []string{"a/x/media/tv", "b/x/media/tv"}},
		{[]string{"/tv", "/mnt/tv"}, []string{"/tv", "mnt/tv"}},
		{[]string{"/"}, []string{"/"}},
		{nil, []string{}},
	} {
		if got := storeNames(tc.paths); !slices.Equal(got, tc.want) {
			t.Errorf("storeNames(%q) = %q, want %q", tc.paths, got, tc.want)
		}
	}
}

// The store map names lookalike roots apart, and adding one renames the
// store it now shares a name with.
func TestRefreshStoreMapNamesLookalikeRootsApart(t *testing.T) {
	svc, db, _ := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	base := t.TempDir()
	first, err := db.AddRootFolder(ctx, mkdir(t, filepath.Join(base, "disk1", "movies")), domain.KindMixed)
	if err != nil {
		t.Fatal(err)
	}
	nameOf := func(id int64) string {
		t.Helper()
		if err := svc.RefreshStoreMap(ctx); err != nil {
			t.Fatal(err)
		}
		for _, st := range svc.StoreMap(ctx) {
			if st.RootID == id {
				return st.Name
			}
		}
		t.Fatalf("root %d not in the map", id)
		return ""
	}
	if got := nameOf(first.ID); got != "movies" {
		t.Fatalf("alone: %q", got)
	}
	second, err := db.AddRootFolder(ctx, mkdir(t, filepath.Join(base, "disk2", "movies")), domain.KindMixed)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := nameOf(first.ID), nameOf(second.ID); a != "disk1/movies" || b != "disk2/movies" {
		t.Fatalf("lookalikes: %q, %q", a, b)
	}
}

// Two stores with the same folder name: each row names its own store, and
// filtering by one does not list the other's work.
func TestStorageActivityKeepsLookalikeStoresApart(t *testing.T) {
	svc, db, seriesID := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	base := t.TempDir()
	roots := map[string]int64{}
	for _, disk := range []string{"disk1", "disk2"} {
		r, err := db.AddRootFolder(ctx, mkdir(t, filepath.Join(base, disk, "movies")), domain.KindMixed)
		if err != nil {
			t.Fatal(err)
		}
		roots[disk] = r.ID
		plan := `{"title":"On ` + disk + `","kind":"movie","roots":["` + filepath.Join(r.Path, "Film") + `"]}`
		if _, err := db.W.ExecContext(ctx, `INSERT INTO offload_operations(operation_id,request_id,fingerprint,state,media_item_id,scope,plan,result,created_at,updated_at)
			VALUES(?,?,'fp','deleting',?,'item',?,'{}',?,?)`, disk, "req-"+disk, seriesID, plan, time.Now().UnixMilli(), time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.RefreshStoreMap(ctx); err != nil {
		t.Fatal(err)
	}
	svc.importMu.Lock()
	if svc.importJobs == nil {
		svc.importJobs = map[int64]*importTicket{}
	}
	svc.importJobs[77] = &importTicket{rootID: roots["disk2"], bytes: 10, queued: true, wait: "is saturated"}
	svc.importMu.Unlock()

	stores := func(f StorageFilter) map[string]StorageOperation {
		t.Helper()
		out, err := svc.StorageActivity(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]StorageOperation{}
		for _, op := range out.Operations {
			got[op.ID] = op
		}
		return got
	}
	all := stores(StorageFilter{})
	if all["offload:disk1"].Store != "disk1/movies" || all["offload:disk2"].Store != "disk2/movies" {
		t.Fatalf("each offload names its store: %+v", all)
	}
	if imp := all["import:77"]; imp.Store != "disk2/movies" || imp.StateLabel != "Waiting on disk: disk2/movies is saturated" {
		t.Fatalf("an import names its store as it is now: %+v", imp)
	}
	if got := stores(StorageFilter{RootID: roots["disk1"]}); len(got) != 1 || got["offload:disk1"].ID == "" {
		t.Fatalf("disk1 only: %+v", got)
	}
	if got := stores(StorageFilter{RootID: roots["disk2"]}); len(got) != 2 || got["import:77"].ID == "" || got["offload:disk2"].ID == "" {
		t.Fatalf("disk2 only: %+v", got)
	}
}
