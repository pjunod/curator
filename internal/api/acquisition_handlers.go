package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/pjunod/monarr/internal/adapters/httpx"
	apigen "github.com/pjunod/monarr/internal/api/gen"
	"github.com/pjunod/monarr/internal/app/acquisition"
	"github.com/pjunod/monarr/internal/app/health"
	"github.com/pjunod/monarr/internal/app/library"
	appnotify "github.com/pjunod/monarr/internal/app/notify"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/downloadpriority"
	"github.com/pjunod/monarr/internal/domain/format"
	"github.com/pjunod/monarr/internal/domain/language"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
	"slices"
)

func (s *Server) acqErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, acquisition.ErrNoIndexers):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, acquisition.ErrNoClient):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, acquisition.ErrCandidateExpired):
		writeCodedError(w, http.StatusConflict, "candidate_expired", err.Error())
	case errors.Is(err, acquisition.ErrNoLibraryFolder):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, acquisition.ErrReplacementInvalid):
		writeCodedError(w, http.StatusBadRequest, "invalid_replacement_request", err.Error())
	case errors.Is(err, acquisition.ErrRequestConflict):
		writeCodedError(w, http.StatusConflict, "request_conflict", err.Error())
	case errors.Is(err, acquisition.ErrReplacementStale), errors.Is(err, sqlite.ErrReplacementRequestConflict):
		writeCodedError(w, http.StatusConflict, "replacement_conflict", err.Error())
	case errors.Is(err, sqlite.ErrReplacementScopeConflict), errors.Is(err, acquisition.ErrReplacementReviewRequired):
		writeCodedError(w, http.StatusConflict, "replacement_review_required", err.Error())
	case errors.Is(err, acquisition.ErrBlacklistConfirmationRequired):
		writeCodedError(w, http.StatusConflict, "blacklist_confirmation_required", err.Error())
	case errors.Is(err, sqlite.ErrManualGrabRequestRetained):
		writeCodedError(w, http.StatusConflict, "request_retained", "this manual request has already completed and its Activity row was dismissed; use a new requestId for a new action")
	case errors.Is(err, acquisition.ErrDiscardedButKept):
		writeCodedError(w, http.StatusConflict, "discarded_kept", err.Error())
	case errors.Is(err, acquisition.ErrHistoricalCohort):
		writeCodedError(w, http.StatusConflict, "historical_cohort", err.Error())
	case errors.Is(err, acquisition.ErrNotFound), errors.Is(err, sqlite.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	default:
		s.deps.Log.Error("acquisition api error", "err", err)
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func replacementOperationDTO(op sqlite.ReplacementOperation, files []sqlite.ReplacementFile) apigen.ReplacementOperation {
	copyID, itemID := op.CopyID, op.MediaItemID
	lastError, sourceGeneration := op.LastError, op.SourceGeneration
	retries := op.RetryAttempts
	blockedWarning := !op.BlockedSince.IsZero() && time.Since(op.BlockedSince) >= 30*time.Minute
	sourceTransfer, sourceRelease, sourceGUID := op.SourceTransfer, op.SourceRelease, op.SourceGUID
	sourceIndexerID := op.SourceIndexerID
	episodes := append([]int64(nil), op.EpisodeIDs...)
	fileRows := make([]map[string]interface{}, 0, len(files))
	for _, f := range files {
		fileRows = append(fileRows, map[string]interface{}{"id": f.MediaFileID, "fileGeneration": f.FileGeneration,
			"path": f.Path, "sha256": f.SHA256, "episodeIds": f.EpisodeIDs, "disposition": f.Disposition, "removalState": f.RemovalState})
	}
	out := apigen.ReplacementOperation{OperationId: op.ID, RequestId: op.RequestID, State: op.State,
		Intent: op.Intent, Scope: op.Scope, CopyId: &copyID, MediaItemId: &itemID,
		SourceGeneration: &sourceGeneration, SourceTransfer: &sourceTransfer, SourceRelease: &sourceRelease,
		SourceGuid: &sourceGUID, SourceIndexerId: &sourceIndexerID, EpisodeIds: &episodes,
		BlacklistSourceRelease: op.BlacklistSourceRelease,
		LastError:              &lastError, Files: &fileRows, RetryAttempts: &retries, BlockedWarning: &blockedWarning}
	if !op.BlockedSince.IsZero() {
		value := op.BlockedSince
		out.BlockedSince = &value
	}
	if !op.NextAttemptAt.IsZero() {
		value := op.NextAttemptAt
		out.NextAttemptAt = &value
	}
	return out
}

func (s *Server) CreateReplacementOperation(w http.ResponseWriter, r *http.Request, itemID int64) {
	var raw map[string]json.RawMessage
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || json.Unmarshal(body, &raw) != nil {
		writeError(w, http.StatusBadRequest, "invalid replacement request")
		return
	}
	blacklistRaw, exists := raw["blacklistSourceRelease"]
	if !exists || (string(bytes.TrimSpace(blacklistRaw)) != "true" && string(bytes.TrimSpace(blacklistRaw)) != "false") {
		writeError(w, http.StatusBadRequest, "blacklistSourceRelease must be explicitly true or false")
		return
	}
	var in apigen.ReplacementRequest
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid replacement request")
		return
	}
	var sourceTransfer string
	if in.SourceTransfer != nil {
		sourceTransfer = *in.SourceTransfer
	}
	var sourceGeneration string
	if in.SourceGeneration != nil {
		sourceGeneration = *in.SourceGeneration
	}
	var episodes []int64
	if in.EpisodeIds != nil {
		episodes = *in.EpisodeIds
	}
	observed := make([]acquisition.ReplacementObservedFile, 0, len(in.ObservedFiles))
	for _, f := range in.ObservedFiles {
		observed = append(observed, acquisition.ReplacementObservedFile{ID: f.Id, FileGeneration: f.FileGeneration, ObservationID: f.ObservationId})
	}
	blacklist := in.BlacklistSourceRelease
	op, replayed, err := s.deps.Acquisition.CreateReplacement(r.Context(), acquisition.ReplacementRequest{
		RequestID: in.RequestId, SourceGeneration: sourceGeneration, SourceTransfer: sourceTransfer,
		Scope: string(in.Scope), MediaItemID: itemID, SourceFileID: in.SourceFileId, CopyID: in.CopyId, EpisodeIDs: episodes,
		Intent: string(in.Intent), BlacklistSourceRelease: &blacklist, ReasonCode: in.ReasonCode,
		Reason: in.Reason, ObservedFiles: observed})
	if err != nil {
		s.acqErr(w, err)
		return
	}
	files, err := s.deps.Acquisition.ReplacementFiles(r.Context(), op.ID)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	status := http.StatusAccepted
	if replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, replacementOperationDTO(op, files))
}

func (s *Server) GetReplacementOperation(w http.ResponseWriter, r *http.Request, operationID string) {
	op, files, err := s.deps.Acquisition.GetReplacement(r.Context(), operationID)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, replacementOperationDTO(op, files))
}

func (s *Server) GetLibraryLifecycleReview(w http.ResponseWriter, r *http.Request, itemID int64) {
	ops, flags, err := s.deps.Acquisition.ListLibraryLifecycleReview(r.Context(), itemID)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	operations := make([]apigen.ReplacementOperation, 0, len(ops))
	for _, op := range ops {
		operations = append(operations, replacementOperationDTO(op, nil))
	}
	reports := make([]apigen.LibraryReviewFlag, 0, len(flags))
	for _, flag := range flags {
		reports = append(reports, apigen.LibraryReviewFlag{Id: flag.ID, MediaItemId: flag.MediaItemID,
			MediaFileId: flag.MediaFileID, FileGeneration: flag.FileGeneration, ReasonCode: flag.ReasonCode,
			Reason: flag.Reason, State: apigen.Open, CreatedAt: flag.CreatedAt, UpdatedAt: flag.UpdatedAt})
	}
	writeJSON(w, http.StatusOK, apigen.LibraryLifecycleReview{Operations: operations, OpenReports: reports})
}

func (s *Server) ResolveLibraryReviewFlag(w http.ResponseWriter, r *http.Request, itemID, flagID int64) {
	var in apigen.ResolveLibraryReviewFlagJSONBody
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.FileGeneration) == "" {
		writeError(w, http.StatusBadRequest, "fileGeneration is required")
		return
	}
	if err := s.deps.Acquisition.ResolveLibraryReviewFlag(r.Context(), itemID, flagID, in.FileGeneration); err != nil {
		s.acqErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func replacementObservationDTO(o sqlite.ReplacementFileObservation) apigen.ReplacementObservation {
	out := apigen.ReplacementObservation{ObservationId: o.ID, RequestId: o.RequestID, State: o.State, FileGeneration: o.FileGeneration}
	if o.SourceGeneration != "" {
		value := o.SourceGeneration
		out.SourceGeneration = &value
	}
	if o.SHA256 != "" {
		value := o.SHA256
		out.Sha256 = &value
	}
	if o.Size != 0 {
		value := o.Size
		out.Size = &value
	}
	if o.Error != "" {
		value := o.Error
		out.Error = &value
	}
	return out
}

func (s *Server) StartReplacementFileObservation(w http.ResponseWriter, r *http.Request, itemID, fileID int64) {
	var in apigen.ReplacementObservationRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid replacement observation request")
		return
	}
	o, replayed, err := s.deps.Acquisition.StartReplacementFileObservation(r.Context(), itemID, fileID, in.FileGeneration, in.RequestId)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	status := http.StatusAccepted
	if replayed {
		status = http.StatusOK
	}
	writeJSON(w, status, replacementObservationDTO(o))
}

func (s *Server) GetReplacementFileObservation(w http.ResponseWriter, r *http.Request, observationID string) {
	o, err := s.deps.Acquisition.GetReplacementFileObservation(r.Context(), observationID)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, replacementObservationDTO(o))
}

