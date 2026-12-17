package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	apigen "github.com/pjunod/monarr/internal/api/gen"
	"github.com/pjunod/monarr/internal/app/acquisition"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// Storage operations, the shared disk I/O view and after-watching rules
// (ADR 0032).

func (s *Server) GetSystemIO(w http.ResponseWriter, r *http.Request, params apigen.GetSystemIOParams) {
	if params.Include != nil && *params.Include == "peers" {
		writeJSON(w, http.StatusOK, s.deps.Acquisition.SystemIOWithPeers(r.Context()))
		return
	}
	writeJSON(w, http.StatusOK, s.deps.Acquisition.SystemIO(r.Context()))
}

func (s *Server) GetStoreMap(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"stores": nonNilStores(s.deps.Acquisition.StoreMap(r.Context()))})
}

func nonNilStores(in []acquisition.StoreInfo) []acquisition.StoreInfo {
	if in == nil {
		return []acquisition.StoreInfo{}
	}
	return in
}

func (s *Server) ListStorageActivity(w http.ResponseWriter, r *http.Request, params apigen.ListStorageActivityParams) {
	f := acquisition.StorageFilter{}
	if params.Root != nil {
		f.RootID = *params.Root
	}
	if params.Search != nil {
		f.Search = *params.Search
	}
	out, err := s.deps.Acquisition.StorageActivity(r.Context(), f)
	if err != nil {
		s.storageErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) GetItemStorageActivity(w http.ResponseWriter, r *http.Request, id int64) {
	if _, err := s.deps.Store.GetMediaItemFull(r.Context(), id); err != nil {
		s.storageErr(w, err)
		return
	}
	out, err := s.deps.Acquisition.StorageActivity(r.Context(), acquisition.StorageFilter{ItemID: id})
	if err != nil {
		s.storageErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) DismissStorageOperation(w http.ResponseWriter, r *http.Request, id string) {
	if err := s.deps.Acquisition.DismissStorageOperation(r.Context(), id); err != nil {
		s.storageErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) DismissFinishedStorage(w http.ResponseWriter, r *http.Request, params apigen.DismissFinishedStorageParams) {
	f := acquisition.StorageFilter{}
	if params.Root != nil {
		f.RootID = *params.Root
	}
	if params.Search != nil {
		f.Search = *params.Search
	}
	n, err := s.deps.Acquisition.DismissFinishedStorage(r.Context(), f)
	if err != nil {
		if n > 0 {
			err = fmt.Errorf("%d dismissed, then: %w", n, err)
		}
		s.storageErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"dismissed": n})
}

func (s *Server) CancelStorageOperation(w http.ResponseWriter, r *http.Request, id string) {
	if err := s.deps.Acquisition.CancelStorageOperation(r.Context(), id); err != nil {
		s.storageErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// storeSettingsBody is PATCH /rootfolders/{id}/storage. A null floor or
// concurrency returns that setting to automatic.
type storeSettingsBody struct {
	DeviceID          string `json:"deviceId"`
	DeviceKind        string `json:"deviceKind"`
	FreeFloorBytes    *int64 `json:"freeFloorBytes"`
	ImportConcurrency *int   `json:"importConcurrency"`
}

func (s *Server) UpdateRootFolderStorage(w http.ResponseWriter, r *http.Request, id int64) {
	var body storeSettingsBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	set := sqlite.StoreSettings{RootID: id, DeviceID: body.DeviceID, DeviceKind: body.DeviceKind,
		FreeFloorBytes: body.FreeFloorBytes, ImportConcurrency: body.ImportConcurrency}
	if err := s.deps.Acquisition.SetStoreSettings(r.Context(), set); err != nil {
		s.storageErr(w, err)
		return
	}
	for _, st := range s.deps.Acquisition.StoreMap(r.Context()) {
		if st.RootID == id {
			writeJSON(w, http.StatusOK, st)
			return
		}
	}
	writeError(w, http.StatusNotFound, "not found")
}

// afterWatchingBody is the editable part of a rule.
type afterWatchingBody struct {
	Mode         string   `json:"mode"`
	Keep         int      `json:"keep"`
	Watchers     string   `json:"watchers"`
	ChosenUsers  []string `json:"chosenUsers"`
	WaitDays     int      `json:"waitDays"`
	Acknowledged bool     `json:"acknowledged"`
}

func (b afterWatchingBody) rule(id int64) sqlite.AfterWatchingRule {
	return sqlite.AfterWatchingRule{ItemID: id, Mode: b.Mode, Keep: b.Keep, Watchers: b.Watchers,
		ChosenUsers: b.ChosenUsers, WaitDays: b.WaitDays}
}

// afterWatchingView is GET/PUT /library/{id}/after-watching: Rule is null
// while the show keeps every episode.
type afterWatchingView struct {
	Rule       *sqlite.AfterWatchingRule      `json:"rule"`
	Plan       *acquisition.AfterWatchingPlan `json:"plan"`
	KnownUsers []string                       `json:"knownUsers"`
}

func (s *Server) afterWatchingView(r *http.Request, id int64) (afterWatchingView, error) {
	ctx := r.Context()
	if _, err := s.deps.Store.GetMediaItemFull(ctx, id); err != nil {
		return afterWatchingView{}, err
	}
	known, err := s.deps.Store.PlurxUsernames(ctx)
	if err != nil {
		return afterWatchingView{}, err
	}
	view := afterWatchingView{KnownUsers: known}
	rule, err := s.deps.Store.GetAfterWatchingRule(ctx, id)
	if errors.Is(err, sqlite.ErrNotFound) {
		return view, nil
	}
	if err != nil {
		return view, err
	}
	plan, err := s.deps.Acquisition.PlanAfterWatching(ctx, rule, time.Now())
	if err != nil {
		return view, err
	}
	view.Rule, view.Plan = &rule, &plan
	return view, nil
}

func (s *Server) GetAfterWatching(w http.ResponseWriter, r *http.Request, id int64) {
	view, err := s.afterWatchingView(r, id)
	if err != nil {
		s.storageErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func decodeAfterWatching(w http.ResponseWriter, r *http.Request) (afterWatchingBody, bool) {
	var body afterWatchingBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return body, false
	}
	return body, true
}

func (s *Server) PutAfterWatching(w http.ResponseWriter, r *http.Request, id int64) {
	body, ok := decodeAfterWatching(w, r)
	if !ok {
		return
	}
	if !body.Acknowledged {
		writeCodedError(w, http.StatusBadRequest, "acknowledgement_required",
			"confirm that offloaded episodes are deleted from this server")
		return
	}
	rule := body.rule(id)
	// Validate (and check the title is a show) before anything is stored.
	if _, err := s.deps.Acquisition.PlanAfterWatching(r.Context(), rule, time.Now()); err != nil {
		s.storageErr(w, err)
		return
	}
	rule.AcknowledgedAt = time.Now().UnixMilli()
	if err := acquisition.ValidateAfterWatchingRule(&rule); err != nil {
		s.storageErr(w, err)
		return
	}
	if err := s.deps.Store.PutAfterWatchingRule(r.Context(), rule); err != nil {
		s.storageErr(w, err)
		return
	}
	s.GetAfterWatching(w, r, id)
}

func (s *Server) DeleteAfterWatching(w http.ResponseWriter, r *http.Request, id int64) {
	if err := s.deps.Store.DeleteAfterWatchingRule(r.Context(), id); err != nil {
		s.storageErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) PreviewAfterWatching(w http.ResponseWriter, r *http.Request, id int64) {
	body, ok := decodeAfterWatching(w, r)
	if !ok {
		return
	}
	plan, err := s.deps.Acquisition.PlanAfterWatching(r.Context(), body.rule(id), time.Now())
	if err != nil {
		s.storageErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (s *Server) storageErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, acquisition.ErrInvalidAfterWatching), errors.Is(err, acquisition.ErrInvalidStoreSettings):
		writeCodedError(w, http.StatusBadRequest, "invalid_settings", err.Error())
	case errors.Is(err, acquisition.ErrStorageOperation):
		writeCodedError(w, http.StatusConflict, "storage_operation", err.Error())
	default:
		s.acqErr(w, err)
	}
}
