package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/matcher"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/quality"
	sqlitegen "github.com/pjunod/monarr/internal/infra/sqlite/gen"
)

// ErrNotFound is returned when a requested row does not exist.
var ErrNotFound = errors.New("not found")

// ErrDuplicate is returned when a unique constraint rejects an insert
// (e.g. the same TMDB id added twice, or a root folder path re-added).
var ErrDuplicate = errors.New("already exists")

// ErrIdentityConflict means known IDs name different rows or contradict a
// stored value. It is inspectable and must never be collapsed to duplicate.
var ErrIdentityConflict = errors.New("identity conflict")

func wrapNotFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func isConstraint(err error) bool {
	// modernc/sqlite constraint errors carry the SQLITE_CONSTRAINT text.
	return err != nil && strings.Contains(err.Error(), "constraint failed")
}

// ---- mapping ----

func itemToDomain(r sqlitegen.MediaItem) domain.MediaItem {
	var genres []string
	_ = json.Unmarshal([]byte(r.Genres), &genres)
	var ratings []domain.Rating
	_ = json.Unmarshal([]byte(r.Ratings), &ratings)
	item := domain.MediaItem{
		ID:        r.ID,
		Kind:      domain.MediaKind(r.Kind),
		Title:     r.Title,
		SortTitle: r.SortTitle,
		Year:      int(r.Year),
		Author:    r.Author,
		BookType:  quality.BookType(r.BookType),
		DiscEL:    r.DiscEl,
		IDs: domain.ExternalIDs{
			TMDB: r.TmdbID, IMDB: r.ImdbID, TVDB: r.TvdbID,
			ISBN13: r.Isbn13, OLID: r.Olid, ASIN: r.Asin,
		},
		Overview:         r.Overview,
		PosterPath:       r.PosterPath,
		BackdropPath:     r.BackdropPath,
		Genres:           genres,
		Status:           r.Status,
		ReleaseDate:      r.ReleaseDate,
		Runtime:          int(r.Runtime),
		Rating:           r.Rating,
		RatingVotes:      int(r.RatingVotes),
		Ratings:          ratings,
		RatingsFetchedAt: r.RatingsFetchedAt,
		AirsTime:         r.AirsTime,
		AirsTimezone:     r.AirsTimezone,
		Network:          r.Network,
		Source:           r.Source,
		Monitored:        r.Monitored != 0,
		OffloadedAt:      r.OffloadedAt,
		Monitor:          r.Monitor,
		MonitorSince:     r.MonitorSince,
		MonitorSeason:    int(r.MonitorSeason),
		QualityProfileID: r.QualityProfileID,
		Path:             r.Path,
		Ended:            r.Ended != 0,
		AddedAt:          time.UnixMilli(r.AddedAt),
		UpdatedAt:        time.UnixMilli(r.UpdatedAt),
	}
	if r.DownloadPriority.Valid {
		priority := int(r.DownloadPriority.Int64)
		item.DownloadPriority = priority
		item.DownloadPriorityOverride = &priority
	}
	if r.RootFolderID.Valid {
		item.RootFolderID = r.RootFolderID.Int64
	}
	return item
}

func insertParams(m domain.MediaItem, now time.Time) sqlitegen.InsertMediaItemParams {
	genres, _ := json.Marshal(m.Genres)
	if m.Genres == nil {
		genres = []byte("[]")
	}
	ratings := marshalRatings(m.Ratings)
	profileID := m.QualityProfileID
	if profileID == 0 {
		profileID = 1
	}
	p := sqlitegen.InsertMediaItemParams{
		Source:           m.Source,
		Kind:             string(m.Kind),
		Title:            m.Title,
		SortTitle:        m.SortTitle,
		Year:             int64(m.Year),
		Author:           m.Author,
		BookType:         string(m.BookType),
		QualityProfileID: profileID,
		DownloadPriority: nullableInt(m.DownloadPriorityOverride),
		TmdbID:           m.IDs.TMDB,
		ImdbID:           m.IDs.IMDB,
		TvdbID:           m.IDs.TVDB,
		Isbn13:           m.IDs.ISBN13,
		Olid:             m.IDs.OLID,
		Asin:             m.IDs.ASIN,
		Overview:         m.Overview,
		PosterPath:       m.PosterPath,
		BackdropPath:     m.BackdropPath,
		Genres:           string(genres),
		Status:           m.Status,
		ReleaseDate:      m.ReleaseDate,
		Runtime:          int64(m.Runtime),
		Rating:           m.Rating,
		RatingVotes:      int64(m.RatingVotes),
		Ratings:          ratings,
		RatingsFetchedAt: m.RatingsFetchedAt,
		AirsTime:         m.AirsTime,
		AirsTimezone:     m.AirsTimezone,
		Network:          m.Network,
		Monitored:        boolInt(m.Monitored),
		Monitor:          monitorDefault(m.Monitor),
		MonitorSince:     m.MonitorSince,
		MonitorSeason:    int64(m.MonitorSeason),
		Path:             m.Path,
		Ended:            boolInt(m.Ended),
		AddedAt:          now.UnixMilli(),
		UpdatedAt:        now.UnixMilli(),
	}
	if m.RootFolderID != 0 {
		p.RootFolderID = sql.NullInt64{Int64: m.RootFolderID, Valid: true}
	}
	return p
}

func monitorDefault(v string) string {
	if v == "" {
		return "all"
	}
	return v
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func nullableInt(value *int) sql.NullInt64 {
	if value == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*value), Valid: true}
}

