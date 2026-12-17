package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// storageSeries stores a show directly: the after-watching endpoints only
// need it to exist and be a series.
func (e *apiEnv) storageSeries(t *testing.T) int64 {
	t.Helper()
	id, err := e.db.CreateMediaItem(context.Background(), domain.MediaItem{Kind: domain.KindSeries, Title: "Show", SortTitle: "show",
		IDs: domain.ExternalIDs{TMDB: 1399}, Path: filepath.Join(e.root, "Show")})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func errorCode(t *testing.T, r *httptestRecorder) string {
	t.Helper()
	var body struct {
		Code string `json:"code"`
	}
	r.into(t, &body)
	return body.Code
}

func TestSystemIOUsesTheSharedSnakeCaseShape(t *testing.T) {
	e := newAPIEnv(t)
	var plain map[string]json.RawMessage
	e.get(t, "/api/v1/system/io").expect(t, http.StatusOK).into(t, &plain)
	for _, k := range []string{"app", "generated_at", "devices", "claims"} {
		if _, ok := plain[k]; !ok {
			t.Fatalf("missing %q in %v", k, plain)
		}
	}
	if _, ok := plain["peers"]; ok {
		t.Fatal("peers only with ?include=peers")
	}
	var devices []map[string]json.RawMessage
	if err := json.Unmarshal(plain["devices"], &devices); err != nil || len(devices) == 0 {
		t.Fatalf("the test root is a device: %s %v", plain["devices"], err)
	}
	if _, ok := devices[0]["device_id"]; !ok {
		t.Fatalf("device keys are snake_case: %v", devices[0])
	}
	if _, ok := devices[0]["deviceId"]; ok {
		t.Fatalf("no camelCase in the shared shape: %v", devices[0])
	}

	var withPeers map[string]json.RawMessage
	e.get(t, "/api/v1/system/io?include=peers").expect(t, http.StatusOK).into(t, &withPeers)
	if string(withPeers["peers"]) != "[]" || withPeers["generated_at"] == nil {
		t.Fatalf("include=peers adds a peers list: %v", withPeers)
	}
}

func TestAfterWatchingEndpoints(t *testing.T) {
	e := newAPIEnv(t)
	ctx := context.Background()
	show := e.storageSeries(t)
	path := fmt.Sprintf("/api/v1/library/%d/after-watching", show)

	var view struct {
		Rule       *sqlite.AfterWatchingRule `json:"rule"`
		Plan       *json.RawMessage          `json:"plan"`
		KnownUsers []string                  `json:"knownUsers"`
	}
	e.get(t, path).expect(t, http.StatusOK).into(t, &view)
	if view.Rule != nil || view.Plan != nil || view.KnownUsers == nil {
		t.Fatalf("a show without a rule keeps every episode: %+v", view)
	}

	// Without the acknowledgement nothing is stored.
	r := e.put(t, path, `{"mode":"episodes","keep":2,"watchers":"anyone","waitDays":0}`).expect(t, http.StatusBadRequest)
	if code := errorCode(t, r); code != "acknowledgement_required" {
		t.Fatalf("code = %q", code)
	}
	if _, err := e.db.GetAfterWatchingRule(ctx, show); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("an unacknowledged rule was stored: %v", err)
	}
	r = e.put(t, path, `{"mode":"weekly","keep":2,"watchers":"anyone","acknowledged":true}`).expect(t, http.StatusBadRequest)
	if code := errorCode(t, r); code != "invalid_settings" {
		t.Fatalf("invalid mode code = %q", code)
	}
	r = e.put(t, path, `{"mode":"episodes","keep":2,"watchers":"chosen","chosenUsers":[],"acknowledged":true}`).expect(t, http.StatusBadRequest)
	if code := errorCode(t, r); code != "invalid_settings" {
		t.Fatalf("chosen without people code = %q", code)
	}

	// Preview plans without storing.
	var plan struct {
		Targets []json.RawMessage `json:"targets"`
		Summary string            `json:"summary"`
	}
	e.post(t, path+"/preview", `{"mode":"seasons","keep":1,"watchers":"everyone"}`).expect(t, http.StatusOK).into(t, &plan)
	if plan.Summary != "Right now this removes nothing" || plan.Targets == nil {
		t.Fatalf("preview: %+v", plan)
	}
	if _, err := e.db.GetAfterWatchingRule(ctx, show); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("preview stored a rule: %v", err)
	}
	r = e.post(t, path+"/preview", `{"mode":"episodes","keep":-1,"watchers":"anyone"}`).expect(t, http.StatusBadRequest)
	if code := errorCode(t, r); code != "invalid_settings" {
		t.Fatalf("preview of an invalid rule: %q", code)
	}

	e.put(t, path, `{"mode":"episodes","keep":2,"watchers":"anyone","waitDays":3,"acknowledged":true}`).expect(t, http.StatusOK).into(t, &view)
	if view.Rule == nil || view.Rule.Mode != "episodes" || view.Rule.Keep != 2 || view.Rule.WaitDays != 3 || view.Rule.AcknowledgedAt == 0 || view.Plan == nil {
		t.Fatalf("stored view: %+v", view)
	}
	stored, err := e.db.GetAfterWatchingRule(ctx, show)
	if err != nil || stored.Keep != 2 || stored.AcknowledgedAt == 0 {
		t.Fatalf("stored rule: %+v %v", stored, err)
	}

	e.del(t, path).expect(t, http.StatusNoContent)
	if _, err := e.db.GetAfterWatchingRule(ctx, show); !errors.Is(err, sqlite.ErrNotFound) {
		t.Fatalf("deleted rule: %v", err)
	}

	// A movie has no after-watching rule.
	movie := e.addMovie(t)
	r = e.put(t, fmt.Sprintf("/api/v1/library/%d/after-watching", movie), `{"mode":"episodes","keep":1,"watchers":"anyone","acknowledged":true}`).
		expect(t, http.StatusBadRequest)
	if code := errorCode(t, r); code != "invalid_settings" {
		t.Fatalf("movie code = %q", code)
	}
}

