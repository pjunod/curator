-- name: InsertMediaItem :one
INSERT INTO media_items (
    kind, title, sort_title, year, author, book_type,
    source,
    tmdb_id, imdb_id, tvdb_id, isbn13, olid, asin,
    overview, poster_path, backdrop_path, genres, status, release_date, runtime,
    rating, rating_votes, ratings, ratings_fetched_at,
    airs_time, airs_timezone, network,
    monitored, quality_profile_id, download_priority, root_folder_id, path, ended, added_at, updated_at, monitor, monitor_since, monitor_season
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: UpdateMediaItemMetadata :exec
-- The metadata.refresh path: re-hydrated provider fields only. Library
-- placement (monitored, profile, root folder, path) is never touched.
UPDATE media_items SET
    title = ?, sort_title = ?, year = ?, author = ?,
    imdb_id = ?, tvdb_id = ?, isbn13 = ?, asin = ?,
    overview = ?, poster_path = ?, backdrop_path = ?, genres = ?,
    status = ?, release_date = ?, runtime = ?,
    rating = ?, rating_votes = ?, ratings = ?, ratings_fetched_at = ?, ended = ?,
    airs_time = ?, airs_timezone = ?, network = ?, updated_at = ?
WHERE id = ?;

-- name: GetMediaItem :one
SELECT * FROM media_items WHERE id = ?;

-- name: GetMediaItemByKindTmdb :one
SELECT * FROM media_items WHERE kind = ? AND tmdb_id = ?;

-- name: GetMediaItemByKindTvdb :one
-- Series reached through the provider chain (ADR 0011) are keyed on their
-- TheTVDB id, whichever provider supplied it: TVmaze publishes the same ids
-- TheTVDB does, so a library built without a TVDB key is still keyed for one.
-- (Keep these comments ASCII. sqlc edits queries by byte offset, so one
-- multi-byte character here corrupts every query after it in the file.)
SELECT * FROM media_items WHERE kind = ? AND tvdb_id = ? AND tvdb_id != 0;

-- name: FindMediaItemsByKindImdb :many
SELECT * FROM media_items WHERE kind = ? AND imdb_id = ? AND imdb_id != '' ORDER BY id;

-- name: FindMediaItemsByKindTvdb :many
SELECT * FROM media_items WHERE kind = ? AND tvdb_id = ? AND tvdb_id != 0 ORDER BY id;

-- name: FindMediaItemsByKindTmdb :many
SELECT * FROM media_items WHERE kind = ? AND tmdb_id = ? AND tmdb_id != 0 ORDER BY id;

-- name: ListMediaAliases :many
SELECT * FROM media_aliases WHERE media_item_id = ? ORDER BY id;

-- name: ListAllMediaAliases :many
SELECT * FROM media_aliases ORDER BY media_item_id, id;

-- name: InsertMediaAlias :one
INSERT INTO media_aliases (
    media_item_id, title, normalized_title, source, source_id, language,
    market_country, scope, role, searchable
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: DeleteReplaceableProviderAliases :exec
DELETE FROM media_aliases
WHERE media_item_id = ? AND source = ? AND role IN ('original', 'alternate');

-- name: DeleteManualAlias :execrows
DELETE FROM media_aliases
WHERE id = ? AND media_item_id = ? AND source = 'manual' AND role = 'manual';

-- name: GetIdentitySource :one
SELECT * FROM media_identity_sources WHERE media_item_id = ? AND source = ?;

-- name: ListIdentitySources :many
SELECT * FROM media_identity_sources WHERE media_item_id = ? ORDER BY source;

-- name: ListAllIdentitySources :many
SELECT * FROM media_identity_sources ORDER BY media_item_id, source;

-- name: UpsertIdentitySource :exec
INSERT INTO media_identity_sources (
    media_item_id, source, countries, fetched_at, attempted_at, retry_after,
    last_error
) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (media_item_id, source) DO UPDATE SET
    countries = excluded.countries,
    fetched_at = excluded.fetched_at,
    attempted_at = excluded.attempted_at,
    retry_after = excluded.retry_after,
    last_error = excluded.last_error;

-- name: IdentityRevision :one
SELECT revision FROM media_identity_revision WHERE id = 1;

-- name: BumpIdentityRevision :one
UPDATE media_identity_revision SET revision = revision + 1 WHERE id = 1
RETURNING revision;

-- name: UpdateMediaExternalIDs :exec
UPDATE media_items SET tmdb_id = ?, imdb_id = ?, tvdb_id = ?, updated_at = ?
WHERE id = ?;

-- name: GetMediaItemByKindOlid :one
SELECT * FROM media_items WHERE kind = ? AND olid = ?;

-- name: ListMediaItems :many
SELECT * FROM media_items ORDER BY sort_title, year;

-- name: ListMediaItemsByKind :many
SELECT * FROM media_items WHERE kind = ? ORDER BY sort_title, year;

-- name: ListMediaItemStats :many
-- Completeness per item for list views: monitored aired episodes vs the
-- subset with a file, plus the raw file count (movies/books use that).
SELECT
    m.id,
    (SELECT COUNT(*) FROM episodes e
      WHERE e.media_item_id = m.id AND e.monitored = 1 AND e.offloaded_at = 0
        AND e.air_date != '' AND e.air_date <= sqlc.arg(today)) AS aired_episodes,
    (SELECT COUNT(DISTINCT mfe.episode_id)
       FROM media_file_episodes mfe
       JOIN episodes e2 ON e2.id = mfe.episode_id
      WHERE e2.media_item_id = m.id AND e2.monitored = 1 AND e2.offloaded_at = 0
        AND e2.air_date != '' AND e2.air_date <= sqlc.arg(today)) AS have_episodes,
    (SELECT COUNT(*) FROM media_files f WHERE f.media_item_id = m.id) AS files,
    -- Offloaded episodes (ADR 0028): the library's Offloaded filter and pill.
    (SELECT COUNT(*) FROM episodes e3
      WHERE e3.media_item_id = m.id AND e3.offloaded_at > 0) AS offloaded_episodes,
    -- A season flagged offloaded with no episode rows (none known yet) still
    -- makes the show an Offloaded one.
    (SELECT COUNT(*) FROM seasons sn
      WHERE sn.media_item_id = m.id AND sn.offloaded_at > 0) AS offloaded_seasons,
    -- Every file's recorded quality, comma-joined. Ranking happens in Go
    -- (quality.Rank), which SQLite cannot do, and the list view needs the
    -- weakest one: that is what decides whether an item is still being
    -- upgraded. Only the primary copy counts -- a deliberate 720p second
    -- copy must not make the main copy look unfinished.
    -- COALESCE because group_concat over no rows is NULL, and an item with
    -- no files is the common case on a fresh library.
    -- Each entry is quality~provenance~confidence~languages: they travel
    -- together because the weakest file's PROVENANCE is what decides whether
    -- the target counts as met (ADR 0013 don't-churn), and two separate
    -- group_concats would have no guaranteed row order to align them by.
    -- The fourth field is media_files.audio_languages (ADR 0022): the
    -- declared language of every audio track, '+'-joined, an untagged track
    -- as 'und'; empty when the file was never probed or has no audio. It is
    -- written beside media_info at every probe (migration 0034 backfilled
    -- it) so this query never walks JSON.
    -- The fifth field is media_files.hdr_tier (ADR 0031), on the same terms.
    (SELECT COALESCE(group_concat(
              f2.quality || '~' || f2.quality_provenance || '~' || f2.quality_confidence || '~' || f2.audio_languages || '~' || f2.hdr_tier
            ), '') FROM media_files f2
      WHERE f2.media_item_id = m.id AND f2.quality != ''
        -- The primary copy stores copy_id NULL, not 0; "= 0" matches nothing
        -- and every item reports no quality at all.
        AND (f2.copy_id IS NULL OR f2.copy_id = 0)) AS qualities
FROM media_items m;

-- name: DeleteMediaItem :exec
DELETE FROM media_items WHERE id = ?;

-- name: TouchMediaItem :exec
UPDATE media_items SET updated_at = ? WHERE id = ?;

-- name: UpdateMediaItemPlacement :exec
-- Per-item edit: monitoring, profile, and where the item lives. Files on
-- disk are never moved by this.
UPDATE media_items SET
    monitored = ?, quality_profile_id = ?, download_priority = ?, root_folder_id = ?, path = ?,
    monitor = ?, monitor_since = ?, monitor_season = ?,
    updated_at = ?
WHERE id = ?;

-- name: InsertSeason :one
INSERT INTO seasons (media_item_id, number, monitored)
VALUES (?, ?, ?)
RETURNING id;

-- name: ListSeasons :many
SELECT * FROM seasons WHERE media_item_id = ? ORDER BY number;

-- name: InsertEpisode :one
INSERT INTO episodes (
    media_item_id, season_number, episode_number, absolute_num,
    title, air_date, monitored, runtime
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: UpsertSeasonKeepFlags :exec
-- Refresh path: new seasons appear, existing ones keep their monitored flag.
INSERT INTO seasons (media_item_id, number, monitored)
VALUES (?, ?, ?)
ON CONFLICT (media_item_id, number) DO NOTHING;

-- name: SetSeasonMonitored :execrows
UPDATE seasons SET monitored = ? WHERE media_item_id = ? AND number = ?;

-- name: SetSeasonEpisodesMonitored :exec
-- Season toggles cascade: an unmonitored season wants none of its episodes.
UPDATE episodes SET monitored = ? WHERE media_item_id = ? AND season_number = ?;

-- name: SetEpisodeMonitored :execrows
UPDATE episodes SET monitored = ? WHERE id = ? AND media_item_id = ?;

-- name: UpsertEpisodeMeta :exec
-- Refresh path: provider metadata updates in place; the user's monitored
-- flag survives, and rows are never deleted (files may point at them).
INSERT INTO episodes (
    media_item_id, season_number, episode_number, absolute_num,
    title, air_date, monitored, runtime
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (media_item_id, season_number, episode_number) DO UPDATE SET
    absolute_num = excluded.absolute_num,
    title        = excluded.title,
    air_date     = excluded.air_date,
    runtime      = CASE WHEN excluded.runtime > 0 THEN excluded.runtime ELSE episodes.runtime END;

-- name: ListEpisodes :many
SELECT * FROM episodes WHERE media_item_id = ?
ORDER BY season_number, episode_number;

-- name: GetEpisodeByNumber :one
SELECT * FROM episodes
WHERE media_item_id = ? AND season_number = ? AND episode_number = ?;

-- name: InsertRootFolder :one
INSERT INTO root_folders (path, kind, added_at) VALUES (?, ?, ?) RETURNING id;

-- name: UpdateRootFolderKind :exec
UPDATE root_folders SET kind = ? WHERE id = ?;

-- name: ListRootFolders :many
SELECT * FROM root_folders ORDER BY path;

-- name: GetRootFolder :one
SELECT * FROM root_folders WHERE id = ?;

-- name: DeleteRootFolder :exec
DELETE FROM root_folders WHERE id = ?;

-- name: UpsertMediaFile :one
-- copy_id is NOT in the conflict update on purpose: a rescan of a shared
-- folder must never stomp the attribution an import recorded.
INSERT INTO media_files (media_item_id, copy_id, path, size, added_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (path) DO UPDATE SET
    media_item_id = excluded.media_item_id,
    size          = excluded.size
RETURNING id;

-- name: InsertMediaCopy :one
INSERT INTO media_copies (media_item_id, name, book_type, quality_profile_id, root_folder_id, path, monitored, added_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?) RETURNING id;

-- name: ListMediaCopies :many
SELECT * FROM media_copies WHERE media_item_id = ? ORDER BY id;

-- name: ListAllMediaCopies :many
SELECT * FROM media_copies ORDER BY media_item_id, id;

-- name: GetMediaCopy :one
SELECT * FROM media_copies WHERE id = ? AND media_item_id = ?;

-- name: UpdateMediaCopy :execrows
UPDATE media_copies SET name = ?, book_type = ?, quality_profile_id = ?, monitored = ?
WHERE id = ? AND media_item_id = ?;

-- name: DeleteMediaCopy :execrows
DELETE FROM media_copies WHERE id = ? AND media_item_id = ?;

-- name: DeleteMediaFilesForCopy :exec
DELETE FROM media_files WHERE copy_id = ?;

-- name: ListMediaFilesForItem :many
SELECT * FROM media_files WHERE media_item_id = ? ORDER BY path;

-- name: ListAllMediaFiles :many
SELECT * FROM media_files ORDER BY path;

-- name: DeleteMediaFile :exec
DELETE FROM media_files WHERE id = ?;

-- name: UpdateMediaFileCopy :exec
-- Book editions may share a folder. Once both editions exist, a rescan can
-- classify a previously linked file by its extension without changing the
-- aggregate item it belongs to.
UPDATE media_files SET copy_id = ? WHERE id = ?;

-- name: SetMediaFileSource :exec
UPDATE media_files SET source_release = ?, source_indexer = ? WHERE id = ?;

-- name: LinkFileEpisode :exec
INSERT INTO media_file_episodes (media_file_id, episode_id)
VALUES (?, ?)
ON CONFLICT DO NOTHING;

-- name: ClearFileEpisodeLinks :exec
DELETE FROM media_file_episodes WHERE media_file_id = ?;

-- name: ListFileEpisodeLinksForItem :many
SELECT mfe.media_file_id, mfe.episode_id
FROM media_file_episodes mfe
JOIN media_files mf ON mf.id = mfe.media_file_id
WHERE mf.media_item_id = ?;

-- name: InsertIgnoredPath :exec
INSERT INTO ignored_paths (path, reason, ignored_at) VALUES (?, ?, ?)
ON CONFLICT (path) DO UPDATE SET reason = excluded.reason;

-- name: ListIgnoredPaths :many
SELECT * FROM ignored_paths ORDER BY path;

-- name: DeleteIgnoredPath :exec
DELETE FROM ignored_paths WHERE path = ?;

-- name: ListPlurxWatched :many
-- Counting watches only: watched and not unwatched since.
SELECT * FROM plurx_watched
 WHERE media_item_id = ? AND watched_at > 0 AND unwatched_at < watched_at
 ORDER BY watched_at DESC
 LIMIT ?;

-- name: RecentlyWatchedItems :many
SELECT media_item_id, MAX(watched_at) AS last_watched
  FROM plurx_watched
 WHERE watched_at >= ? AND unwatched_at < watched_at
 GROUP BY media_item_id;

-- name: FindItemByTmdb :one
SELECT * FROM media_items WHERE kind = ? AND tmdb_id = ? LIMIT 1;

-- name: FindItemByImdb :one
SELECT * FROM media_items WHERE kind = ? AND imdb_id = ? LIMIT 1;

-- name: TmdbIDsByKind :many
-- Just the ids, for marking a browse row as already-added (ADR 0015). The
-- search handler answers the same question by listing the whole library,
-- which is fine once per search and wrong fourteen times per page load.
SELECT tmdb_id FROM media_items WHERE kind = ? AND tmdb_id != 0;