func (s *Server) ReportLibraryFile(w http.ResponseWriter, r *http.Request, itemID, fileID int64) {
	var in apigen.LibraryFileReportRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid library file report")
		return
	}
	evidence, err := json.Marshal(in.Evidence)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid report evidence")
		return
	}
	if err = s.deps.Acquisition.ReportLibraryFile(r.Context(), itemID, fileID, in.FileGeneration, in.ReasonCode, in.Reason, evidence); err != nil {
		s.acqErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- profiles ----

// profileDTO renders a profile for monarr's own clients: the target model
// itself, plus the one server-rendered sentence that describes it.
//
// The sentence is here rather than in each client on purpose. The old model
// needed a paragraph of UI comment to explain why a profile called "Any"
// stopped at WEB-DL 1080p; a model that has to be explained differently by
// every surface is a model nobody agrees about.
func profileDTO(p quality.Profile, inUse int64) apigen.QualityProfile {
	qp := apigen.QualityProfile{
		Id: p.ID, Name: p.Name, Target: qualityDTO(p.Target),
		UpgradesAllowed: p.UpgradesAllowed, DownloadPriority: p.DownloadPriority,
		Sentence: p.Sentence(),
	}
	if len(p.Languages) > 0 {
		langs := append([]string(nil), p.Languages...)
		qp.AudioLanguages = &langs
	}
	qp.HdrOrder, qp.HdrReject = hdrTiersDTO(p.HDROrder), hdrTiersDTO(p.HDRReject)
	qp.Preflight = preflightDTO(p.Preflight)
	qp.HdrTies = hdrTiesDTO(p.HDRTies)
	if p.Floor != nil {
		f := qualityDTO(*p.Floor)
		qp.Floor = &f
	}
	if inUse >= 0 {
		n := int(inUse)
		qp.InUse = &n
	}
	return qp
}

func qualityDTO(q quality.Quality) apigen.Quality {
	return apigen.Quality{
		Source: string(q.Source), Resolution: q.Resolution, Display: q.Display(),
	}
}

func profileFromInput(in apigen.ProfileInput) (quality.Profile, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return quality.Profile{}, fmt.Errorf("a profile needs a name")
	}
	target := quality.Quality{Source: quality.Source(strings.TrimSpace(in.Target.Source))}
	if in.Target.Resolution != nil {
		target.Resolution = *in.Target.Resolution
	}
	if target.Source == "" || target.Source == quality.SourceUnknown {
		return quality.Profile{}, fmt.Errorf("a profile needs a target to hunt toward")
	}
	p := quality.Profile{Name: name, Target: target, UpgradesAllowed: true}
	if in.UpgradesAllowed != nil {
		p.UpgradesAllowed = *in.UpgradesAllowed
	}
	if in.DownloadPriority != nil {
		p.DownloadPriority = *in.DownloadPriority
	}
	if !downloadpriority.Valid(p.DownloadPriority) {
		return quality.Profile{}, fmt.Errorf(
			"download priority must be one of -100, -50, 0, 50, 100, or 900",
		)
	}
	if in.AudioLanguages != nil && len(*in.AudioLanguages) > 0 && quality.IsBookFormat(target.Source) {
		return quality.Profile{}, fmt.Errorf("audio languages apply to film and TV profiles; a %s profile cannot require one", target.Display())
	}
	if in.AudioLanguages != nil {
		for _, code := range *in.AudioLanguages {
			c := language.Canonical(code)
			if !language.Valid(c) {
				return quality.Profile{}, fmt.Errorf("%q is not a language a profile can require; see GET /languages", code)
			}
			p.Languages = append(p.Languages, c)
		}
		p.Languages = language.Normalize(p.Languages)
	}
	order, err := hdrTiersFromInput("hdrOrder", in.HdrOrder)
	if err != nil {
		return quality.Profile{}, err
	}
	reject, err := hdrTiersFromInput("hdrReject", in.HdrReject)
	if err != nil {
		return quality.Profile{}, err
	}
	if (len(order) > 0 || len(reject) > 0) && quality.IsBookFormat(target.Source) {
		return quality.Profile{}, fmt.Errorf("HDR preferences apply to film and TV profiles; a %s profile has no picture", target.Display())
	}
	for _, t := range reject {
		if slices.Contains(order, t) {
			return quality.Profile{}, fmt.Errorf("%s is both preferred and refused; pick one", t.Label())
		}
	}
	p.HDROrder, p.HDRReject = order, reject
	if p.HDRTies, err = hdrTiesFromInput(in.HdrTies, order); err != nil {
		return quality.Profile{}, err
	}
	if p.Preflight, err = preflightFromInput(in.Preflight); err != nil {
		return quality.Profile{}, err
	}
	if in.Floor != nil {
		floor := quality.Quality{Source: quality.Source(strings.TrimSpace(in.Floor.Source))}
		if in.Floor.Resolution != nil {
			floor.Resolution = *in.Floor.Resolution
		}
		if floor.Source == "" || floor.Source == quality.SourceUnknown {
			return quality.Profile{}, fmt.Errorf("a floor needs a quality; leave it out for no floor")
		}
		if quality.Rank(floor) > quality.Rank(target) {
			return quality.Profile{}, fmt.Errorf(
				"the floor (%s) is above the target (%s), so nothing would ever be grabbed",
				floor.Display(), target.Display())
		}
		p.Floor = &floor
	}
	return p, nil
}

// ListLanguages implements GET /languages: the ADR 0022 vocabulary.
func (s *Server) ListLanguages(w http.ResponseWriter, _ *http.Request) {
	opts := language.Options()
	out := make([]apigen.LanguageOption, 0, len(opts))
	for _, o := range opts {
		out = append(out, apigen.LanguageOption{Code: o.Code, Name: o.Name})
	}
	writeJSON(w, http.StatusOK, out)
}

// ListProfiles implements GET /profiles.
func (s *Server) ListProfiles(w http.ResponseWriter, r *http.Request) {
	profiles, err := s.deps.Store.ListProfiles(r.Context())
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out := make([]apigen.QualityProfile, 0, len(profiles))
	for _, p := range profiles {
		refs, err := s.deps.Store.ProfileReferences(r.Context(), p.ID)
		if err != nil {
			refs = -1 // unknown rather than a failed list
		}
		out = append(out, profileDTO(p, refs))
	}
	writeJSON(w, http.StatusOK, out)
}

// CreateProfile implements POST /profiles.
func (s *Server) CreateProfile(w http.ResponseWriter, r *http.Request) {
	var in apigen.ProfileInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	p, err := profileFromInput(in)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	id, err := s.deps.Store.AddProfile(r.Context(), p)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	p.ID = id
	writeJSON(w, http.StatusCreated, profileDTO(p, 0))
}

// UpdateProfile implements PUT /profiles/{id}.
func (s *Server) UpdateProfile(w http.ResponseWriter, r *http.Request, id int64) {
	var in apigen.ProfileInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	p, err := profileFromInput(in)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	p.ID = id
	if err := s.deps.Store.UpdateProfile(r.Context(), p); err != nil {
		s.acqErr(w, err)
		return
	}
	refs, err := s.deps.Store.ProfileReferences(r.Context(), id)
	if err != nil {
		refs = -1
	}
	writeJSON(w, http.StatusOK, profileDTO(p, refs))
}

// DeleteProfile implements DELETE /profiles/{id}.
//
// Refused while anything still points at the profile. Silently orphaning a
// library item onto a profile id that no longer exists is the kind of damage
// nobody sees until an upgrade decision goes strange months later.
func (s *Server) DeleteProfile(w http.ResponseWriter, r *http.Request, id int64) {
	err := s.deps.Store.DeleteProfile(r.Context(), id)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, sqlite.ErrProfileInUse):
		writeError(w, http.StatusConflict, err.Error())
	// Being some kind's default is the same class of refusal as being in use:
	// a live reference the caller has to clear first, not a server fault.
	// Only ErrProfileInUse was listed, so this answered 500 — printing a
	// perfectly actionable message ("quality profile is a default for new
	// items: Movies") behind a status code that said the server broke.
	case errors.Is(err, sqlite.ErrProfileIsDefault):
		writeError(w, http.StatusConflict, err.Error())
	default:
		s.acqErr(w, err)
	}
}

// ---- indexers ----

func indexerInputToConfig(in apigen.IndexerInput) ports.IndexerConfig {
	cfg := ports.IndexerConfig{
		Name: in.Name, URL: ports.NormalizeURL(in.Url), Protocol: string(in.Protocol), Enabled: true,
	}
	if in.DailyRequestCap != nil {
		cfg.DailyRequestCap = *in.DailyRequestCap
	}
	if in.ApiKey != nil {
		cfg.APIKey = *in.ApiKey
	}
	if in.Enabled != nil {
		cfg.Enabled = *in.Enabled
	}
	if in.Categories != nil {
		cfg.Categories = *in.Categories
	}
	return cfg
}

func indexerDTO(c ports.IndexerConfig) apigen.Indexer {
	key := c.APIKey
	cats := c.Categories
	if cats == nil {
		cats = []int{}
	}
	enabled := c.Enabled
	cap := c.DailyRequestCap
	return apigen.Indexer{
		DailyRequestCap: &cap,
		Id:              c.ID, Name: c.Name, Url: c.URL, ApiKey: &key,
		Protocol: apigen.IndexerProtocol(c.Protocol), Categories: &cats, Enabled: &enabled,
	}
}

// ListIndexers implements GET /indexers.
func (s *Server) ListIndexers(w http.ResponseWriter, r *http.Request) {
	list, err := s.deps.Store.ListIndexers(r.Context())
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out := make([]apigen.Indexer, 0, len(list))
	for _, c := range list {
		out = append(out, indexerDTO(c))
	}
	writeJSON(w, http.StatusOK, out)
}

// AddIndexer implements POST /indexers.
func (s *Server) AddIndexer(w http.ResponseWriter, r *http.Request) {
	var in apigen.IndexerInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Name == "" || in.Url == "" {
		writeError(w, http.StatusBadRequest, "name, url, and protocol are required")
		return
	}
	if !in.Protocol.Valid() {
		writeError(w, http.StatusBadRequest, "protocol must be torrent or usenet")
		return
	}
	if in.DailyRequestCap != nil && *in.DailyRequestCap < 0 {
		writeError(w, http.StatusBadRequest, "daily request cap must be zero or positive")
		return
	}
	cfg := indexerInputToConfig(in)
	id, err := s.deps.Store.AddIndexer(r.Context(), cfg)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	cfg.ID = id
	writeJSON(w, http.StatusCreated, indexerDTO(cfg))
}

// TestIndexer implements POST /indexers/test.
func (s *Server) TestIndexer(w http.ResponseWriter, r *http.Request) {
	var in apigen.IndexerInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if err := s.deps.IndexerFactory(indexerInputToConfig(in)).Test(r.Context()); err != nil {
		writeError(w, http.StatusBadRequest, httpx.Diagnose(err, in.Url).Error())
		return
	}
	w.WriteHeader(http.StatusOK)
}

// searchTestSample is how many releases a search test shows: enough to see
// that results are real and in the right categories, not a results page.
const searchTestSample = 5

// TestIndexerSearch implements POST /indexers/search-test: the search test
// for the add form's config. A config that is not saved has no allowance to
// charge. One that is the same endpoint and key as a saved indexer is that
// indexer, whatever form it came from, so it is charged and honours retry
// delays like the saved row's own search test.
func (s *Server) TestIndexerSearch(w http.ResponseWriter, r *http.Request) {
	var in apigen.IndexerSearchTestInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	query := ""
	if in.Query != nil {
		query = strings.TrimSpace(*in.Query)
	}
	cfg := indexerInputToConfig(in.Indexer)
	saved, err := s.deps.Store.ListIndexers(r.Context())
	if err != nil {
		s.acqErr(w, err)
		return
	}
	started := time.Now()
	for _, existing := range saved {
		if existing.URL == cfg.URL && existing.APIKey == cfg.APIKey {
			cfg.ID = existing.ID
			page, err := s.deps.Acquisition.SearchTestIndexer(r.Context(), cfg, query)
			writeSearchTest(w, cfg.URL, query, started, page, err)
			return
		}
	}
	page, err := acquisition.SearchTestPage(r.Context(), s.deps.IndexerFactory(cfg), query)
	writeSearchTest(w, cfg.URL, query, started, page, err)
}

// TestIndexerSearchById implements POST /indexers/{id}/search-test with the
// saved config, charged like a manual search.
func (s *Server) TestIndexerSearchById(w http.ResponseWriter, r *http.Request, id int64) {
	var in apigen.IndexerSearchTestQuery
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid body")
			return
		}
	}
	cfg, err := s.deps.Store.GetIndexer(r.Context(), id)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	query := ""
	if in.Query != nil {
		query = strings.TrimSpace(*in.Query)
	}
	started := time.Now()
	page, err := s.deps.Acquisition.SearchTestIndexer(r.Context(), cfg, query)
	writeSearchTest(w, cfg.URL, query, started, page, err)
}

func writeSearchTest(w http.ResponseWriter, rawURL, query string, started time.Time, page ports.IndexerPage, err error) {
	if err != nil {
		writeError(w, http.StatusBadRequest, httpx.Diagnose(err, rawURL).Error())
		return
	}
	releases := page.Releases
	// The count is what matched, when the indexer says; otherwise what came
	// back on the one page this test asked for.
	count := len(releases)
	if page.MetadataKnown && page.Total > count {
		count = page.Total
	}
	out := apigen.IndexerSearchTestResult{
		Query: query, Count: count, DurationMs: time.Since(started).Milliseconds(),
		Releases: make([]apigen.IndexerSearchTestRelease, 0, min(len(releases), searchTestSample)),
	}
	for _, rel := range releases[:min(len(releases), searchTestSample)] {
		sample := apigen.IndexerSearchTestRelease{Title: rel.Title, Size: rel.Size}
		if !rel.PublishDate.IsZero() {
			published := rel.PublishDate
			sample.PublishDate = &published
		}
		if rel.SeedersKnown {
			seeders := rel.Seeders
			sample.Seeders = &seeders
		}
		out.Releases = append(out.Releases, sample)
	}
	writeJSON(w, http.StatusOK, out)
}