func TestRootFolderStorageSettings(t *testing.T) {
	e := newAPIEnv(t)
	roots, err := e.db.ListRootFolders(context.Background())
	if err != nil || len(roots) == 0 {
		t.Fatalf("roots: %v %v", roots, err)
	}
	path := fmt.Sprintf("/api/v1/rootfolders/%d/storage", roots[0].ID)
	r := e.patch(t, path, `{"deviceKind":"tape"}`).expect(t, http.StatusBadRequest)
	if code := errorCode(t, r); code != "invalid_settings" {
		t.Fatalf("invalid kind code = %q", code)
	}
	var st struct {
		DeviceID          string `json:"deviceId"`
		DeviceKind        string `json:"deviceKind"`
		FloorBytes        int64  `json:"floorBytes"`
		FloorAuto         bool   `json:"floorAuto"`
		ImportConcurrency int    `json:"importConcurrency"`
		ConcurrencyAuto   bool   `json:"concurrencyAuto"`
	}
	e.patch(t, path, `{"deviceId":"qnap:usb-20t","deviceKind":"usb","freeFloorBytes":1000,"importConcurrency":2}`).expect(t, http.StatusOK).into(t, &st)
	if st.DeviceID != "qnap:usb-20t" || st.DeviceKind != "usb" || st.FloorBytes != 1000 || st.FloorAuto || st.ImportConcurrency != 2 || st.ConcurrencyAuto {
		t.Fatalf("store after update: %+v", st)
	}
	e.patch(t, path, `{"deviceKind":"usb","freeFloorBytes":null,"importConcurrency":null}`).expect(t, http.StatusOK).into(t, &st)
	if !st.FloorAuto || !st.ConcurrencyAuto || st.ImportConcurrency != 1 {
		t.Fatalf("null returns to auto: %+v", st)
	}
	e.patch(t, fmt.Sprintf("/api/v1/rootfolders/%d/storage", roots[0].ID+1000), `{}`).expect(t, http.StatusNotFound)
}

func TestStorageActivityEndpoints(t *testing.T) {
	e := newAPIEnv(t)
	var out struct {
		Stores     []json.RawMessage `json:"stores"`
		Operations []json.RawMessage `json:"operations"`
	}
	e.get(t, "/api/v1/activity/storage?root=1&search=y").expect(t, http.StatusOK).into(t, &out)
	if out.Stores == nil || out.Operations == nil {
		t.Fatalf("lists are never null: %+v", out)
	}
	show := e.storageSeries(t)
	e.get(t, fmt.Sprintf("/api/v1/library/%d/storage-activity", show)).expect(t, http.StatusOK)
	e.get(t, "/api/v1/library/999999/storage-activity").expect(t, http.StatusNotFound)
	r := e.post(t, "/api/v1/activity/storage/import:1/dismiss", "").expect(t, http.StatusConflict)
	if code := errorCode(t, r); code != "storage_operation" {
		t.Fatalf("dismiss import code = %q", code)
	}
	r = e.post(t, "/api/v1/activity/storage/after_watching:1/cancel", "").expect(t, http.StatusConflict)
	if code := errorCode(t, r); code != "storage_operation" {
		t.Fatalf("cancel run code = %q", code)
	}
	var dismissed struct {
		Dismissed *int `json:"dismissed"`
	}
	e.post(t, "/api/v1/activity/storage/dismiss?root=1&search=y", "").expect(t, http.StatusOK).into(t, &dismissed)
	if dismissed.Dismissed == nil || *dismissed.Dismissed != 0 {
		t.Fatalf("nothing finished to dismiss: %+v", dismissed)
	}
	var stores struct {
		Stores []json.RawMessage `json:"stores"`
	}
	e.get(t, "/api/v1/system/stores").expect(t, http.StatusOK).into(t, &stores)
	if len(stores.Stores) != 1 {
		t.Fatalf("the test root is the one store: %+v", stores)
	}
}

// The storage reads stay available while a deployment drains.
func TestStorageReadsAreMaintenanceReads(t *testing.T) {
	for _, p := range []string{
		"GET /api/v1/system/io",
		"GET /api/v1/system/stores",
		"GET /api/v1/activity/storage",
		"GET /api/v1/library/{id}/storage-activity",
		"GET /api/v1/library/{id}/after-watching",
		"POST /api/v1/library/{id}/after-watching/preview",
	} {
		if !maintenanceReads[p] {
			t.Errorf("%s is not a maintenance read", p)
		}
	}
	for _, p := range []string{
		"PUT /api/v1/library/{id}/after-watching",
		"DELETE /api/v1/library/{id}/after-watching",
		"PATCH /api/v1/rootfolders/{id}/storage",
		"POST /api/v1/activity/storage/{id}/dismiss",
		"POST /api/v1/activity/storage/{id}/cancel",
		"POST /api/v1/activity/storage/dismiss",
	} {
		if maintenanceReads[p] {
			t.Errorf("%s writes and must take the maintenance gate", p)
		}
	}
}
