package compat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/pjunod/monarr/internal/app/library"
	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/ports"
)

// mountSonarr adds the series-shaped surface Jellyseerr and Bazarr call.
func (p *Personality) mountSonarr(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v3/series", p.listSeries)
	mux.HandleFunc("GET /api/v3/series/{id}", p.getSeries)
	mux.HandleFunc("POST /api/v3/series", p.addSeries)
	mux.HandleFunc("GET /api/v3/series/lookup", p.lookupSeries)
	mux.HandleFunc("GET /api/v3/episode", p.listEpisodes)
	mux.HandleFunc("GET /api/v3/episodefile", p.listEpisodeFiles)
}

// seriesDTO renders one series in Sonarr v3 shape (the subset consumers read).
func (p *Personality) seriesDTO(item domain.MediaItem, roots []library.RootFolderInfo) map[string]any {
	epTotal, epHave := 0, 0
	seasons := make([]map[string]any, 0, len(item.Seasons))
	for _, s := range item.Seasons {
		have := 0
		for _, e := range s.Episodes {
			if e.HasFile {
				have++
			}
		}
		epTotal += len(s.Episodes)
		epHave += have
		seasons = append(seasons, map[string]any{
			"seasonNumber": s.Number,
			"monitored":    s.Monitored,
			"statistics": map[string]any{
				"episodeCount": len(s.Episodes), "episodeFileCount": have,
				"totalEpisodeCount": len(s.Episodes),
				"percentOfEpisodes": percent(have, len(s.Episodes)),
			},
		})
	}
	status := "continuing"
	if item.Ended {
		status = "ended"
	}
	return map[string]any{
		"id": item.ID, "title": item.Title, "sortTitle": item.SortTitle,
		"status": status, "ended": item.Ended, "overview": item.Overview,
		"seasons": seasons, "year": item.Year, "path": item.Path,
		"qualityProfileId": item.QualityProfileID, "languageProfileId": 1,
		"seasonFolder": true, "monitored": item.Monitored,
		"runtime": item.Runtime, "tvdbId": item.IDs.TVDB,
		"seriesType": "standard", "imdbId": item.IDs.IMDB,
		"titleSlug": slug(item.Title), "rootFolderPath": rootPathOf(item, roots),
		"genres": orEmpty(item.Genres), "tags": []any{},
		"added":      item.AddedAt.UTC().Format("2006-01-02T15:04:05Z"),
		"firstAired": item.ReleaseDate,
		"images":     images(item),
		"statistics": map[string]any{
			"seasonCount": len(seasons), "episodeFileCount": epHave,
			"episodeCount": epTotal, "totalEpisodeCount": epTotal,
			"sizeOnDisk": sizeOnDisk(item), "percentOfEpisodes": percent(epHave, epTotal),
		},
	}
}

func (p *Personality) listSeries(w http.ResponseWriter, r *http.Request) {
	items, err := p.deps.Library.List(r.Context(), domain.KindSeries)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	roots, _ := p.deps.Library.ListRootFolders(r.Context())
	out := make([]map[string]any, 0, len(items))
	for _, sum := range items {
		item, err := p.deps.Library.Get(r.Context(), sum.ID)
		if err != nil {
			continue
		}
		out = append(out, p.seriesDTO(item, roots))
	}
	writeJSON(w, http.StatusOK, out)
}

func (p *Personality) getSeries(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	item, err := p.deps.Library.Get(r.Context(), id)
	if err != nil || item.Kind != domain.KindSeries {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "series not found"})
		return
	}
	roots, _ := p.deps.Library.ListRootFolders(r.Context())
	writeJSON(w, http.StatusOK, p.seriesDTO(item, roots))
}