// DeleteIndexer implements DELETE /indexers/{id}.
func (s *Server) DeleteIndexer(w http.ResponseWriter, r *http.Request, id int64) {
	if err := s.deps.Store.DeleteIndexer(r.Context(), id); err != nil {
		s.acqErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- download clients ----

func clientInputToConfig(in apigen.DownloadClientInput) ports.ClientConfig {
	cfg := ports.ClientConfig{
		Type: string(in.Type), Name: in.Name,
		URL:      ports.NormalizeServiceURL(in.Url, ports.DefaultPortFor(string(in.Type))),
		Category: "monarr", Enabled: true,
	}
	if in.Username != nil {
		cfg.Username = *in.Username
	}
	if in.Password != nil {
		cfg.Password = *in.Password
	}
	if in.Category != nil && *in.Category != "" {
		cfg.Category = *in.Category
	}
	if in.Enabled != nil {
		cfg.Enabled = *in.Enabled
	}
	if in.ManualApproval != nil {
		cfg.ManualApproval = *in.ManualApproval
	}
	if in.RemoveCompleted != nil {
		cfg.RemoveCompleted = *in.RemoveCompleted
	} else {
		// Unset means the caller has no opinion, so take the one the client
		// type implies — the same split migration 0025 applied to existing
		// rows. Usenet is finished with the payload; a torrent is still
		// seeding and its data is not monarr's to throw away on a guess.
		cfg.RemoveCompleted = ports.ProtocolOfClient(cfg.Type) == "usenet"
	}
	if in.Mode != nil {
		cfg.Mode = string(*in.Mode)
	} else if cfg.Type == "nzbd" || cfg.Type == "runner-torrent" {
		cfg.Mode = "push"
	}
	if in.PathMappings != nil {
		for _, m := range *in.PathMappings {
			// Blank halves are form noise, not a mapping.
			if strings.TrimSpace(m.Remote) == "" || strings.TrimSpace(m.Local) == "" {
				continue
			}
			cfg.PathMappings = append(cfg.PathMappings, ports.PathMapping{
				Remote: strings.TrimSpace(m.Remote), Local: strings.TrimSpace(m.Local),
			})
		}
	}
	return cfg
}

func clientDTO(c ports.ClientConfig) apigen.DownloadClientConfig {
	user, cat, enabled, manual := c.Username, c.Category, c.Enabled, c.ManualApproval
	removeDone := c.RemoveCompleted
	mode := apigen.DownloadClientConfigMode(c.Mode)
	if c.Mode == "" {
		mode = "poll"
	}
	masked := ""
	if c.Password != "" {
		masked = "••••"
	}
	out := apigen.DownloadClientConfig{
		Id: c.ID, Type: apigen.DownloadClientConfigType(c.Type), Name: c.Name, Url: c.URL,
		Username: &user, Password: &masked, Category: &cat, Enabled: &enabled,
		ManualApproval: &manual, Mode: &mode, RemoveCompleted: &removeDone,
	}
	if len(c.PathMappings) > 0 {
		maps := make([]apigen.PathMapping, 0, len(c.PathMappings))
		for _, m := range c.PathMappings {
			maps = append(maps, apigen.PathMapping{Remote: m.Remote, Local: m.Local})
		}
		out.PathMappings = &maps
	}
	return out
}

// ListDownloadClients implements GET /downloadclients.
func (s *Server) ListDownloadClients(w http.ResponseWriter, r *http.Request) {
	list, err := s.deps.Store.ListDownloadClients(r.Context())
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out := make([]apigen.DownloadClientConfig, 0, len(list))
	for _, c := range list {
		out = append(out, clientDTO(c))
	}
	writeJSON(w, http.StatusOK, out)
}

// AddDownloadClient implements POST /downloadclients.
func (s *Server) AddDownloadClient(w http.ResponseWriter, r *http.Request) {
	var in apigen.DownloadClientInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Name == "" || in.Url == "" {
		writeError(w, http.StatusBadRequest, "type, name, and url are required")
		return
	}
	if !in.Type.Valid() {
		writeError(w, http.StatusBadRequest, "unknown download client type "+string(in.Type))
		return
	}
	cfg := clientInputToConfig(in)
	id, err := s.deps.Store.AddDownloadClient(r.Context(), cfg)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	cfg.ID = id
	writeJSON(w, http.StatusCreated, clientDTO(cfg))
}

// TestDownloadClient implements POST /downloadclients/test.
func (s *Server) TestDownloadClient(w http.ResponseWriter, r *http.Request) {
	var in apigen.DownloadClientInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid body")
		return
	}
	if err := s.deps.ClientFactory(clientInputToConfig(in)).Test(r.Context()); err != nil {
		writeError(w, http.StatusBadRequest, httpx.Diagnose(err, in.Url).Error())
		return
	}
	w.WriteHeader(http.StatusOK)
}

// TestIndexerById implements POST /indexers/{id}/test: run the reachability
// test against the SAVED config — no re-typing credentials.
func (s *Server) TestIndexerById(w http.ResponseWriter, r *http.Request, id int64) {
	cfg, err := s.deps.Store.GetIndexer(r.Context(), id)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	if err := s.deps.IndexerFactory(cfg).Test(r.Context()); err != nil {
		writeError(w, http.StatusBadRequest, httpx.Diagnose(err, cfg.URL).Error())
		return
	}
	w.WriteHeader(http.StatusOK)
}

// TestDownloadClientById implements POST /downloadclients/{id}/test.
func (s *Server) TestDownloadClientById(w http.ResponseWriter, r *http.Request, id int64) {
	cfg, err := s.deps.Store.GetDownloadClient(r.Context(), id)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	if err := s.deps.ClientFactory(cfg).Test(r.Context()); err != nil {
		// A Test button exists to say what to change, not merely that
		// something is wrong.
		writeError(w, http.StatusBadRequest, httpx.Diagnose(err, cfg.URL).Error())
		return
	}
	w.WriteHeader(http.StatusOK)
}

// UpdateDownloadClient implements PUT /downloadclients/{id}. The stored
// password is preserved when the form sends the masked placeholder (or
// nothing), so an edit never blanks credentials the UI can't see.
func (s *Server) UpdateDownloadClient(w http.ResponseWriter, r *http.Request, id int64) {
	var in apigen.DownloadClientInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Name == "" || in.Url == "" {
		writeError(w, http.StatusBadRequest, "type, name, and url are required")
		return
	}
	if !in.Type.Valid() {
		writeError(w, http.StatusBadRequest, "unknown download client type "+string(in.Type))
		return
	}
	existing, err := s.deps.Store.GetDownloadClient(r.Context(), id)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	cfg := clientInputToConfig(in)
	cfg.ID = id
	if in.Mode == nil {
		cfg.Mode = existing.Mode
	}
	if cfg.Password == "" || cfg.Password == "••••" {
		cfg.Password = existing.Password
	}
	if err := s.deps.Store.UpdateDownloadClient(r.Context(), cfg); err != nil {
		s.acqErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, clientDTO(cfg))
}

// DeleteDownloadClient implements DELETE /downloadclients/{id}.
func (s *Server) DeleteDownloadClient(w http.ResponseWriter, r *http.Request, id int64) {
	if err := s.deps.Store.DeleteDownloadClient(r.Context(), id); err != nil {
		s.acqErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- search / grab / queue ----

// SearchReleases implements GET /library/{id}/releases.
func (s *Server) SearchReleases(w http.ResponseWriter, r *http.Request, id int64, params apigen.SearchReleasesParams) {
	season, episode := 0, 0
	copyID := int64(0)
	if params.Season != nil {
		season = *params.Season
	}
	if params.Episode != nil {
		episode = *params.Episode
	}
	if params.CopyId != nil {
		copyID = *params.CopyId
	}
	cands, status, err := s.deps.Acquisition.SearchCopyDetailed(r.Context(), id, copyID, season, episode)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	if status.Partial {
		w.Header().Set("X-Monarr-Search-Partial", "true")
		reason := strings.NewReplacer("\r", " ", "\n", " ").Replace(strings.Join(status.Reasons, "; "))
		w.Header().Set("X-Monarr-Search-Reason", reason)
	}
	out := make([]apigen.ReleaseCandidate, 0, len(cands))
	for _, c := range cands {
		match := apiMatchEvidence(c.Match)
		rc := apigen.ReleaseCandidate{
			Title: c.Release.Title, DownloadUrl: c.Release.DownloadURL,
			Indexer: c.Release.Indexer, Protocol: c.Release.Protocol,
			Size: c.Release.Size, Seeders: c.Release.Seeders, Age: c.Age,
			Quality: c.QualityStr, Score: c.Score, Accepted: c.Accepted, IsUpgrade: c.IsUpgrade,
			Rejections: []apigen.Rejection{}, Match: match, CandidateToken: c.Token,
		}
		if c.HDR.Tier != "" {
			h := releaseHDRDTO(c.HDR)
			rc.Hdr = &h
		}
		if c.MeasuredHDR != nil {
			h := releaseHDRDTO(*c.MeasuredHDR)
			rc.MeasuredHdr = &h
		}
		rc.Probe = probeEvidenceDTO(c.Probe)
		if c.BlacklistReason != "" {
			reason := c.BlacklistReason
			rc.BlacklistReason = &reason
		}
		if len(c.Formats) > 0 {
			fs := c.Formats
			rc.Formats = &fs
		}
		if len(c.Languages) > 0 {
			ls := c.Languages
			rc.Languages = &ls
		}
		if c.Release.InfoURL != "" {
			u := c.Release.InfoURL
			rc.InfoUrl = &u
		}
		if c.Warning != "" {
			warning := c.Warning
			rc.Warning = &warning
		}
		for _, rej := range c.Rejections {
			rc.Rejections = append(rc.Rejections, apigen.Rejection{Code: rej.Code, Reason: rej.Reason})
		}
		out = append(out, rc)
	}
	writeJSON(w, http.StatusOK, out)
}

// GrabRelease implements POST /grab.
func (s *Server) GrabRelease(w http.ResponseWriter, r *http.Request) {
	var in apigen.GrabRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Title == "" || in.DownloadUrl == "" || in.RequestId == "" || in.Intent != apigen.AdditionalCopy {
		writeError(w, http.StatusBadRequest, "mediaItemId, title, downloadUrl, protocol, intent=additional_copy, requestId required")
		return
	}
	req := acquisition.GrabRequest{
		MediaItemID: in.MediaItemId, Season: -1,
		Title: in.Title, DownloadURL: in.DownloadUrl, Protocol: in.Protocol,
		RequestID: in.RequestId,
	}
	if in.DownloadAnyway != nil {
		req.AllowBlacklisted = *in.DownloadAnyway
	}
	if in.Season != nil {
		req.Season = *in.Season
	}
	if in.Episode != nil {
		req.Episode = *in.Episode
	}
	if in.CopyId != nil {
		req.CopyID = *in.CopyId
	}
	if in.Indexer != nil {
		req.Indexer = *in.Indexer
	}
	if in.Size != nil {
		req.Size = *in.Size
	}
	if in.CandidateToken != nil {
		req.CandidateToken = *in.CandidateToken
	}
	id, err := s.deps.Acquisition.GrabManual(r.Context(), req)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]int64{"id": id})
}

// ListQueue implements GET /queue.
//
// Unfiltered it is what it always was: the last hundred rows, every state.
// With a filter it is one page of one group — which is what the Activity
// page asks for now, because "Finished" was a section that only ever grew.
func (s *Server) ListQueue(w http.ResponseWriter, r *http.Request, params apigen.ListQueueParams) {
	rows, err := s.queueRows(r.Context(), params)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out, err := s.queueItems(r.Context(), rows)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) queueItems(ctx context.Context, rows []sqlite.Download) ([]apigen.QueueItem, error) {
	out := make([]apigen.QueueItem, 0, len(rows))
	ids := make([]int64, 0, len(rows))
	for _, d := range rows {
		ids = append(ids, d.ID)
	}
	publications, err := s.deps.Store.ListPublicationsForDownloads(ctx, ids)
	if err != nil {
		return nil, err
	}
	var pubIDs []int64
	for _, ps := range publications {
		for _, p := range ps {
			pubIDs = append(pubIDs, p.ID)
		}
	}
	publicationFiles, err := s.deps.Store.ListPublicationFilesFor(ctx, pubIDs)
	if err != nil {
		return nil, err
	}
	for _, d := range rows {
		copyID, clientID := d.CopyID, d.ClientID
		save, imp := d.SavePath, d.ImportPath
		item := apigen.QueueItem{
			Id: d.ID, MediaItemId: d.MediaItemID, CopyId: &copyID, ClientId: &clientID,
			Title: d.ReleaseTitle, State: d.State, Progress: float32(d.Progress),
			Protocol: d.Protocol, Quality: d.Quality.Display(),
			SavePath: &save, ImportPath: &imp, AddedAt: d.AddedAt,
		}
		if attempts, blockedSince, retryAt, retryable := s.deps.Acquisition.ImportRetryStatus(d); retryable {
			item.ImportRetryAttempts = &attempts
			if !blockedSince.IsZero() {
				item.ImportBlockedSince = &blockedSince
			}
			if !retryAt.IsZero() {
				item.ImportRetryAt = &retryAt
			}
		}
		phase, parked := apigen.QueueItemSubmissionPhase(d.SubmissionPhase), d.ParkedReason
		item.SubmissionPhase = &phase
		item.ParkedReason = &parked
		reservationActionable := !d.Superseded && !d.CleanupPending && d.State != "imported" && d.State != "importing" && (d.SubmissionPhase == "uncertain" || d.ParkedAt.UnixMilli() > 0)
		item.ReservationActionable = &reservationActionable
		s.fillPipelineV2(&item, d, publications[d.ID], publicationFiles)
		if d.PlanID != 0 {
			item.PlanId = &d.PlanID
			if plan, e := s.deps.Store.GetAcquisitionPlan(ctx, d.PlanID); e == nil {
				item.PlanState = &plan.State
				var facts map[string]interface{}
				if json.Unmarshal(plan.Decision, &facts) == nil {
					item.Selection = &facts
				}
			}
		}
		if d.RunnerControl != "" {
			var control map[string]interface{}
			if json.Unmarshal([]byte(d.RunnerControl), &control) == nil {
				item.Control = &control
			}
		}
		if d.MatchEvidence.Version > 0 {
			match := apiMatchEvidence(d.MatchEvidence)
			item.Match = &match
		}
		if d.Error != "" {
			e := d.Error
			item.Error = &e
		}
		// The live stage rides on the row, not on a panel somewhere else.
		//
		// Copying into the library is not a different kind of thing from
		// fetching the release — it is the next part of the same job, and
		// putting it on its own surface made you look in two places to answer
		// one question. So the row carries whatever is happening to it right
		// now, down to the bytes and the rate, and the stage word changes as
		// it moves. `state` is untouched and still the persisted lifecycle;
		// `stage` is finer-grained, lives only while something is moving, and
		// is the only thing that knows the difference between repairing and
		// extracting.
		if live, ok := s.deps.Acquisition.LiveStage(d.ID); ok {
			stage := live.Stage
			item.Stage = &stage
			if live.Bytes > 0 {
				b := live.Bytes
				item.Bytes = &b
			}
			if live.Total > 0 {
				t := live.Total
				item.Total = &t
			}
			if live.BytesPerSecond > 0 {
				r := float32(live.BytesPerSecond)
				item.BytesPerSecond = &r
			}
			if live.Detail != "" {
				dt := live.Detail
				item.StageDetail = &dt
			}
			if live.Peer != "" {
				pr := live.Peer
				item.StagePeer = &pr
			}
			since := live.StartedAt
			item.StageSince = &since
		}
		a, e := s.deps.Store.GetImportAttempt(ctx, d.ID, d.GenerationKey)
		if errors.Is(e, sql.ErrNoRows) {
			a = sqlite.ImportAttempt{ImportAttemptKey: sqlite.ImportAttemptKey{DownloadID: d.ID, GenerationKey: d.GenerationKey}}
			e = nil
			if d.State == "imported" {
				a.Outcome = "completed"
			}
		}
		if e != nil {
			return nil, e
		}
		status := importStatus(a)
		item.ImportControl = &status
		if state := s.deps.Acquisition.ImportStatus(d.ID); state != "" {
			importState := apigen.QueueItemImportState(state)
			item.ImportState = &importState
		}
		if wait := s.deps.Acquisition.ImportWait(d.ID); wait != "" {
			item.ImportWait = &wait
		}
		if len(d.Handoff) > 0 {
			steps := make([]apigen.HandoffEntry, 0, len(d.Handoff))
			for _, h := range d.Handoff {
				he := apigen.HandoffEntry{Step: h.Step, At: h.At}
				if h.Detail != "" {
					detail := h.Detail
					he.Detail = &detail
				}
				steps = append(steps, he)
			}
			item.Handoff = &steps
		}
		out = append(out, item)
	}
	return out, nil
}

// RemoveQueueItem implements DELETE /queue/{id}.
func (s *Server) RemoveQueueItem(w http.ResponseWriter, r *http.Request, id int64, params apigen.RemoveQueueItemParams) {
	fromClient := params.FromClient != nil && *params.FromClient
	remove := s.deps.Acquisition.RemoveDownload
	if fromClient && params.Blocklist != nil && *params.Blocklist {
		remove = func(ctx context.Context, id int64, _ bool) error {
			return s.deps.Acquisition.CancelAndBlocklist(ctx, id)
		}
	}
	if err := remove(r.Context(), id, fromClient); err != nil {
		s.acqErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ImportQueueItem implements POST /queue/{id}/import: approve a held
// download or retry a failed import. An import error is a 400 with the
// reason — the row stays retryable — while a missing row is a 404.
func (s *Server) ImportQueueItem(w http.ResponseWriter, r *http.Request, id int64) {
	err := s.deps.Acquisition.ImportNow(r.Context(), id)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, acquisition.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
}

// CancelQueueImport implements POST /queue/{id}/cancel-import. Cancellation
// keeps the completed payload and returns the row to a restartable state.
func (s *Server) CancelQueueImport(w http.ResponseWriter, r *http.Request, id int64) {
	var body importIdentity
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeError(w, 400, "current generationKey and epoch required")
		return
	}
	key, err := body.key(id)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	result, err := s.deps.Acquisition.CancelImportAttempt(r.Context(), id, &key)
	if err != nil {
		s.importControlErr(w, err)
		return
	}
	if result.Status == "cancelled" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"status": result.Status, "attempt": importStatus(result.Attempt), "reviewRequired": result.ReviewRequired})
}