func marshalRatings(rs []domain.Rating) string {
	if rs == nil {
		return "[]"
	}
	b, _ := json.Marshal(rs)
	return string(b)
}

// ---- media items ----

// CreateMediaItem inserts the aggregate root and, for series, its seasons
// and episodes, in one transaction. Returns the new id, or ErrDuplicate if
// the item already exists under a stable external identity.
func (d *DB) CreateMediaItem(ctx context.Context, m domain.MediaItem) (int64, error) {
	if (m.Kind == domain.KindMovie || m.Kind == domain.KindSeries) && m.Source == "" {
		switch {
		case m.IDs.TMDB != 0:
			m.Source = "tmdb"
		case m.IDs.TVDB != 0:
			m.Source = "tvmaze"
		default:
			// Imported/manual and legacy callers can have no provider identity.
			// Persist that fact explicitly instead of inventing a provider.
			m.Source = "manual"
		}
	}
	// Callers predating ADR 0018 (notably adoption and compatibility tests)
	// do not know about the explicit edition field. Resolve it once at the
	// persistence boundary so every stored book has a stable medium; after the
	// row exists, profile changes never rewrite this value.
	if m.Kind == domain.KindBook && !quality.ValidBookType(m.BookType) {
		if p, err := d.GetProfile(ctx, m.QualityProfileID); err == nil {
			m.BookType = quality.BookTypeForSource(p.Target.Source)
		}
		if !quality.ValidBookType(m.BookType) {
			m.BookType = quality.BookTypeEbook
		}
	}
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	id, err := d.createMediaItemTx(ctx, tx, m)
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

// createMediaItemTx is shared by ordinary Add and atomic household approval.
func (d *DB) createMediaItemTx(ctx context.Context, tx *sql.Tx, m domain.MediaItem) (int64, error) {
	q := d.Write.WithTx(tx)
	// Check every supplied identity inside the writer transaction. Search and
	// add may be minutes apart, and different IDs resolving to different rows
	// are a conflict rather than an arbitrary duplicate.
	if collisionErr := checkCreateIdentity(ctx, q, m); collisionErr != nil {
		return 0, collisionErr
	}

	id, err := q.InsertMediaItem(ctx, insertParams(m, time.Now()))
	if err != nil {
		if isPathConstraint(err) {
			return 0, ErrFolderTaken
		}
		if isConstraint(err) {
			return 0, ErrDuplicate
		}
		return 0, err
	}
	for _, s := range m.Seasons {
		if _, err := q.InsertSeason(ctx, sqlitegen.InsertSeasonParams{
			MediaItemID: id, Number: int64(s.Number), Monitored: boolInt(s.Monitored),
		}); err != nil {
			return 0, err
		}
		for _, e := range s.Episodes {
			if _, err := q.InsertEpisode(ctx, sqlitegen.InsertEpisodeParams{
				MediaItemID:   id,
				SeasonNumber:  int64(e.SeasonNumber),
				EpisodeNumber: int64(e.EpisodeNumber),
				AbsoluteNum:   int64(e.AbsoluteNum),
				Title:         e.Title,
				AirDate:       e.AirDate,
				Monitored:     boolInt(e.Monitored),
				Runtime:       int64(e.Runtime),
			}); err != nil {
				return 0, err
			}
		}
	}
	if err := insertInitialIdentity(ctx, q, id, m); err != nil {
		return 0, err
	}
	if _, err := q.BumpIdentityRevision(ctx); err != nil {
		return 0, err
	}
	return id, nil
}

func checkCreateIdentity(ctx context.Context, q *sqlitegen.Queries, item domain.MediaItem) error {
	claimed := map[int64]sqlitegen.MediaItem{}
	add := func(rows []sqlitegen.MediaItem) {
		for _, row := range rows {
			claimed[row.ID] = row
		}
	}
	if item.IDs.TMDB != 0 {
		rows, err := q.FindMediaItemsByKindTmdb(ctx, sqlitegen.FindMediaItemsByKindTmdbParams{Kind: string(item.Kind), TmdbID: item.IDs.TMDB})
		if err != nil {
			return err
		}
		add(rows)
	}
	if item.IDs.TVDB != 0 {
		rows, err := q.FindMediaItemsByKindTvdb(ctx, sqlitegen.FindMediaItemsByKindTvdbParams{Kind: string(item.Kind), TvdbID: item.IDs.TVDB})
		if err != nil {
			return err
		}
		add(rows)
	}
	if item.IDs.IMDB != "" {
		rows, err := q.FindMediaItemsByKindImdb(ctx, sqlitegen.FindMediaItemsByKindImdbParams{Kind: string(item.Kind), ImdbID: strings.ToLower(item.IDs.IMDB)})
		if err != nil {
			return err
		}
		add(rows)
	}
	if len(claimed) > 1 {
		return ErrIdentityConflict
	}
	for _, row := range claimed {
		if item.IDs.TMDB != 0 && row.TmdbID != 0 && item.IDs.TMDB != row.TmdbID || item.IDs.TVDB != 0 && row.TvdbID != 0 && item.IDs.TVDB != row.TvdbID || item.IDs.IMDB != "" && row.ImdbID != "" && !strings.EqualFold(item.IDs.IMDB, row.ImdbID) {
			return ErrIdentityConflict
		}
		return ErrDuplicate
	}
	return nil
}

// GetMediaItemFull loads an item with seasons, episodes, files, and links.
func (d *DB) GetMediaItemFull(ctx context.Context, id int64) (domain.MediaItem, error) {
	row, err := d.Read.GetMediaItem(ctx, id)
	if err != nil {
		return domain.MediaItem{}, wrapNotFound(err)
	}
	item := itemToDomain(row)
	if err := d.loadItemIdentity(ctx, &item); err != nil {
		return domain.MediaItem{}, err
	}
	if item.DownloadPriorityOverride == nil {
		profile, err := d.GetProfile(ctx, item.QualityProfileID)
		if err != nil {
			return domain.MediaItem{}, err
		}
		item.DownloadPriority = profile.DownloadPriority
	}

	if item.Kind == domain.KindSeries {
		seasons, err := d.Read.ListSeasons(ctx, id)
		if err != nil {
			return domain.MediaItem{}, err
		}
		episodes, err := d.Read.ListEpisodes(ctx, id)
		if err != nil {
			return domain.MediaItem{}, err
		}
		links, err := d.Read.ListFileEpisodeLinksForItem(ctx, sql.NullInt64{Int64: id, Valid: true})
		if err != nil {
			return domain.MediaItem{}, err
		}
		hasFile := map[int64]bool{}
		for _, l := range links {
			hasFile[l.EpisodeID] = true
		}
		bySeason := map[int64][]domain.Episode{}
		for _, e := range episodes {
			bySeason[e.SeasonNumber] = append(bySeason[e.SeasonNumber], domain.Episode{
				ID:            e.ID,
				SeasonNumber:  int(e.SeasonNumber),
				EpisodeNumber: int(e.EpisodeNumber),
				AbsoluteNum:   int(e.AbsoluteNum),
				Runtime:       int(e.Runtime),
				Title:         e.Title,
				AirDate:       e.AirDate,
				Monitored:     e.Monitored != 0,
				OffloadedAt:   e.OffloadedAt,
				HasFile:       hasFile[e.ID],
			})
		}
		for _, s := range seasons {
			item.Seasons = append(item.Seasons, domain.Season{
				ID:          s.ID,
				Number:      int(s.Number),
				Monitored:   s.Monitored != 0,
				OffloadedAt: s.OffloadedAt,
				Episodes:    bySeason[s.Number],
			})
		}
		sort.Slice(item.Seasons, func(i, j int) bool { return item.Seasons[i].Number < item.Seasons[j].Number })
	}

	files, err := d.ListFilesForItem(ctx, id)
	if err != nil {
		return domain.MediaItem{}, err
	}
	item.Files = files
	copies, err := d.ListMediaCopies(ctx, id)
	if err != nil {
		return domain.MediaItem{}, err
	}
	item.Copies = copies
	return item, nil
}

// ---- media copies (multi-quality targets) ----

func copyFromRow(r sqlitegen.MediaCopy) domain.MediaCopy {
	c := domain.MediaCopy{
		ID: r.ID, MediaItemID: r.MediaItemID, Name: r.Name,
		BookType:         quality.BookType(r.BookType),
		QualityProfileID: r.QualityProfileID, Path: r.Path,
		Monitored: r.Monitored != 0, AddedAt: time.UnixMilli(r.AddedAt),
	}
	if r.RootFolderID.Valid {
		c.RootFolderID = r.RootFolderID.Int64
	}
	return c
}

// AddMediaCopy stores an additional quality target for an item.
func (d *DB) AddMediaCopy(ctx context.Context, c domain.MediaCopy) (int64, error) {
	p := sqlitegen.InsertMediaCopyParams{
		MediaItemID: c.MediaItemID, Name: c.Name,
		BookType:         string(c.BookType),
		QualityProfileID: c.QualityProfileID, Path: c.Path,
		Monitored: boolInt(c.Monitored), AddedAt: time.Now().UnixMilli(),
	}
	if c.RootFolderID != 0 {
		p.RootFolderID = sql.NullInt64{Int64: c.RootFolderID, Valid: true}
	}
	return d.Write.InsertMediaCopy(ctx, p)
}

// ListMediaCopies returns an item's copies.
func (d *DB) ListMediaCopies(ctx context.Context, itemID int64) ([]domain.MediaCopy, error) {
	rows, err := d.Read.ListMediaCopies(ctx, itemID)
	if err != nil {
		return nil, err
	}
	out := make([]domain.MediaCopy, 0, len(rows))
	for _, r := range rows {
		out = append(out, copyFromRow(r))
	}
	return out, nil
}

// GetMediaCopy returns one copy of one item, or ErrNotFound.
func (d *DB) GetMediaCopy(ctx context.Context, itemID, copyID int64) (domain.MediaCopy, error) {
	r, err := d.Read.GetMediaCopy(ctx, sqlitegen.GetMediaCopyParams{ID: copyID, MediaItemID: itemID})
	if err != nil {
		return domain.MediaCopy{}, wrapNotFound(err)
	}
	return copyFromRow(r), nil
}

// UpdateMediaCopy stores name/profile/monitored edits for a copy.
func (d *DB) UpdateMediaCopy(ctx context.Context, c domain.MediaCopy) error {
	n, err := d.Write.UpdateMediaCopy(ctx, sqlitegen.UpdateMediaCopyParams{
		Name: c.Name, BookType: string(c.BookType), QualityProfileID: c.QualityProfileID,
		Monitored: boolInt(c.Monitored), ID: c.ID, MediaItemID: c.MediaItemID,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteMediaCopy removes a copy and its file RECORDS; disk is untouched.
func (d *DB) DeleteMediaCopy(ctx context.Context, itemID, copyID int64) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := d.Write.WithTx(tx)
	if err := q.DeleteMediaFilesForCopy(ctx, sql.NullInt64{Int64: copyID, Valid: true}); err != nil {
		return err
	}
	n, err := q.DeleteMediaCopy(ctx, sqlitegen.DeleteMediaCopyParams{ID: copyID, MediaItemID: itemID})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// GetMediaItemByKindTmdb returns the item id for (kind, tmdb) or ErrNotFound.
func (d *DB) GetMediaItemByKindTmdb(ctx context.Context, kind domain.MediaKind, tmdbID int64) (int64, error) {
	row, err := d.Read.GetMediaItemByKindTmdb(ctx, sqlitegen.GetMediaItemByKindTmdbParams{
		Kind: string(kind), TmdbID: tmdbID,
	})
	if err != nil {
		return 0, wrapNotFound(err)
	}
	return row.ID, nil
}

// GetMediaItemByKindTvdb returns the item id for (kind, tvdb) or ErrNotFound.
//
// A zero tvdb_id means "not known", not a real id, so it never matches —
// without that guard every series TMDB has no TVDB id for would collapse
// onto whichever one was added first (ADR 0011 §4).
func (d *DB) GetMediaItemByKindTvdb(ctx context.Context, kind domain.MediaKind, tvdbID int64) (int64, error) {
	if tvdbID == 0 {
		return 0, ErrNotFound
	}
	row, err := d.Read.GetMediaItemByKindTvdb(ctx, sqlitegen.GetMediaItemByKindTvdbParams{
		Kind: string(kind), TvdbID: tvdbID,
	})
	if err != nil {
		return 0, wrapNotFound(err)
	}
	return row.ID, nil
}

// GetMediaItemByKindOlid returns the item id for (kind, olid) or ErrNotFound.
func (d *DB) GetMediaItemByKindOlid(ctx context.Context, kind domain.MediaKind, olid string) (int64, error) {
	row, err := d.Read.GetMediaItemByKindOlid(ctx, sqlitegen.GetMediaItemByKindOlidParams{
		Kind: string(kind), Olid: olid,
	})
	if err != nil {
		return 0, wrapNotFound(err)
	}
	return row.ID, nil
}

// TmdbIDsByKind returns the set of TMDB ids already in the library for a
// kind — the cheap answer to "is this one already added", for a browse row
// that needs to ask about thirty titles at once (ADR 0015).
func (d *DB) TmdbIDsByKind(ctx context.Context, kind domain.MediaKind) (map[int64]struct{}, error) {
	rows, err := d.Read.TmdbIDsByKind(ctx, string(kind))
	if err != nil {
		return nil, err
	}
	out := make(map[int64]struct{}, len(rows))
	for _, id := range rows {
		out[id] = struct{}{}
	}
	return out, nil
}

// ListMediaItems returns summaries (no children), optionally filtered by
// kind, with completeness stats hydrated (EpisodeCount / EpisodeFileCount /
// FileCount).
func (d *DB) ListMediaItems(ctx context.Context, kind domain.MediaKind) ([]domain.MediaItem, error) {
	var rows []sqlitegen.MediaItem
	var err error
	if kind == "" {
		rows, err = d.Read.ListMediaItems(ctx)
	} else {
		rows, err = d.Read.ListMediaItemsByKind(ctx, string(kind))
	}
	if err != nil {
		return nil, err
	}
	stats, err := d.Read.ListMediaItemStats(ctx, time.Now().Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]sqlitegen.ListMediaItemStatsRow, len(stats))
	for _, s := range stats {
		byID[s.ID] = s
	}
	copyRows, err := d.Read.ListAllMediaCopies(ctx)
	if err != nil {
		return nil, err
	}
	copiesByItem := make(map[int64][]domain.MediaCopy)
	for _, row := range copyRows {
		copy := copyFromRow(row)
		copiesByItem[copy.MediaItemID] = append(copiesByItem[copy.MediaItemID], copy)
	}
	files, err := d.ListAllFiles(ctx)
	if err != nil {
		return nil, err
	}
	filesByItem := make(map[int64][]domain.MediaFile)
	for _, file := range files {
		if file.MediaItemID != 0 {
			filesByItem[file.MediaItemID] = append(filesByItem[file.MediaItemID], file)
		}
	}
	out := make([]domain.MediaItem, 0, len(rows))
	for _, r := range rows {
		item := itemToDomain(r)
		item.Copies = copiesByItem[item.ID]
		item.Files = filesByItem[item.ID]
		if s, ok := byID[r.ID]; ok {
			item.EpisodeCount = int(s.AiredEpisodes)
			item.EpisodeFileCount = int(s.HaveEpisodes)
			item.FileCount = int(s.Files)
			item.OffloadedEpisodes = int(s.OffloadedEpisodes)
			item.OffloadedSeasons = int(s.OffloadedSeasons)
			item.Quality, item.QualityVerified, item.Audio, item.HDR = weakestRecorded(textOf(s.Qualities))
		}
		out = append(out, item)
	}
	if err := d.loadAllIdentity(ctx, out); err != nil {
		return nil, err
	}
	return out, nil
}

// textOf reads a column sqlc typed as interface{} (which COALESCE makes it
// do). The driver hands TEXT back as []byte here, not string — asserting
// only for string compiles, runs, and silently reports every item as having
// no quality at all.
func textOf(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []byte:
		return string(t)
	default:
		return ""
	}
}

// weakestRecorded picks the lowest-ranked quality from the joined list the
// stats query returns, and reports whether THAT file's source is verified.
//
// The weakest, not the best: it is the one that decides whether the item is
// still being hunted. A series with nine 1080p episodes and one 720p has not
// finished at 1080p, and a grid that says otherwise is the reason someone has
// to open every item to find out.
//
// Each entry is "quality~provenance~confidence~languages". Older rows written
// before ADR 0013 carry no provenance and read as unverified, which is the
// safe direction: unverified only ever makes monarr stop hunting, never start.
//
// The languages field (ADR 0022) is the declared language of every audio
// track, '+'-joined, with an untagged track as "und". The audio result is
// the weakest link across files, the same rule SeasonWantable uses: known
// only when every file is known, carrying only the languages every file
// carries. Unknown never starts a hunt, so the safe direction holds here too.
//
// The HDR field (ADR 0031) is media_files.hdr_tier. An item has one HDR tier
// only when every file measured the same one, the SeasonWantable rule;
// anything mixed or unmeasured is unknown, which never starts a hunt.
func weakestRecorded(joined string) (quality.Quality, bool, quality.Audio, hdr.Tier) {
	var fold WeakestLink
	for _, raw := range strings.Split(joined, ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		parts := strings.Split(raw, "~")
		v := false
		if len(parts) >= 3 {
			v = mediainfo.Provenance(parts[1]).Verified(mediainfo.Confidence(parts[2]))
		}
		fileAudio := quality.Audio{}
		if len(parts) >= 4 {
			fileAudio = audioFromColumn(parts[3])
		}
		fileTier := hdr.TierUnknown
		if len(parts) >= 5 {
			fileTier = hdr.Tier(parts[4])
		}
		fold.Add(quality.FromString(parts[0]), v, fileAudio, fileTier)
	}
	return fold.Result()
}

// WeakestLink folds the primary copy's files into the item's grade: the
// lowest-ranked quality (and whether its source is verified), the audio
// languages every file carries (known only when every file's are), and one
// HDR tier only when every file measured the same one. It is the single rule
// behind both the library list (weakestRecorded, from the SQL rollup) and one
// item's detail (library.Service.gradeOne, from its file records), so the
// grid and the item page cannot disagree about whether an item is done.
// Unknown on any axis never starts a hunt.
type WeakestLink struct {
	worst              quality.Quality
	verified, have     bool
	audioUnknown       bool
	common             map[string]bool
	tier               hdr.Tier
	tierSet, tierMixed bool
}

// Add folds one file in.
func (w *WeakestLink) Add(q quality.Quality, verified bool, audio quality.Audio, tier hdr.Tier) {
	if !w.have || quality.Rank(q) < quality.Rank(w.worst) {
		w.worst, w.verified, w.have = q, verified, true
	}
	if tier == hdr.TierUnknown || (w.tierSet && tier != w.tier) {
		w.tierMixed = true
	}
	w.tier, w.tierSet = tier, true
	if !audio.Known {
		w.audioUnknown = true
		return
	}
	fileHas := map[string]bool{}
	for _, l := range audio.Languages {
		fileHas[l] = true
	}
	if w.common == nil {
		w.common = fileHas
		return
	}
	for l := range w.common {
		if !fileHas[l] {
			delete(w.common, l)
		}
	}
}

// Result is the grade: quality, source verified, audio, HDR tier. Quality is
// the zero value when no file was added.
func (w WeakestLink) Result() (quality.Quality, bool, quality.Audio, hdr.Tier) {
	tier := w.tier
	if w.tierMixed {
		tier = hdr.TierUnknown
	}
	if !w.have || w.audioUnknown {
		return w.worst, w.verified, quality.Audio{}, tier
	}
	audio := quality.Audio{Known: true}
	for l := range w.common {
		audio.Languages = append(audio.Languages, l)
	}
	sort.Strings(audio.Languages)
	return w.worst, w.verified, audio, tier
}

// SetSeasonMonitored flips one season's monitored flag and cascades it to
// the season's episodes (an unmonitored season wants none of them).
// ErrNotFound when the item has no such season.
func (d *DB) SetSeasonMonitored(ctx context.Context, itemID int64, season int, monitored bool) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := d.Write.WithTx(tx)
	n, err := q.SetSeasonMonitored(ctx, sqlitegen.SetSeasonMonitoredParams{
		Monitored: boolInt(monitored), MediaItemID: itemID, Number: int64(season),
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	if err := q.SetSeasonEpisodesMonitored(ctx, sqlitegen.SetSeasonEpisodesMonitoredParams{
		Monitored: boolInt(monitored), MediaItemID: itemID, SeasonNumber: int64(season),
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// SetEpisodeMonitored flips one episode's monitored flag. ErrNotFound when
// the episode doesn't exist or belongs to another item.
func (d *DB) SetEpisodeMonitored(ctx context.Context, itemID, episodeID int64, monitored bool) error {
	n, err := d.Write.SetEpisodeMonitored(ctx, sqlitegen.SetEpisodeMonitoredParams{
		Monitored: boolInt(monitored), ID: episodeID, MediaItemID: itemID,
	})
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateMediaItemPlacement stores a per-item edit: monitoring, quality
// profile, root folder, and folder path. Disk is never touched.
func (d *DB) UpdateMediaItemPlacement(ctx context.Context, m domain.MediaItem) error {
	return d.UpdateMediaItemSettings(ctx, m, false)
}

// UpdateMediaItemSettings saves placement and, when explicitly requested,
// monitoring policy and child flags in the same transaction.
func (d *DB) UpdateMediaItemSettings(ctx context.Context, m domain.MediaItem, applyMonitoring bool) error {
	p := sqlitegen.UpdateMediaItemPlacementParams{
		Monitored:        boolInt(m.Monitored),
		Monitor:          monitorDefault(m.Monitor),
		MonitorSince:     m.MonitorSince,
		MonitorSeason:    int64(m.MonitorSeason),
		QualityProfileID: m.QualityProfileID,
		DownloadPriority: nullableInt(m.DownloadPriorityOverride),
		Path:             m.Path,
		UpdatedAt:        time.Now().UnixMilli(),
		ID:               m.ID,
	}
	if m.RootFolderID != 0 {
		p.RootFolderID = sql.NullInt64{Int64: m.RootFolderID, Valid: true}
	}
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := d.Write.WithTx(tx)
	if err := q.UpdateMediaItemPlacement(ctx, p); err != nil {
		if isPathConstraint(err) {
			return ErrFolderTaken
		}
		return err
	}
	if applyMonitoring {
		for _, season := range m.Seasons {
			if _, err := q.SetSeasonMonitored(ctx, sqlitegen.SetSeasonMonitoredParams{MediaItemID: m.ID, Number: int64(season.Number), Monitored: boolInt(season.Monitored)}); err != nil {
				return err
			}
			for _, e := range season.Episodes {
				if _, err := q.SetEpisodeMonitored(ctx, sqlitegen.SetEpisodeMonitoredParams{MediaItemID: m.ID, ID: e.ID, Monitored: boolInt(e.Monitored)}); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}

// UpdateMediaItemMetadata rewrites the provider-hydrated fields of an item
// (the metadata.refresh path). For series it also upserts seasons and
// episodes: new ones appear, existing ones keep their monitored flags, and
// nothing is ever deleted — files may point at episode rows.
func (d *DB) UpdateMediaItemMetadata(ctx context.Context, id int64, m domain.MediaItem) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := d.Write.WithTx(tx)
	if err := updateMediaItemMetadata(ctx, q, id, m); err != nil {
		return err
	}
	return tx.Commit()
}

func updateMediaItemMetadata(ctx context.Context, q *sqlitegen.Queries, id int64, m domain.MediaItem) error {
	genres, _ := json.Marshal(m.Genres)
	if m.Genres == nil {
		genres = []byte("[]")
	}

	if err := q.UpdateMediaItemMetadata(ctx, sqlitegen.UpdateMediaItemMetadataParams{
		Title:            m.Title,
		SortTitle:        m.SortTitle,
		Year:             int64(m.Year),
		Author:           m.Author,
		ImdbID:           m.IDs.IMDB,
		TvdbID:           m.IDs.TVDB,
		Isbn13:           m.IDs.ISBN13,
		Asin:             m.IDs.ASIN,
		Overview:         m.Overview,
		PosterPath:       m.PosterPath,
		BackdropPath:     m.BackdropPath,
		Genres:           string(genres),
		Status:           m.Status,
		ReleaseDate:      m.ReleaseDate,
		Runtime:          int64(m.Runtime),
		Rating:           m.Rating,
		RatingVotes:      int64(m.RatingVotes),
		Ratings:          marshalRatings(m.Ratings),
		RatingsFetchedAt: m.RatingsFetchedAt,
		Ended:            boolInt(m.Ended),
		AirsTime:         m.AirsTime,
		AirsTimezone:     m.AirsTimezone,
		Network:          m.Network,
		UpdatedAt:        time.Now().UnixMilli(),
		ID:               id,
	}); err != nil {
		return err
	}
	for _, s := range m.Seasons {
		if err := q.UpsertSeasonKeepFlags(ctx, sqlitegen.UpsertSeasonKeepFlagsParams{
			MediaItemID: id, Number: int64(s.Number), Monitored: boolInt(s.Monitored),
		}); err != nil {
			return err
		}
		for _, e := range s.Episodes {
			if err := q.UpsertEpisodeMeta(ctx, sqlitegen.UpsertEpisodeMetaParams{
				MediaItemID:   id,
				SeasonNumber:  int64(e.SeasonNumber),
				EpisodeNumber: int64(e.EpisodeNumber),
				AbsoluteNum:   int64(e.AbsoluteNum),
				Title:         e.Title,
				AirDate:       e.AirDate,
				Monitored:     boolInt(e.Monitored),
				Runtime:       int64(e.Runtime),
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// DeleteMediaItem removes the item; children cascade.
func (d *DB) DeleteMediaItem(ctx context.Context, id int64) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := d.Write.WithTx(tx)
	if err := q.DeleteMediaItem(ctx, id); err != nil {
		return err
	}
	if _, err := q.BumpIdentityRevision(ctx); err != nil {
		return err
	}
	return tx.Commit()
}

func aliasParams(itemID int64, alias domain.TitleAlias) sqlitegen.InsertMediaAliasParams {
	return sqlitegen.InsertMediaAliasParams{
		MediaItemID: itemID, Title: strings.TrimSpace(alias.Title),
		NormalizedTitle: matcher.NormalizeTitle(alias.Title),
		Source:          alias.Source, SourceID: alias.SourceID, Language: alias.Language,
		MarketCountry: alias.MarketCountry, Scope: alias.Scope, Role: alias.Role,
		Searchable: boolInt(alias.Searchable),
	}
}

// GetEpisodeID resolves (item, season, episode) to an episode id.
func (d *DB) GetEpisodeID(ctx context.Context, itemID int64, season, episode int) (int64, error) {
	row, err := d.Read.GetEpisodeByNumber(ctx, sqlitegen.GetEpisodeByNumberParams{
		MediaItemID: itemID, SeasonNumber: int64(season), EpisodeNumber: int64(episode),
	})
	if err != nil {
		return 0, wrapNotFound(err)
	}
	return row.ID, nil
}

// ---- root folders ----

// AddRootFolder registers a library root; ErrDuplicate if the path exists.
func (d *DB) AddRootFolder(ctx context.Context, path string, kind domain.RootKind) (domain.RootFolder, error) {
	if kind == "" {
		kind = domain.KindMixed
	}
	id, err := d.Write.InsertRootFolder(ctx, sqlitegen.InsertRootFolderParams{
		Path: path, Kind: string(kind), AddedAt: time.Now().UnixMilli(),
	})
	if err != nil {
		if isConstraint(err) {
			return domain.RootFolder{}, ErrDuplicate
		}
		return domain.RootFolder{}, err
	}
	return domain.RootFolder{ID: id, Path: path, Kind: kind, AddedAt: time.Now()}, nil
}

// SetRootFolderKind changes what a root is declared to hold. Retyping never
// touches the items already in it: an item's own kind is authoritative
// (ADR 0002), and the root's kind only routes future decisions.
func (d *DB) SetRootFolderKind(ctx context.Context, id int64, kind domain.RootKind) error {
	return d.Write.UpdateRootFolderKind(ctx, sqlitegen.UpdateRootFolderKindParams{
		Kind: string(kind), ID: id,
	})
}

// ListRootFolders returns all library roots.
func (d *DB) ListRootFolders(ctx context.Context) ([]domain.RootFolder, error) {
	rows, err := d.Read.ListRootFolders(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]domain.RootFolder, 0, len(rows))
	for _, r := range rows {
		out = append(out, domain.RootFolder{
			ID: r.ID, Path: r.Path, Kind: domain.RootKind(r.Kind), AddedAt: time.UnixMilli(r.AddedAt),
		})
	}
	return out, nil
}

// GetRootFolder returns one root folder or ErrNotFound.
func (d *DB) GetRootFolder(ctx context.Context, id int64) (domain.RootFolder, error) {
	r, err := d.Read.GetRootFolder(ctx, id)
	if err != nil {
		return domain.RootFolder{}, wrapNotFound(err)
	}
	return domain.RootFolder{
		ID: r.ID, Path: r.Path, Kind: domain.RootKind(r.Kind), AddedAt: time.UnixMilli(r.AddedAt),
	}, nil
}

// ---- ignored paths ----

// IgnorePath records that a directory is not media, so scans stop offering
// it (ADR 0009 §4). Idempotent: re-ignoring updates the reason.
func (d *DB) IgnorePath(ctx context.Context, path, reason string) error {
	return d.Write.InsertIgnoredPath(ctx, sqlitegen.InsertIgnoredPathParams{
		Path: path, Reason: reason, IgnoredAt: time.Now().UnixMilli(),
	})
}

// ListIgnoredPaths returns every dismissed path, oldest key order.
func (d *DB) ListIgnoredPaths(ctx context.Context) ([]domain.IgnoredPath, error) {
	rows, err := d.Read.ListIgnoredPaths(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]domain.IgnoredPath, 0, len(rows))
	for _, r := range rows {
		out = append(out, domain.IgnoredPath{
			Path: r.Path, Reason: r.Reason, IgnoredAt: time.UnixMilli(r.IgnoredAt),
		})
	}
	return out, nil
}

// UnignorePath undoes a dismissal, so the path is offered again.
func (d *DB) UnignorePath(ctx context.Context, path string) error {
	return d.Write.DeleteIgnoredPath(ctx, path)
}

// DeleteRootFolder removes a root folder registration (never touches disk).
func (d *DB) DeleteRootFolder(ctx context.Context, id int64) error {
	return d.Write.DeleteRootFolder(ctx, id)
}

// ---- files ----

// UpsertFile records a file on disk. itemID 0 stores it as unmatched;
// copyID 0 attributes it to the primary. On path conflict the existing
// row's copy attribution is preserved (rescans must not stomp imports).
func (d *DB) UpsertFile(ctx context.Context, itemID, copyID int64, path string, size int64) (int64, error) {
	p := sqlitegen.UpsertMediaFileParams{
		Path: path, Size: size, AddedAt: time.Now().UnixMilli(),
	}
	if itemID != 0 {
		p.MediaItemID = sql.NullInt64{Int64: itemID, Valid: true}
	}
	if copyID != 0 {
		p.CopyID = sql.NullInt64{Int64: copyID, Valid: true}
	}
	return d.Write.UpsertMediaFile(ctx, p)
}

// UpdateFileCopy moves a file between acquisition targets of the same item.
// It is intentionally separate from UpsertFile: ordinary rescans preserve
// importer attribution, while the book scanner can make the narrower,
// extension-backed correction when ebook and audiobook share a folder.
func (d *DB) UpdateFileCopy(ctx context.Context, fileID, copyID int64) error {
	p := sqlitegen.UpdateMediaFileCopyParams{ID: fileID}
	if copyID != 0 {
		p.CopyID = sql.NullInt64{Int64: copyID, Valid: true}
	}
	return d.Write.UpdateMediaFileCopy(ctx, p)
}

// ReplaceFileEpisodeLinks sets the exact episode set a file covers.
func (d *DB) ReplaceFileEpisodeLinks(ctx context.Context, fileID int64, episodeIDs []int64) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := d.Write.WithTx(tx)
	if err := q.ClearFileEpisodeLinks(ctx, fileID); err != nil {
		return err
	}
	for _, epID := range episodeIDs {
		if err := q.LinkFileEpisode(ctx, sqlitegen.LinkFileEpisodeParams{
			MediaFileID: fileID, EpisodeID: epID,
		}); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListFilesForItem returns the item's files with their episode links.
func (d *DB) ListFilesForItem(ctx context.Context, itemID int64) ([]domain.MediaFile, error) {
	rows, err := d.Read.ListMediaFilesForItem(ctx, sql.NullInt64{Int64: itemID, Valid: true})
	if err != nil {
		return nil, err
	}
	links, err := d.Read.ListFileEpisodeLinksForItem(ctx, sql.NullInt64{Int64: itemID, Valid: true})
	if err != nil {
		return nil, err
	}
	byFile := map[int64][]int64{}
	for _, l := range links {
		byFile[l.MediaFileID] = append(byFile[l.MediaFileID], l.EpisodeID)
	}
	out := make([]domain.MediaFile, 0, len(rows))
	for _, r := range rows {
		f := domain.MediaFile{
			ID: r.ID, Path: r.Path, Size: r.Size,
			EpisodeIDs: byFile[r.ID], AddedAt: time.UnixMilli(r.AddedAt),
			FileGeneration: r.FileGeneration, SourceGeneration: r.SourceGeneration,
			SourceTransfer: r.SourceTransfer, SourcePayloadGeneration: r.SourcePayloadGeneration,
			SourceFileGeneration: r.SourceFileGeneration,
			SourceGUID:           r.SourceGuid, SourceIndexerID: r.SourceIndexerID,
			Provenance:    mediainfo.Provenance(r.QualityProvenance),
			Confidence:    mediainfo.Confidence(r.QualityConfidence),
			SourceRelease: r.SourceRelease, SourceIndexer: r.SourceIndexer,
			BingePlanID: r.BingePlanID.Int64,
		}
		if r.Quality != "" {
			f.Quality, f.QualityKnown = quality.FromString(r.Quality), true
		}
		if r.MediaInfo != "" {
			_ = json.Unmarshal([]byte(r.MediaInfo), &f.Info)
		}
		if r.MediaItemID.Valid {
			f.MediaItemID = r.MediaItemID.Int64
		}
		if r.CopyID.Valid {
			f.CopyID = r.CopyID.Int64
		}
		out = append(out, f)
	}
	return out, nil
}

// ListAllFiles returns every known file (matched or not).
func (d *DB) ListAllFiles(ctx context.Context) ([]domain.MediaFile, error) {
	rows, err := d.Read.ListAllMediaFiles(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]domain.MediaFile, 0, len(rows))
	for _, r := range rows {
		f := domain.MediaFile{ID: r.ID, Path: r.Path, Size: r.Size, AddedAt: time.UnixMilli(r.AddedAt),
			FileGeneration: r.FileGeneration, SourceGeneration: r.SourceGeneration,
			SourceTransfer: r.SourceTransfer, SourcePayloadGeneration: r.SourcePayloadGeneration,
			SourceFileGeneration: r.SourceFileGeneration,
			SourceGUID:           r.SourceGuid, SourceIndexerID: r.SourceIndexerID}
		if r.MediaItemID.Valid {
			f.MediaItemID = r.MediaItemID.Int64
		}
		if r.CopyID.Valid {
			f.CopyID = r.CopyID.Int64
		}
		out = append(out, f)
	}
	return out, nil
}

// DeleteFile removes a file record (never touches disk).
func (d *DB) DeleteFile(ctx context.Context, id int64) error {
	return d.Write.DeleteMediaFile(ctx, id)
}

// DeleteFileWithDeliveries retires the local file record and makes its verified
// disk removal visible to the notification worker in the same commit.
func (d *DB) DeleteFileWithDeliveries(ctx context.Context, itemID, id int64, absent, preparedCoverage bool, deliveries []OutboxWrite) error {
	if len(deliveries) == 0 && !preparedCoverage {
		return d.DeleteFile(ctx, id)
	}
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if !absent && preparedCoverage {
		if _, err := tx.ExecContext(ctx, `DELETE FROM retained_primary_files WHERE media_item_id=? AND removed_file_id=?
			AND removed_file_generation=(SELECT file_generation FROM media_files WHERE id=?)`, itemID, id, id); err != nil {
			return err
		}
	}
	if err := d.Write.WithTx(tx).DeleteMediaFile(ctx, id); err != nil {
		return err
	}
	if absent {
		if err := insertOutboxTx(ctx, tx, deliveries, time.Now().UnixMilli()); err != nil {
			return err
		}
	} else {
		for _, delivery := range deliveries {
			if _, err := tx.ExecContext(ctx, `DELETE FROM notifier_deliveries WHERE notifier_id=? AND idempotency_key=?`,
				delivery.NotifierID, delivery.IdempotencyKey); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// SetFileSource records which release put a file on disk, so somebody looking
// at a bad file weeks later has something to blocklist. Called at import;
// adopted files legitimately have no source and keep the empty default.
func (d *DB) SetFileSource(ctx context.Context, fileID int64, release, indexer string) error {
	return d.Write.SetMediaFileSource(ctx, sqlitegen.SetMediaFileSourceParams{
		SourceRelease: release, SourceIndexer: indexer, ID: fileID,
	})
}

// FileSource returns the release and indexer a file came from. Both empty when
// monarr did not grab it — an adopted file has no source release, and saying
// so is better than guessing at one.
func (d *DB) FileSource(ctx context.Context, fileID int64) (release, indexer string) {
	r, err := d.Read.GetMediaFile(ctx, fileID)
	if err != nil {
		return "", ""
	}
	return r.SourceRelease, r.SourceIndexer
}