// lookupSeries shares native exact-ID parsing and provider routing.
func (p *Personality) lookupSeries(w http.ResponseWriter, r *http.Request) {
	term := strings.TrimSpace(r.URL.Query().Get("term"))

	results, err := p.deps.Library.Search(r.Context(), domain.KindSeries, term)
	if allowLegacyTVDBFallback(err) && p.deps.ResolveTVDB != nil {
		if tvdbStr, ok := strings.CutPrefix(strings.ToLower(term), "tvdb:"); ok {
			if tvdbID, parseErr := strconv.ParseInt(tvdbStr, 10, 64); parseErr == nil {
				if item, resolveErr := p.deps.ResolveTVDB(r.Context(), tvdbID); resolveErr == nil {
					results = []ports.SearchResult{{Kind: domain.KindSeries, TMDBID: item.IDs.TMDB, TVDBID: tvdbID, IMDBID: item.IDs.IMDB, Title: item.Title, Year: item.Year, Overview: item.Overview, PosterPath: item.PosterPath, Source: item.Source, HydrationSource: item.Source}}
					err = nil
				}
			}
		}
	}
	if err != nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	out := make([]map[string]any, 0, len(results))
	for _, res := range results {
		out = append(out, map[string]any{
			"title": res.Title, "year": res.Year, "overview": res.Overview,
			"titleSlug": slug(res.Title), "seasons": []any{},
			"remotePoster": res.PosterPath, "tmdbId": res.TMDBID,
			"tvdbId": res.TVDBID, "imdbId": res.IMDBID,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// addSeries accepts a Sonarr v3 add payload; the tvdbId is resolved to our
// TMDB-backed series.
func (p *Personality) addSeries(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TVDBID           int64  `json:"tvdbId"`
		Title            string `json:"title"`
		QualityProfileID int64  `json:"qualityProfileId"`
		RootFolderPath   string `json:"rootFolderPath"`
		Monitored        bool   `json:"monitored"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.TVDBID == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "tvdbId required"})
		return
	}
	results, err := p.deps.Library.ResolveExternal(r.Context(), domain.KindSeries, domain.ExternalRef{Provider: "tvdb", Value: strconv.FormatInt(body.TVDBID, 10)})
	if allowLegacyTVDBFallback(err) && p.deps.ResolveTVDB != nil {
		if item, resolveErr := p.deps.ResolveTVDB(r.Context(), body.TVDBID); resolveErr == nil {
			results = []ports.SearchResult{{Kind: domain.KindSeries, TMDBID: item.IDs.TMDB, TVDBID: body.TVDBID, IMDBID: item.IDs.IMDB, Source: item.Source, HydrationSource: item.Source}}
			err = nil
		}
	}
	if err != nil || len(results) != 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "tvdb resolution unavailable"})
		return
	}
	resolved := results[0]

	rootID, err := p.rootIDByPath(r, body.RootFolderPath)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, []map[string]string{{"errorMessage": err.Error()}})
		return
	}
	req := library.AddRequest{
		Kind: domain.KindSeries, TMDBID: resolved.TMDBID, TVDBID: resolved.TVDBID,
		IMDBID: resolved.IMDBID, HydrationSource: resolved.HydrationSource,
		QualityProfileID: body.QualityProfileID, Monitored: body.Monitored,
		RootFolderID: rootID,
	}
	item, err := p.deps.Library.Add(r.Context(), req)
	if err != nil {
		status := http.StatusBadRequest
		if err == library.ErrAlreadyExists {
			status = http.StatusConflict
		}
		writeJSON(w, status, []map[string]string{{"errorMessage": err.Error()}})
		return
	}
	roots, _ := p.deps.Library.ListRootFolders(r.Context())
	writeJSON(w, http.StatusCreated, p.seriesDTO(item, roots))
}

func allowLegacyTVDBFallback(err error) bool {
	if errors.Is(err, ports.ErrProviderNotConfigured) {
		return true
	}
	var remote *ports.RemoteError
	return errors.As(err, &remote) && (remote.Category == ports.RemoteUnsupportedQuery || remote.Category == ports.RemoteUnsupportedHydration)
}

// errRootKindMismatch is returned when a client posts a rootFolderPath whose
// root holds a different kind. Filtering the list is the affordance; refusing
// the write is the guarantee — a client that remembered an old path, or was
// configured before ADR 0009 existed, would otherwise still file a movie
// under the series tree with no error at any layer.
var errRootKindMismatch = errors.New("root folder holds a different media kind")

// rootIDByPath resolves a client-supplied rootFolderPath. An unknown path
// still resolves to 0 (no root assigned), which is the pre-existing
// behaviour; a path belonging to a root of the wrong kind is an error rather
// than a quiet zero, because silently dropping the destination is how media
// ends up somewhere nobody chose.
func (p *Personality) rootIDByPath(r *http.Request, path string) (int64, error) {
	if path == "" {
		return 0, nil
	}
	roots, err := p.deps.Library.ListRootFolders(r.Context())
	if err != nil {
		return 0, nil //nolint:nilerr // unreadable roots are not the client's fault
	}
	clean := strings.TrimRight(path, "/")
	for _, rf := range roots {
		if strings.TrimRight(rf.Path, "/") != clean {
			continue
		}
		if !rf.Kind.Accepts(p.kind()) {
			return 0, fmt.Errorf("%w: %s holds %s, not %s",
				errRootKindMismatch, rf.Path, rf.Kind, p.kind())
		}
		return rf.ID, nil
	}
	return 0, nil
}

// listEpisodes serves ?seriesId= for Bazarr and Jellyseerr season views.
func (p *Personality) listEpisodes(w http.ResponseWriter, r *http.Request) {
	seriesID, _ := strconv.ParseInt(r.URL.Query().Get("seriesid"), 10, 64)
	if seriesID == 0 {
		seriesID, _ = strconv.ParseInt(r.URL.Query().Get("seriesId"), 10, 64)
	}
	item, err := p.deps.Library.Get(r.Context(), seriesID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "series not found"})
		return
	}
	fileFor := episodeFileIndex(item)
	monitored, err := p.episodeMonitored(r.Context(), item)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "episode monitoring unavailable"})
		return
	}
	out := []map[string]any{}
	for _, s := range item.Seasons {
		for _, e := range s.Episodes {
			out = append(out, map[string]any{
				"id": e.ID, "seriesId": item.ID, "seasonNumber": e.SeasonNumber,
				"episodeNumber": e.EpisodeNumber, "title": e.Title,
				"airDate": e.AirDate, "hasFile": e.HasFile, "monitored": monitored(e),
				"episodeFileId":         fileFor[e.ID],
				"absoluteEpisodeNumber": e.AbsoluteNum,
			})
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// episodeMonitored answers each episode's monitored flag. A show in the
// binge monitor mode reports exactly the episodes its open plan admitted
// (ADR 0033 §8): its checkboxes play no part, and an episode the plan has not
// admitted, or has retired, is unmonitored.
func (p *Personality) episodeMonitored(ctx context.Context, item domain.MediaItem) (func(domain.Episode) bool, error) {
	if !item.BingeMode() {
		return func(e domain.Episode) bool { return e.Monitored }, nil
	}
	admitted, err := p.deps.Store.BingeAdmittedEpisodes(ctx, item.ID)
	if err != nil {
		return nil, err
	}
	return func(e domain.Episode) bool { return admitted[e.ID] }, nil
}

// listEpisodeFiles serves ?seriesId= for Bazarr's file discovery.
func (p *Personality) listEpisodeFiles(w http.ResponseWriter, r *http.Request) {
	seriesID, _ := strconv.ParseInt(r.URL.Query().Get("seriesid"), 10, 64)
	if seriesID == 0 {
		seriesID, _ = strconv.ParseInt(r.URL.Query().Get("seriesId"), 10, 64)
	}
	item, err := p.deps.Library.Get(r.Context(), seriesID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "series not found"})
		return
	}
	quals, _ := p.deps.Store.FileQualities(r.Context(), item.ID)
	out := []map[string]any{}
	for _, f := range item.Files {
		qname := "Unknown"
		if q, ok := quals[f.ID]; ok {
			qname = q.Display()
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(f.Path, item.Path), "/")
		out = append(out, map[string]any{
			"id": f.ID, "seriesId": item.ID, "relativePath": rel, "path": f.Path,
			"size": f.Size, "quality": map[string]any{"quality": map[string]any{"name": qname}},
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// episodeFileIndex maps episode id → covering file id (0 when none).
func episodeFileIndex(item domain.MediaItem) map[int64]int64 {
	out := map[int64]int64{}
	for _, f := range item.Files {
		for _, epID := range f.EpisodeIDs {
			out[epID] = f.ID
		}
	}
	return out
}

func percent(have, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(have) / float64(total) * 100
}

func sizeOnDisk(item domain.MediaItem) int64 {
	var total int64
	for _, f := range item.Files {
		total += f.Size
	}
	return total
}

func orEmpty(ss []string) []string {
	if ss == nil {
		return []string{}
	}
	return ss
}

func images(item domain.MediaItem) []map[string]any {
	out := []map[string]any{}
	if item.PosterPath != "" {
		u := item.PosterPath
		if !strings.HasPrefix(u, "http") {
			u = "https://image.tmdb.org/t/p/w342" + u
		}
		out = append(out, map[string]any{"coverType": "poster", "remoteUrl": u, "url": u})
	}
	return out
}