// BlocklistQueueItem implements POST /queue/{id}/blocklist: declare the
// release bad, blocklist it, and search a replacement.
func (s *Server) BlocklistQueueItem(w http.ResponseWriter, r *http.Request, id int64) {
	if err := s.deps.Acquisition.BlocklistReplace(r.Context(), id); err != nil {
		s.acqErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ScanImportPath implements GET /import/scan: list the media files Monarr
// can see under a path (the manual-import preview).
func (s *Server) ScanImportPath(w http.ResponseWriter, r *http.Request, params apigen.ScanImportPathParams) {
	scan := s.deps.Acquisition.ScanImportPath
	if params.Depth != nil {
		if *params.Depth != 1 {
			writeError(w, http.StatusBadRequest, "depth must be 1 (one folder) or absent (the whole tree)")
			return
		}
		scan = s.deps.Acquisition.ScanImportFolder
	}
	files, err := scan(r.Context(), params.Path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	out := make([]apigen.ScannedFile, 0, len(files))
	for _, f := range files {
		eps := f.Episodes
		if eps == nil {
			eps = []int{}
		}
		snapshotIdentity := f.SnapshotIdentity
		out = append(out, apigen.ScannedFile{
			Path: f.Path, Name: f.Name, Size: f.Size, Kind: f.Kind,
			Quality: f.Quality, Season: f.Season, Episodes: eps, SnapshotIdentity: &snapshotIdentity,
			Publication: scannedPublicationDTO(f.Publication),
		})
		if f.Subtitles > 0 {
			n := f.Subtitles
			out[len(out)-1].Subtitles = &n
		}
		if f.Skipped != "" {
			skipped := f.Skipped
			out[len(out)-1].Skipped = &skipped
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func scannedPublicationDTO(p *acquisition.ScannedPublication) *apigen.ScannedPublication {
	if p == nil {
		return nil
	}
	return &apigen.ScannedPublication{DownloadId: p.DownloadID, PublicationId: p.PublicationID, Path: p.Path, Outcome: p.Outcome}
}

// PlanImport implements POST /import/plan: the Import file… confirm step.
func (s *Server) PlanImport(w http.ResponseWriter, r *http.Request) {
	var in apigen.ImportPlanRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	req := acquisition.ItemImportPlanRequest{MediaItemID: in.MediaItemId}
	if in.CopyId != nil {
		req.CopyID = *in.CopyId
	}
	if in.RemoveOriginal != nil {
		req.RemoveOriginal = *in.RemoveOriginal
	}
	if in.QualitySource != nil {
		req.QualitySource = string(*in.QualitySource)
	}
	for _, f := range in.Files {
		file := acquisition.ItemImportFile{Path: f.Path, Season: -1}
		if f.Season != nil {
			file.Season = *f.Season
		}
		if f.Episodes != nil {
			file.Episodes = *f.Episodes
		}
		req.Files = append(req.Files, file)
	}
	plan, err := s.deps.Acquisition.PlanItemImport(r.Context(), req)
	switch {
	case err == nil:
	case errors.Is(err, acquisition.ErrNotFound), errors.Is(err, sqlite.ErrNotFound), errors.Is(err, sql.ErrNoRows):
		writeError(w, http.StatusNotFound, "not found")
		return
	case errors.Is(err, acquisition.ErrInvalidImportPlan), errors.Is(err, acquisition.ErrNoLibraryFolder):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

// GetManualImportDefaultPath implements GET /import/default-path.
func (s *Server) GetManualImportDefaultPath(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, apigen.ImportPathDefault{
		Path: s.deps.Acquisition.ManualImportDefaultPath(r.Context()),
	})
}

// ManualImport implements POST /import/manual: validate the selection and
// queue an Activity job. Copying belongs to an importer worker, never to the
// request goroutine.
func (s *Server) ManualImport(w http.ResponseWriter, r *http.Request) {
	var in apigen.ManualImportRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Path == "" || in.MediaItemId == 0 {
		writeError(w, http.StatusBadRequest, "path and mediaItemId are required")
		return
	}
	req := acquisition.ManualImportRequest{Path: in.Path, MediaItemID: in.MediaItemId}
	if in.ReviewLegacy != nil {
		req.ReviewLegacy = *in.ReviewLegacy
	}
	if in.ReviewLegacyFingerprint != nil {
		req.ReviewLegacyFingerprint = *in.ReviewLegacyFingerprint
	}
	if in.ReviewLegacyFiles != nil {
		req.ReviewLegacyFiles = make([]acquisition.CompletedFileSelection, 0, len(*in.ReviewLegacyFiles))
		for _, file := range *in.ReviewLegacyFiles {
			req.ReviewLegacyFiles = append(req.ReviewLegacyFiles, acquisition.CompletedFileSelection{
				Path: file.Path, SnapshotIdentity: file.SnapshotIdentity,
			})
		}
	}
	if in.Paths != nil {
		req.Paths = *in.Paths
	}
	if in.CopyId != nil {
		req.CopyID = *in.CopyId
	}
	if in.DownloadId != nil {
		req.DownloadID = *in.DownloadId
	}
	if in.EpisodeTargets != nil {
		req.EpisodeTargets = make(map[string]sqlite.HandoffEpisodeTarget, len(*in.EpisodeTargets))
		for _, t := range *in.EpisodeTargets {
			req.EpisodeTargets[t.Path] = sqlite.HandoffEpisodeTarget{Season: t.Season, Episodes: t.Episodes}
		}
	}
	if in.RemoveOriginal != nil {
		req.RemoveOriginal = *in.RemoveOriginal
	}
	if in.QualitySource != nil {
		req.QualitySource = string(*in.QualitySource)
	}
	id, err := s.deps.Acquisition.QueueManualImport(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, apigen.ManualImportAccepted{DownloadId: id})
}

// ListWanted implements GET /wanted.
func (s *Server) ListWanted(w http.ResponseWriter, r *http.Request) {
	rows, err := s.deps.Acquisition.WantedList(r.Context())
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out := make([]apigen.WantedItem, 0, len(rows))
	for _, ws := range rows {
		out = append(out, apigen.WantedItem{
			WantableId: ws.WantableID, MediaItemId: ws.MediaItemID,
			Title: ws.Title, Detail: ws.Detail, Missing: ws.Missing, Current: ws.Current,
			Copy: ws.Copy, CopyId: ws.CopyID, Reason: apigen.WantedItemReason(ws.Reason),
			Kind: apigen.WantedItemKind(ws.Kind), Season: ws.Season, Episode: ws.Episode,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func wantedSearchDTO(run acquisition.WantedSearchRun) apigen.WantedSearchRun {
	scope := apigen.WantedSearchScope{Scope: apigen.WantedSearchScopeScope(run.Scope)}
	if run.Reason != "" {
		reason := apigen.WantedSearchScopeReason(run.Reason)
		scope.Reason = &reason
	}
	if run.MediaItemID != 0 {
		scope.MediaItemId = &run.MediaItemID
	}
	if run.WantableID != "" {
		scope.WantableId = &run.WantableID
	}
	out := apigen.WantedSearchRun{
		RunId: run.RunID, Scope: scope, ScopeLabel: run.ScopeLabel,
		Status: apigen.WantedSearchRunStatus(run.Status), CreatedAt: run.CreatedAt,
		TargetDelayMs: run.TargetDelayMs, Selected: run.Selected, Processed: run.Processed,
		Searched: run.Searched, Skipped: run.Skipped, Failed: run.Failed, Grabbed: run.Grabbed,
	}
	if !run.StartedAt.IsZero() {
		out.StartedAt = &run.StartedAt
	}
	if !run.FinishedAt.IsZero() {
		out.FinishedAt = &run.FinishedAt
	}
	if run.Waiting != "" {
		out.Waiting = &run.Waiting
	}
	if !run.CancelRequestedAt.IsZero() {
		out.CancelRequestedAt = &run.CancelRequestedAt
	}
	if run.Error != "" {
		out.Error = &run.Error
	}
	return out
}

// CreateWantedSearch validates the discriminated request before the service
// snapshots any server-owned membership.
func (s *Server) CreateWantedSearch(w http.ResponseWriter, r *http.Request) {
	var body apigen.WantedSearchRequest
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req := acquisition.WantedSearchRequest{Scope: string(body.Scope), TargetDelay: body.TargetDelayMs}
	if body.RequestId != nil {
		req.RequestID = *body.RequestId
	}
	if body.Reason != nil {
		req.Reason = acquisition.WantedReason(*body.Reason)
	}
	if body.MediaItemId != nil {
		req.MediaItemID = *body.MediaItemId
	}
	if body.WantableId != nil {
		req.WantableID = *body.WantableId
	}
	run, err := s.deps.Acquisition.StartWantedSearch(r.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, sqlite.ErrWantedSearchRequestConflict):
			writeError(w, http.StatusConflict, err.Error())
		case errors.Is(err, acquisition.ErrInvalidWantedSearch):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, acquisition.ErrNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		default:
			s.acqErr(w, err)
		}
		return
	}
	writeJSON(w, http.StatusAccepted, wantedSearchDTO(run))
}

func (s *Server) ListWantedSearches(w http.ResponseWriter, r *http.Request) {
	runs, err := s.deps.Acquisition.WantedSearches(r.Context())
	if err != nil {
		s.acqErr(w, err)
		return
	}
	items := make([]apigen.WantedSearchRun, 0, len(runs))
	for _, run := range runs {
		items = append(items, wantedSearchDTO(run))
	}
	writeJSON(w, http.StatusOK, apigen.WantedSearchRunsPage{Items: items})
}

func (s *Server) GetWantedSearch(w http.ResponseWriter, r *http.Request, runID apigen.WantedSearchRunId) {
	run, err := s.deps.Acquisition.WantedSearch(r.Context(), runID)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, wantedSearchDTO(run))
}

func (s *Server) CancelWantedSearch(w http.ResponseWriter, r *http.Request, runID apigen.WantedSearchRunId) {
	before, err := s.deps.Acquisition.WantedSearch(r.Context(), runID)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	run, err := s.deps.Acquisition.CancelWantedSearch(r.Context(), runID)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	status := http.StatusOK
	if before.Status == "queued" || before.Status == "running" {
		status = http.StatusAccepted
	}
	writeJSON(w, status, wantedSearchDTO(run))
}

func (s *Server) ListWantedSearchResults(w http.ResponseWriter, r *http.Request, runID apigen.WantedSearchRunId, params apigen.ListWantedSearchResultsParams) {
	limit, offset := 100, 0
	if params.Limit != nil {
		limit = *params.Limit
	}
	if params.Offset != nil {
		offset = *params.Offset
	}
	rows, err := s.deps.Acquisition.WantedSearchResults(r.Context(), runID, limit, offset)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	items := make([]apigen.WantedSearchResult, 0, len(rows))
	for _, row := range rows {
		dto := apigen.WantedSearchResult{Ordinal: row.Ordinal, WantableId: row.WantableID,
			Label: row.Label, State: apigen.WantedSearchResultState(row.State), Seen: row.Seen,
			Matched: row.Matched, Accepted: row.Accepted, FinishedAt: row.FinishedAt,
			Grabbed: optStr(row.Grabbed), Error: optStr(row.Error)}
		if row.Skipped != "" {
			skipped := apigen.WantedSearchResultSkipped(row.Skipped)
			dto.Skipped = &skipped
		}
		items = append(items, dto)
	}
	writeJSON(w, http.StatusOK, apigen.WantedSearchResultsPage{Items: items, Limit: limit, Offset: offset})
}

// ListBlocklist implements GET /blocklist.
func (s *Server) ListBlocklist(w http.ResponseWriter, r *http.Request) {
	rows, err := s.deps.Store.ListBlocklist(r.Context())
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out := make([]apigen.BlocklistEntry, 0, len(rows))
	for _, b := range rows {
		out = append(out, apigen.BlocklistEntry{
			Id: b.ID, MediaItemId: b.MediaItemID, ReleaseTitle: b.ReleaseTitle,
			Indexer: b.Indexer, Reason: b.Reason, CreatedAt: b.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// RemoveBlocklistEntry implements DELETE /blocklist/{id}.
func (s *Server) RemoveBlocklistEntry(w http.ResponseWriter, r *http.Request, id int64) {
	if err := s.deps.Store.DeleteBlocklist(r.Context(), id); err != nil {
		s.acqErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GetCalendar implements GET /calendar.
func (s *Server) GetCalendar(w http.ResponseWriter, r *http.Request, params apigen.GetCalendarParams) {
	entries, err := s.deps.Store.Calendar(r.Context(), params.Start, params.End)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out := make([]apigen.CalendarEntry, 0, len(entries))
	for _, e := range entries {
		entry := apigen.CalendarEntry{
			Date: e.Date, Kind: e.Kind, MediaItemId: e.MediaItemID,
			Title: e.Title, Detail: e.Detail, HasFile: e.HasFile,
		}
		// Ids only when we have them: an absent field says "unknown", where a
		// zero would say "TMDB id 0" and match whatever the consumer stores
		// for its own unknowns.
		if e.TmdbID != 0 {
			id := e.TmdbID
			entry.TmdbId = &id
		}
		if e.ImdbID != "" {
			imdb := e.ImdbID
			entry.ImdbId = &imdb
		}
		// The presentation extras, added with the calendar rebuild. Same
		// rule as the ids throughout: absent means unknown, because a zero
		// runtime and a 0-minute runtime are not the same claim.
		if e.PosterPath != "" {
			p := e.PosterPath
			entry.PosterPath = &p
		}
		if e.Runtime > 0 {
			rt := e.Runtime
			entry.Runtime = &rt
		}
		mon := e.Monitored
		entry.Monitored = &mon
		if e.Kind == "episode" {
			season, ep := e.SeasonNumber, e.EpisodeNumber
			entry.SeasonNumber, entry.EpisodeNumber = &season, &ep
			if e.EpisodeTitle != "" {
				t := e.EpisodeTitle
				entry.EpisodeTitle = &t
			}
			if e.Network != "" {
				n := e.Network
				entry.Network = &n
			}
			if at, ok := composeAirTime(e.Date, e.AirsTime, e.AirsTimezone); ok {
				entry.AirDateUtc = &at
			}
		}
		out = append(out, entry)
	}
	writeJSON(w, http.StatusOK, out)
}

// locationCache memoizes time.LoadLocation, which reads and parses the
// zoneinfo database on every call — the calendar asks for the same handful
// of zones once per row.
var locationCache sync.Map // string -> *time.Location

func loadLocation(name string) (*time.Location, bool) {
	if v, ok := locationCache.Load(name); ok {
		loc, ok := v.(*time.Location)
		// Failed lookups are cached as a typed nil. A type assertion still
		// succeeds for that sentinel, so check the pointer too; otherwise the
		// second request for an unknown zone reaches ParseInLocation with a nil
		// location and panics instead of cleanly omitting the air time.
		return loc, ok && loc != nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		// Cache the failure too: an unknown zone name stored on an item is
		// wrong permanently, not intermittently, and retrying the parse on
		// every row of every request buys nothing.
		locationCache.Store(name, (*time.Location)(nil))
		return nil, false
	}
	locationCache.Store(name, loc)
	return loc, true
}

// composeAirTime turns an air DATE plus the show's broadcast slot into the
// exact UTC instant that episode airs (ADR 0016).
//
// Composing here rather than storing an instant is what makes DST correct
// for free: a 21:00 America/New_York show is 02:00Z in January and 01:00Z in
// July, and each date carries its own offset. Any piece missing or
// unparsable returns false and the field is omitted — never guessed.
func composeAirTime(date, airsTime, tz string) (time.Time, bool) {
	if date == "" || airsTime == "" || tz == "" {
		return time.Time{}, false
	}
	loc, ok := loadLocation(tz)
	if !ok {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("2006-01-02 15:04", date+" "+airsTime, loc)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// ---- notifiers (Phase 3) ----

func notifierFromInput(in apigen.NotifierInput) ports.NotifierConfig {
	cfg := ports.NotifierConfig{
		Type: string(in.Type), Name: in.Name,
		OnGrab: true, OnImport: true, OnFailed: true, OnHealth: false, Enabled: true,
	}
	if in.Settings != nil {
		cfg.Settings = *in.Settings
	}
	// Complete the URL on the way in, so the settings row shows back exactly
	// what Monarr will dial. What a person types is a host — `plurxd`,
	// `192.168.1.10` — because that is the part they had to look up; the
	// scheme and the port are constants the software already knows.
	if u, ok := cfg.Settings["url"]; ok && u != "" {
		cfg.Settings["url"] = ports.NormalizeServiceURL(u, ports.DefaultPortFor(cfg.Type))
	}
	if in.OnGrab != nil {
		cfg.OnGrab = *in.OnGrab
	}
	if in.OnImport != nil {
		cfg.OnImport = *in.OnImport
	}
	if in.OnFailed != nil {
		cfg.OnFailed = *in.OnFailed
	}
	if in.OnHealth != nil {
		cfg.OnHealth = *in.OnHealth
	}
	if in.Enabled != nil {
		cfg.Enabled = *in.Enabled
	}
	return cfg
}

func notifierDTO(cfg ports.NotifierConfig) apigen.Notifier {
	settings := cfg.Settings
	if settings == nil {
		settings = map[string]string{}
	}
	out := apigen.Notifier{
		Id: cfg.ID, Type: apigen.NotifierType(cfg.Type), Name: cfg.Name,
		Settings: &settings,
		OnGrab:   &cfg.OnGrab, OnImport: &cfg.OnImport,
		OnFailed: &cfg.OnFailed, OnHealth: &cfg.OnHealth, Enabled: &cfg.Enabled,
	}
	if cfg.FeaturesAt != 0 {
		features, at := append([]string{}, cfg.Features...), cfg.FeaturesAt
		out.Features, out.FeaturesReadAt = &features, &at
	}
	return out
}

// ListNotifiers implements GET /notifiers.
func (s *Server) ListNotifiers(w http.ResponseWriter, r *http.Request) {
	rows, err := s.deps.Store.ListNotifiers(r.Context())
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out := make([]apigen.Notifier, 0, len(rows))
	for _, cfg := range rows {
		out = append(out, notifierDTO(cfg))
	}
	writeJSON(w, http.StatusOK, out)
}

// AddNotifier implements POST /notifiers.
func (s *Server) AddNotifier(w http.ResponseWriter, r *http.Request) {
	var body apigen.AddNotifierJSONRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if !body.Type.Valid() || body.Name == "" {
		writeError(w, http.StatusBadRequest, "type and name are required")
		return
	}
	cfg := notifierFromInput(body)
	id, err := s.deps.Store.AddNotifier(r.Context(), cfg)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	cfg.ID = id
	writeJSON(w, http.StatusCreated, notifierDTO(cfg))
}

// TestNotifier implements POST /notifiers/test.
func (s *Server) TestNotifier(w http.ResponseWriter, r *http.Request) {
	var body apigen.TestNotifierJSONRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if !body.Type.Valid() {
		writeError(w, http.StatusBadRequest, "unknown notifier type")
		return
	}
	s.runNotifierTest(w, r, 0, s.deps.NotifierFactory(notifierFromInput(body)))
}

// runNotifierTest runs a notifier's Test and writes the answer. A notifier
// that can check paths (Cinema, contract section 4.3) is handed the library
// roots Curator places files under, so the result can show this host's
// coverage alongside the result of the connection test.
func (s *Server) runNotifierTest(w http.ResponseWriter, r *http.Request, id int64, n ports.Notifier) {
	var note string
	var err error
	if pt, ok := n.(ports.PathTester); ok {
		var roots []string
		if s.deps.Store != nil {
			folders, ferr := s.deps.Store.ListRootFolders(r.Context())
			if ferr != nil {
				s.acqErr(w, ferr)
				return
			}
			for _, f := range folders {
				roots = append(roots, f.Path)
			}
		}
		if len(roots) > 0 {
			note, err = pt.TestPaths(r.Context(), roots)
		} else {
			err = n.Test(r.Context())
			if err == nil {
				note = "connected; no library roots are configured to check"
			}
		}
	} else {
		err = n.Test(r.Context())
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// A saved notifier keeps what its far side said it supports (Cinema's
	// removed_paths, contract amendment 5.3).
	if fr, ok := n.(ports.FeatureReporter); ok && id != 0 && s.deps.Store != nil && fr.LearnedFeatures() != nil {
		if ferr := s.deps.Store.SetNotifierFeatures(r.Context(), id, fr.LearnedFeatures()); ferr != nil {
			s.deps.Log.Warn("notifier test: could not store features", "notifier", id, "err", ferr)
		}
	}
	writeJSON(w, http.StatusOK, apigen.NotifierTestResult{Message: ptrIfText(note)})
}

// TestNotifierByID implements POST /notifiers/{id}/test — the same probe,
// against the SAVED config rather than whatever is typed into the add form.
//
// Download clients and indexers have had this since the beginning; notifiers
// did not, so the only way to check a saved one was to retype its settings
// into the add form and trust you retyped them identically. That tests the
// typing. This tests the notifier that actually runs after an import.
func (s *Server) TestNotifierByID(w http.ResponseWriter, r *http.Request, id int64) {
	cfg, err := s.deps.Store.GetNotifier(r.Context(), id)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	s.runNotifierTest(w, r, id, s.deps.NotifierFactory(cfg))
}

// UpdateNotifier implements PUT /notifiers/{id}.
func (s *Server) UpdateNotifier(w http.ResponseWriter, r *http.Request, id int64) {
	if _, err := s.deps.Store.GetNotifier(r.Context(), id); err != nil {
		s.acqErr(w, err)
		return
	}
	var body apigen.UpdateNotifierJSONRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if !body.Type.Valid() || body.Name == "" {
		writeError(w, http.StatusBadRequest, "type and name are required")
		return
	}
	cfg := notifierFromInput(apigen.AddNotifierJSONRequestBody(body))
	cfg.ID = id
	if err := s.deps.Store.UpdateNotifier(r.Context(), cfg); err != nil {
		s.acqErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, notifierDTO(cfg))
}

// ListDeliveries implements GET /notifiers/{id}/deliveries.
//
// The answer to "did it actually arrive?" — which, for a notifier that acts
// on a media server rather than talking to a person, is the same question as
// "is the file in my library?".
func (s *Server) ListDeliveries(w http.ResponseWriter, r *http.Request, id int64) {
	if _, err := s.deps.Store.GetNotifier(r.Context(), id); err != nil {
		s.acqErr(w, err)
		return
	}
	rows, err := s.deps.Store.ListDeliveries(r.Context(), id, 100)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out := make([]apigen.Delivery, 0, len(rows))
	for _, d := range rows {
		out = append(out, deliveryDTO(d))
	}
	writeJSON(w, http.StatusOK, out)
}

// RetryFailedDeliveries implements POST /notifiers/{id}/deliveries/retry.
//
// The schedule gives up after two and a half minutes because it is tuned for
// a restart, and a genuinely dead server should be marked failed while
// somebody is around to read it. A media server that refuses work for a day
// (plurx's queue wedged on 2026-09-28) leaves a column of failed rows that
// are all fine to send again once it is healthy — and nothing here should
// require a database session to say so.
func (s *Server) RetryFailedDeliveries(w http.ResponseWriter, r *http.Request, id int64) {
	if !s.retryableNotifier(w, r, id) {
		return
	}
	n, err := s.deps.Store.RetryFailedDeliveries(r.Context(), id)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"requeued": n})
}

// RetryDelivery implements POST /notifiers/{id}/deliveries/{deliveryId}/retry.
func (s *Server) RetryDelivery(w http.ResponseWriter, r *http.Request, id int64, deliveryID int64) {
	if !s.retryableNotifier(w, r, id) {
		return
	}
	d, err := s.deps.Store.RetryDelivery(r.Context(), id, deliveryID)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, deliveryDTO(d))
}

// retryableNotifier answers whether a retry may be queued for this notifier,
// writing the refusal itself. A disabled notifier does not fire on an import
// (notify.go gates enqueue on Enabled), so a retry — the one way an operator
// puts a row back on the queue by hand — must not send on it either: the
// worker does not check Enabled, it delivers whatever is pending.
func (s *Server) retryableNotifier(w http.ResponseWriter, r *http.Request, id int64) bool {
	cfg, err := s.deps.Store.GetNotifier(r.Context(), id)
	if err != nil {
		s.acqErr(w, err)
		return false
	}
	if !cfg.Enabled {
		writeError(w, http.StatusConflict, "notifier is disabled — enable it before retrying its deliveries")
		return false
	}
	return true
}

func deliveryDTO(d sqlite.Delivery) apigen.Delivery {
	out := apigen.Delivery{
		Id: d.ID, NotifierId: d.NotifierID, DownloadId: ptrIfSet(d.DownloadID),
		Event: d.Event, Attempts: d.Attempts,
		LastError: ptrIfText(d.LastError), Result: ptrIfText(d.Result),
		Status:    apigen.DeliveryStatus(d.Status),
		NextAt:    ptrIfSet(d.NextAt),
		CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt,
	}
	if d.IdempotencyKey == "" {
		return out
	}
	// A sub-delivery: one directory, read back from Cinema.
	attempt := d.Attempt
	out.Attempt = &attempt
	out.Directory = ptrIfText(d.Directory)
	out.PublicationId = ptrIfSet(d.PublicationID)
	out.RequestKey = ptrIfText(d.RequestKey())
	out.RemoteRequestId = ptrIfText(d.RemoteRequestID)
	out.RemoteState = ptrIfText(d.RemoteState)
	out.WaitingOn = ptrIfText(d.WaitingOn)
	out.VisibleAt = ptrIfSet(d.VisibleAt)
	if len(d.ItemIDs) > 0 {
		ids := append([]int64(nil), d.ItemIDs...)
		out.ItemIds = &ids
	}
	if len(d.ExpectedFiles) > 0 {
		files := make([]apigen.ExpectedFile, 0, len(d.ExpectedFiles))
		for _, f := range d.ExpectedFiles {
			files = append(files, apigen.ExpectedFile{Path: f.Path, Bytes: f.Bytes, MtimeNs: f.MtimeNs})
		}
		out.ExpectedFiles = &files
	}
	// Surfaced, never given up on: still not visible half an hour after
	// the import wrote it.
	if d.Status == "pending" && time.Since(time.UnixMilli(d.CreatedAt)) >= appnotify.WarningAfter {
		warn := true
		out.Warning = &warn
	}
	return out
}

func ptrIfSet(v int64) *int64 {
	if v == 0 {
		return nil
	}
	return &v
}

func ptrIfText(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

func apiMatchEvidence(e domain.MatchEvidence) apigen.MatchEvidence {
	match := apigen.MatchEvidence{
		Version: e.Version, Matched: e.Matched, Reason: e.Reason,
		Method: ptrIfText(e.Method), Code: ptrIfText(e.Code), Country: ptrIfText(e.Country),
		OriginalTitle: ptrIfText(e.OriginalTitle), ParsedTitle: ptrIfText(e.ParsedTitle),
		TargetTitle: ptrIfText(e.TargetTitle), MatchedTitle: ptrIfText(e.MatchedTitle),
	}
	if e.MatchedID != nil {
		match.MatchedId = &struct {
			Provider string `json:"provider"`
			Value    string `json:"value"`
		}{Provider: e.MatchedID.Provider, Value: e.MatchedID.Value}
	}
	if len(e.Warnings) > 0 {
		warnings := e.Warnings
		match.Warnings = &warnings
	}
	return match
}

// DeleteNotifier implements DELETE /notifiers/{id}.
func (s *Server) DeleteNotifier(w http.ResponseWriter, r *http.Request, id int64) {
	if _, err := s.deps.Store.GetNotifier(r.Context(), id); err != nil {
		s.acqErr(w, err)
		return
	}
	if err := s.deps.Store.DeleteNotifier(r.Context(), id); err != nil {
		s.acqErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// connectionsResponse is the body of GET /system/connections.
type connectionsResponse struct {
	CheckedAt   *int64              `json:"checkedAt,omitempty"`
	Connections []apigen.Connection `json:"connections"`
}

// GetConnections implements GET /system/connections.
//
// The single screen that answers "are the three apps actually talking right
// now" (plan §5.7). It reports the LAST probe rather than probing on demand:
// a page that opened four connections every few seconds would itself become
// load on the servers it is reporting about, and `checkedAt` says how fresh
// the answer is so nobody has to guess.
func (s *Server) GetConnections(w http.ResponseWriter, r *http.Request) {
	out := connectionsResponse{Connections: []apigen.Connection{}}
	// The two halves are independent: inbound callers are recorded whether
	// or not the outbound probe has ever run, and a missing monitor must not
	// hide them.
	if s.deps.Connections != nil {
		states, at := s.deps.Connections.Snapshot()
		if !at.IsZero() {
			ms := at.UnixMilli()
			out.CheckedAt = &ms
		}
		links := map[int64]acquisition.ClientLink{}
		if s.deps.Acquisition != nil {
			for _, l := range s.deps.Acquisition.Subscriptions() {
				links[l.ClientID] = l
			}
		}
		for _, st := range states {
			out.Connections = append(out.Connections, connectionDTO(st, links[st.ID]))
		}
	}
	// The other direction. Everything above is something Monarr reaches out
	// to; these are applications that reach IN — plurx pushing watch state,
	// a compat consumer polling. Leaving them off made a plurx that was
	// configured perfectly and calling every few minutes appear nowhere at
	// all, which reads as "it is not working".
	if s.deps.Callers != nil {
		for _, c := range s.deps.Callers.List() {
			out.Connections = append(out.Connections, inboundDTO(c))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// connectionDTO folds the probe's findings and the live push state into the
// one word somebody actually reads off the page.
func connectionDTO(st health.ConnectionState, link acquisition.ClientLink) apigen.Connection {
	c := apigen.Connection{
		Name: st.Name, Kind: apigen.ConnectionKind(st.Kind), Type: st.Type,
		Url: ptrIfText(st.URL), Version: ptrIfText(st.Version),
	}
	if !st.LastSeen.IsZero() {
		ms := st.LastSeen.UnixMilli()
		c.LastContact = &ms
	}
	if link.LastSeq > 0 {
		seq := int64(link.LastSeq)
		c.LastEventSeq = &seq
	}

	state, detail := connectionState(st, link)
	c.State = apigen.ConnectionState(state)
	c.Detail = ptrIfText(detail)
	return c
}

// inboundQuietAfter is how long since a caller was last heard from before
// the row stops claiming it is talking to us. Generous: plurx's coming-soon
// rail refreshes every 15 minutes and its watch pushes are as rare as
// somebody finishing something, so a stricter window would call a perfectly
// healthy pairing quiet all afternoon.
const inboundQuietAfter = time.Hour

func inboundDTO(c Caller) apigen.Connection {
	seen := c.LastSeen.UnixMilli()
	state := apigen.Calling
	detail := fmt.Sprintf("last called %s (%d since startup)", c.LastPath, c.Calls)
	if time.Since(c.LastSeen) > inboundQuietAfter {
		state = apigen.Quiet
		detail = fmt.Sprintf("nothing since %s — last called %s",
			c.LastSeen.Format(time.RFC3339), c.LastPath)
	}
	return apigen.Connection{
		Name: c.Name, Kind: apigen.Inbound, Type: c.Agent,
		State: state, LastContact: &seen, Detail: &detail,
	}
}

func connectionState(st health.ConnectionState, link acquisition.ClientLink) (string, string) {
	switch {
	case !st.Probed:
		// Configured, and deliberately never probed — its only test is the
		// action itself. Said out loud, because a blank row reads as fine.
		return "unprobed", "not probed: its only test is a full library rescan"
	case st.Reach != nil:
		return "unreachable", st.Reach.Error()
	}
	// Answering. Now: is it actually working?
	if st.Capacity != nil {
		if problems := st.Capacity.Problems(); len(problems) > 0 {
			return "degraded", strings.Join(problems, "; ")
		}
	}
	if st.StaleFor > 5*time.Minute {
		// Never a degraded row with an empty Detail column. This branch used
		// to return st.LastError verbatim, and LastError is empty whenever
		// the last exchange did not fail — which is exactly the case here,
		// because "stale" means Monarr stopped asking, not that asking
		// failed. The result was an amber badge with nothing beside it and
		// no way to find out why. A state the panel cannot explain is worse
		// than no state at all.
		return "degraded", st.StaleMessage()
	}
	// A push client that is answering but whose stream is down is not
	// "live" — it is running on the poll, which is the fallback working as
	// designed rather than a failure.
	if link.ClientID != 0 && link.Mode == "push" {
		if link.Connected {
			return "live", ""
		}
		return "polling", "push is configured but the stream is not connected" + suffix(link.LastError)
	}
	return "polling", ""
}

func suffix(msg string) string {
	if msg == "" {
		return ""
	}
	return ": " + msg
}

// ListBackups implements GET /system/backups.
func (s *Server) ListBackups(w http.ResponseWriter, r *http.Request) {
	backups, err := s.deps.Store.ListBackups()
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out := make([]apigen.BackupInfo, 0, len(backups))
	for _, b := range backups {
		out = append(out, apigen.BackupInfo{
			Name: b.Name, SizeBytes: b.SizeBytes, CreatedAt: b.CreatedAt,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- custom formats + import lists + bulk edit (Phase 5) ----

// ListCustomFormats implements GET /customformats.
func (s *Server) ListCustomFormats(w http.ResponseWriter, r *http.Request) {
	rows, err := s.deps.Store.ListCustomFormats(r.Context())
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out := make([]apigen.CustomFormat, 0, len(rows))
	for _, f := range rows {
		score := f.Score
		out = append(out, apigen.CustomFormat{Id: f.ID, Name: f.Name, Pattern: f.Pattern, Score: &score})
	}
	writeJSON(w, http.StatusOK, out)
}

// AddCustomFormat implements POST /customformats.
func (s *Server) AddCustomFormat(w http.ResponseWriter, r *http.Request) {
	var body apigen.AddCustomFormatJSONRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" || body.Pattern == "" {
		writeError(w, http.StatusBadRequest, "name and pattern are required")
		return
	}
	if _, err := regexp.Compile("(?i)" + body.Pattern); err != nil {
		writeError(w, http.StatusBadRequest, "invalid pattern: "+err.Error())
		return
	}
	f := format.CustomFormat{Name: body.Name, Pattern: body.Pattern}
	if body.Score != nil {
		f.Score = *body.Score
	}
	id, err := s.deps.Store.AddCustomFormat(r.Context(), f)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	f.ID = id
	score := f.Score
	writeJSON(w, http.StatusCreated, apigen.CustomFormat{Id: f.ID, Name: f.Name, Pattern: f.Pattern, Score: &score})
}

// DeleteCustomFormat implements DELETE /customformats/{id}.
func (s *Server) DeleteCustomFormat(w http.ResponseWriter, r *http.Request, id int64) {
	if err := s.deps.Store.DeleteCustomFormat(r.Context(), id); err != nil {
		s.acqErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListImportLists implements GET /importlists.
func (s *Server) ListImportLists(w http.ResponseWriter, r *http.Request) {
	rows, err := s.deps.Store.ListImportLists(r.Context())
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out := make([]apigen.ImportList, 0, len(rows))
	for _, l := range rows {
		out = append(out, importListDTO(l))
	}
	writeJSON(w, http.StatusOK, out)
}

func importListDTO(l sqlite.ImportList) apigen.ImportList {
	cfg := l.Config
	if cfg == nil {
		cfg = map[string]string{}
	}
	kind := apigen.MediaKind(l.Kind)
	return apigen.ImportList{
		Id: l.ID, Name: l.Name, Type: apigen.ImportListType(l.Type),
		Config: &cfg, Kind: &kind,
		RootFolderId: &l.RootFolderID, QualityProfileId: &l.QualityProfileID,
		Monitored: &l.Monitored, Enabled: &l.Enabled,
	}
}

// AddImportList implements POST /importlists.
func (s *Server) AddImportList(w http.ResponseWriter, r *http.Request) {
	var body apigen.AddImportListJSONRequestBody
	// Valid() comes from the spec's enum, so this cannot drift from
	// openapi.yaml the way a second hardcoded list would. Every sibling
	// create already called it; this one did not, so a list of a type no
	// syncer knows about stored happily, appeared in the UI, and silently
	// never synced — `importlist.syncOne` answers "unknown list type" into a
	// log nobody is reading.
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Name == "" || !body.Type.Valid() {
		writeError(w, http.StatusBadRequest, "name and a known type are required")
		return
	}
	l := sqlite.ImportList{
		Name: body.Name, Type: string(body.Type), Kind: "movie",
		Monitored: true, Enabled: true,
	}
	if body.Config != nil {
		l.Config = *body.Config
	}
	if body.Kind != nil {
		l.Kind = string(*body.Kind)
	}
	// Everything a list adds behaves like a manual add of that kind, so an
	// unspecified profile means what it means there: the kind's default.
	l.QualityProfileID = s.deps.Store.DefaultProfileID(r.Context(), domain.MediaKind(l.Kind))
	if body.RootFolderId != nil {
		l.RootFolderID = *body.RootFolderId
	}
	if body.QualityProfileId != nil {
		l.QualityProfileID = *body.QualityProfileId
	}
	if body.Monitored != nil {
		l.Monitored = *body.Monitored
	}
	if body.Enabled != nil {
		l.Enabled = *body.Enabled
	}
	id, err := s.deps.Store.AddImportList(r.Context(), l)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	l.ID = id
	writeJSON(w, http.StatusCreated, importListDTO(l))
}

// DeleteImportList implements DELETE /importlists/{id}.
func (s *Server) DeleteImportList(w http.ResponseWriter, r *http.Request, id int64) {
	if err := s.deps.Store.DeleteImportList(r.Context(), id); err != nil {
		s.acqErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// BulkEditLibrary implements POST /library/bulk (the mass editor).
func (s *Server) BulkEditLibrary(w http.ResponseWriter, r *http.Request) {
	var body apigen.BulkEditLibraryJSONRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Ids) == 0 {
		writeError(w, http.StatusBadRequest, "ids required")
		return
	}
	updated := 0
	// An item that refuses (an offloaded title cannot be monitored: 409
	// `offloaded`) is reported with its reason, never swallowed.
	failed := []map[string]any{}
	for _, id := range body.Ids {
		if _, err := s.deps.Library.UpdateItem(r.Context(), id, library.UpdateRequest{
			Monitored: body.Monitored, QualityProfileID: body.QualityProfileId,
		}); err == nil {
			updated++
		} else {
			code := "error"
			if errors.Is(err, library.ErrOffloaded) {
				code = "offloaded"
			}
			failed = append(failed, map[string]any{"id": id, "code": code, "reason": err.Error()})
		}
	}
	if s.deps.Acquisition != nil {
		s.deps.Acquisition.InvalidateWanted()
	}
	writeJSON(w, http.StatusOK, map[string]any{"updated": updated, "failed": failed})
}

// AutoSearchLibraryItem implements POST /library/{id}/autosearch: the
// Sonarr-style "search automatically" — best-pick, no candidate list.
//
// Synchronous, and it answers with what it did. It used to hand back a bare
// 202 and run the search in a goroutine, which meant the UI said the same
// hopeful sentence whether the search grabbed a remux, turned down everything
// it found, or never ran at all. Interactive search on the same item already
// blocks for the same fan-out against the same indexers, so there was never a
// latency argument for the 202 — only the assumption that there was nothing
// worth reporting.
//
// The one caller that still wants fire-and-forget is search-on-add
// (searchInBackground): nobody is waiting on that one, and its failure must
// not fail the edit that triggered it.
func (s *Server) AutoSearchLibraryItem(w http.ResponseWriter, r *http.Request, id int64) {
	if _, err := s.deps.Library.Get(r.Context(), id); err != nil {
		s.acqErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	// Somebody pressed the button and is waiting on the answer: charge the
	// interactive allowance, not the rationed automatic one.
	out, err := s.deps.Acquisition.AutoSearchItem(acquisition.WithManualSearch(ctx), id)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	targets := make([]apigen.AutoSearchTarget, 0, len(out.Targets))
	for _, t := range out.Targets {
		dto := apigen.AutoSearchTarget{
			WantableId: t.WantableID, Label: t.Label,
			Seen: t.Seen, Matched: t.Matched, Accepted: t.Accepted,
			Grabbed: optStr(t.Grabbed), Error: optStr(t.Error),
		}
		if t.Skipped != "" {
			skipped := apigen.AutoSearchTargetSkipped(t.Skipped)
			dto.Skipped = &skipped
		}
		if len(t.Incomplete) > 0 {
			incomplete := t.Incomplete
			dto.Incomplete = &incomplete
		}
		targets = append(targets, dto)
	}
	writeJSON(w, http.StatusOK, apigen.AutoSearchResult{
		Grabbed: out.Grabbed, Targets: targets,
	})
}

// ListTransfers implements GET /system/transfers — the data plane.
//
// Separate from /system/connections on purpose. That endpoint answers "can
// Monarr still talk to these applications"; this one answers "is anything
// actually moving". They were the same question once, and the result was a
// 20 GB import reported as a degraded download client while being visible
// nowhere else at all.
func (s *Server) ListTransfers(w http.ResponseWriter, r *http.Request) {
	if s.deps.Acquisition == nil {
		writeJSON(w, http.StatusOK, []apigen.Transfer{})
		return
	}
	live := s.deps.Acquisition.Transfers()
	out := make([]apigen.Transfer, 0, len(live))
	for _, t := range live {
		item := apigen.Transfer{
			DownloadId: t.DownloadID,
			Title:      t.Title,
			Stage:      apigen.TransferStage(t.Stage),
			StartedAt:  t.StartedAt,
			Outbound:   t.Outbound,
		}
		if t.Transfer != "" {
			v := t.Transfer
			item.Transfer = &v
		}
		if t.Peer != "" {
			v := t.Peer
			item.Peer = &v
		}
		if t.Detail != "" {
			v := t.Detail
			item.Detail = &v
		}
		// Absent, not zero: "we cannot measure this stage" and "nothing has
		// moved yet" look identical as a 0 and mean opposite things.
		if t.Total > 0 {
			total := t.Total
			item.Total = &total
			b := t.Bytes
			item.Bytes = &b
		}
		if t.BytesPerSecond > 0 {
			rate := t.BytesPerSecond
			item.BytesPerSecond = &rate
		}
		out = append(out, item)
	}
	writeJSON(w, http.StatusOK, out)
}

// queueRows reads the page the parameters describe. No parameters at all
// keeps the old behaviour exactly, so every existing consumer is untouched.
func (s *Server) queueRows(ctx context.Context, params apigen.ListQueueParams) ([]sqlite.Download, error) {
	search := ""
	if params.Q != nil {
		search = strings.TrimSpace(*params.Q)
	}
	if params.Filter == nil && search == "" && params.Limit == nil && params.Offset == nil {
		return s.deps.Acquisition.Queue(ctx)
	}
	limit, offset := 100, 0
	if params.Limit != nil && *params.Limit > 0 {
		limit = min(*params.Limit, 500)
	}
	if params.Offset != nil && *params.Offset > 0 {
		offset = *params.Offset
	}
	var filter sqlite.QueueFilter
	if params.Filter != nil {
		filter = sqlite.QueueFilter(*params.Filter)
	}
	return s.deps.Acquisition.QueuePage(ctx, filter, search, limit, offset)
}

// QueueSummary implements GET /queue/summary — the section counts, without
// the sections.
func (s *Server) QueueSummary(w http.ResponseWriter, r *http.Request) {
	counts, err := s.deps.Acquisition.QueueCounts(r.Context())
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out := apigen.QueueSummary{Counts: map[string]int{}}
	for state, n := range counts {
		out.Counts[state] = int(n)
		out.Total += int(n)
		if state != "imported" && state != "failed" {
			out.Active += int(n)
		}
	}
	days := s.deps.Acquisition.RetentionDays(r.Context())
	out.RetentionDays = &days
	writeJSON(w, http.StatusOK, out)
}

// ClearFinishedQueue implements DELETE /queue/finished.
func (s *Server) ClearFinishedQueue(w http.ResponseWriter, r *http.Request) {
	n, err := s.deps.Acquisition.ClearFinished(r.Context())
	if err != nil {
		s.acqErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, apigen.ClearedCount{Cleared: int(n)})
}

// ClearFailedQueue implements DELETE /queue/failed.
func (s *Server) ClearFailedQueue(w http.ResponseWriter, r *http.Request) {
	n, err := s.deps.Acquisition.ClearFailed(r.Context())
	if err != nil {
		s.acqErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, apigen.ClearedCount{Cleared: int(n)})
}

// ListHistory implements GET /history — the per-release timeline.
//
// Monarr has written these events since the beginning and shown them
// nowhere: `ListHistory` had no caller outside its own package. That is
// how five consecutive failed grabs of one movie in ten hours, and two
// grabs of the same NZB six minutes apart, looked like a quiet evening.
// The rows were always there; this is the part that hands them over.
func (s *Server) ListHistory(w http.ResponseWriter, r *http.Request, params apigen.ListHistoryParams) {
	limit, offset := 100, 0
	if params.Limit != nil && *params.Limit > 0 {
		limit = min(*params.Limit, 500)
	}
	if params.Offset != nil && *params.Offset > 0 {
		offset = *params.Offset
	}
	var item int64
	if params.MediaItemId != nil {
		item = *params.MediaItemId
	}
	rows, err := s.deps.Acquisition.HistoryPage(r.Context(), item, limit, offset)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out := make([]apigen.HistoryEvent, 0, len(rows))
	for _, e := range rows {
		ev := apigen.HistoryEvent{
			Ts: e.At, Type: e.Type,
			MediaItemId: e.MediaItemID, ReleaseTitle: e.ReleaseTitle,
		}
		// Recorded as JSON and handed over as JSON. A detail monarr could
		// not parse is still a detail worth reading.
		var data map[string]any
		if len(e.Data) > 0 && json.Unmarshal([]byte(e.Data), &data) == nil {
			ev.Data = &data
		}
		out = append(out, ev)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) ResumeQueueItem(w http.ResponseWriter, r *http.Request, id int64) {
	if err := s.deps.Acquisition.ResumeHeldDownload(r.Context(), id); err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// UpdateIndexerBudget changes a saved request cap without replacing credentials.
func (s *Server) UpdateIndexerBudget(w http.ResponseWriter, r *http.Request, id int64) {
	var in struct {
		DailyRequestCap *int `json:"dailyRequestCap"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.DailyRequestCap == nil || *in.DailyRequestCap < 0 {
		writeError(w, http.StatusBadRequest, "daily request cap must be zero or positive")
		return
	}
	cfg, err := s.deps.Store.GetIndexer(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusNotFound, "indexer not found")
		return
	}
	if err = s.deps.Store.SetDailyRequestCap(r.Context(), id, *in.DailyRequestCap); err != nil {
		s.acqErr(w, err)
		return
	}
	cfg.DailyRequestCap = *in.DailyRequestCap
	writeJSON(w, http.StatusOK, indexerDTO(cfg))
}

func (s *Server) ResolveQueueReservation(w http.ResponseWriter, r *http.Request, id int64) {
	var in struct {
		AcknowledgeDuplicateRisk bool `json:"acknowledgeDuplicateRisk"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || !in.AcknowledgeDuplicateRisk {
		writeError(w, http.StatusBadRequest, "acknowledge possible duplicate before releasing custody")
		return
	}
	if err := s.deps.Acquisition.ResolveReservation(r.Context(), id); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// fillPipelineV2 carries the reducer's view of a row (pipeline contract v2):
// the recorded terminal, whether it is provisional, the state's deadline, the
// hold, and every publication with its per-file outcomes.
func (s *Server) fillPipelineV2(item *apigen.QueueItem, d sqlite.Download, pubs []sqlite.Publication, publicationFiles map[int64][]sqlite.PublicationFile) {
	if d.RunnerOutcome != "" {
		outcome, reason := d.RunnerOutcome, d.RunnerOutcomeReason
		blames, provisional := d.RunnerBlamesRelease, d.Provisional
		item.RunnerOutcome, item.RunnerReason = &outcome, &reason
		item.BlamesRelease, item.Provisional = &blames, &provisional
		if d.RunnerFetchCause != "" {
			cause := d.RunnerFetchCause
			item.FetchCause = &cause
		}
	}
	if !d.DeadlineAt.IsZero() {
		deadline := d.DeadlineAt
		item.DeadlineAt = &deadline
	}
	if !d.StateEnteredAt.IsZero() {
		entered := d.StateEnteredAt
		item.StateEnteredAt = &entered
	}
	if d.State == "held" {
		reason := d.Error
		stale := !d.DeadlineAt.IsZero() && time.Now().After(d.DeadlineAt)
		item.HeldReason, item.Stale = &reason, &stale
	}
	if len(pubs) == 0 {
		return
	}
	list := make([]apigen.QueuePublication, 0, len(pubs))
	for _, p := range pubs {
		gen, source, errMsg := p.Generation, p.ManifestSource, p.Error
		qp := apigen.QueuePublication{Id: p.ID, Kind: p.Kind, State: p.State, Cohort: p.Cohort, Path: p.Path,
			Generation: &gen, ManifestSource: &source, Files: []apigen.QueuePublicationFile{}}
		if errMsg != "" {
			qp.Error = &errMsg
		}
		if !p.CleanupApprovedAt.IsZero() {
			approved := p.CleanupApprovedAt
			qp.CleanupApprovedAt = &approved
		}
		if !p.CleanupPausedAt.IsZero() {
			paused := p.CleanupPausedAt
			qp.CleanupPausedAt = &paused
		}
		if p.Held() {
			held, reason, since := true, p.Error, p.HeldSince
			qp.Held, qp.HeldReason = &held, &reason
			if !since.IsZero() {
				qp.HeldSince = &since
			}
		}
		if s.deps.Acquisition != nil {
			if state, why := s.deps.Acquisition.PublicationCleanupState(p.ID); state != "" {
				st := apigen.QueuePublicationCleanupState(state)
				qp.CleanupState, qp.CleanupReason = &st, &why
			}
		}
		for _, f := range publicationFiles[p.ID] {
			bytes, reason, lib, discard := f.Bytes, f.Reason, f.LibraryPath, f.DiscardReason
			qf := apigen.QueuePublicationFile{Path: f.Path, Outcome: f.Outcome, Bytes: &bytes}
			if reason != "" {
				qf.Reason = &reason
			}
			if lib != "" {
				qf.LibraryPath = &lib
			}
			if discard != "" {
				qf.DiscardReason = &discard
			}
			if !f.RemovedAt.IsZero() {
				removed := true
				qf.Removed = &removed
			}
			qp.Files = append(qp.Files, qf)
		}
		list = append(list, qp)
	}
	item.Publications = &list
}

// PlacePublicationFiles implements POST /queue/{id}/publications/{publicationId}/files/place.
func (s *Server) PlacePublicationFiles(w http.ResponseWriter, r *http.Request, id, publicationId int64) {
	var in apigen.PlacePublicationFilesJSONRequestBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil || len(in.Files) == 0 {
		writeError(w, http.StatusBadRequest, "files are required")
		return
	}
	req := acquisition.PlaceRequest{}
	if in.MediaItemId != nil {
		req.MediaItemID = *in.MediaItemId
	}
	if in.CopyId != nil {
		req.CopyID = *in.CopyId
	}
	for _, f := range in.Files {
		file := acquisition.PlaceFile{Path: f.Path, Season: -1}
		if f.Season != nil {
			file.Season = *f.Season
		}
		if f.Episodes != nil {
			file.Episodes = *f.Episodes
		}
		req.Files = append(req.Files, file)
	}
	if err := s.deps.Acquisition.PlacePublicationFiles(r.Context(), id, publicationId, req); err != nil {
		if errors.Is(err, acquisition.ErrInvalidResolution) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.acqErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// GetQueueItem implements GET /queue/{id}: one row in any state, so a page
// that started an import can follow it to the end.
func (s *Server) GetQueueItem(w http.ResponseWriter, r *http.Request, id int64) {
	dl, err := s.deps.Store.GetDownload(r.Context(), id)
	if err != nil {
		s.acqErr(w, err)
		return
	}
	out, err := s.queueItems(r.Context(), []sqlite.Download{dl})
	if err != nil {
		s.acqErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out[0])
}

// ResolvePublicationFile records a person's decision on one unresolved
// publication file.
func (s *Server) ResolvePublicationFile(w http.ResponseWriter, r *http.Request, id, publicationId int64) {
	var in apigen.ResolvePublicationFileJSONRequestBody
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Path == "" {
		writeError(w, http.StatusBadRequest, "path and action are required")
		return
	}
	if err := s.deps.Acquisition.ResolvePublicationFile(r.Context(), id, publicationId, in.Path, in.Action); err != nil {
		if errors.Is(err, acquisition.ErrInvalidResolution) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.acqErr(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
