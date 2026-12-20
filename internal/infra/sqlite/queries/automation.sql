-- name: InsertBlocklist :one
INSERT INTO blocklist (media_item_id, release_title, indexer, reason, created_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (release_title, indexer) DO UPDATE SET reason = excluded.reason
RETURNING id;

-- name: CountBlocklisted :one
SELECT COUNT(*) FROM blocklist WHERE release_title = ? AND indexer = ?;

-- name: ListBlocklist :many
SELECT * FROM blocklist ORDER BY created_at DESC LIMIT 500;

-- name: DeleteBlocklist :execrows
DELETE FROM blocklist WHERE id = ?;

-- name: InsertNotifier :one
INSERT INTO notifiers (type, name, settings, on_grab, on_import, on_failed, on_health, enabled)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: ListNotifiers :many
SELECT * FROM notifiers ORDER BY name;

-- name: GetNotifier :one
SELECT * FROM notifiers WHERE id = ?;

-- name: DeleteNotifier :exec
DELETE FROM notifiers WHERE id = ?;

-- name: ListEpisodesAiring :many
-- The calendar's episode half. airs_time/airs_timezone are the show-level
-- slot (ADR 0016); the UTC instant is composed per air date at read time,
-- never stored, so DST and timeslot moves stay correct.
SELECT e.id, e.media_item_id, e.season_number, e.episode_number,
       e.title AS episode_title, e.air_date, e.monitored, m.title AS series_title,
       m.tmdb_id, m.imdb_id, m.poster_path, m.runtime,
       m.network, m.airs_time, m.airs_timezone,
       EXISTS(SELECT 1 FROM media_file_episodes mfe WHERE mfe.episode_id = e.id) AS has_file
FROM episodes e JOIN media_items m ON m.id = e.media_item_id
WHERE e.air_date >= ? AND e.air_date <= ?
ORDER BY e.air_date, m.title, e.season_number, e.episode_number;

-- name: ListItemsReleasedBetween :many
SELECT m.id, m.kind, m.title, m.author, m.release_date, m.tmdb_id, m.imdb_id,
       m.poster_path, m.runtime, m.monitored,
       EXISTS(SELECT 1 FROM media_files f WHERE f.media_item_id = m.id) AS has_file
FROM media_items m
WHERE m.kind != 'series' AND m.release_date >= ? AND m.release_date <= ?
ORDER BY m.release_date, m.title;

-- name: InsertCustomFormat :one
INSERT INTO custom_formats (name, pattern, score) VALUES (?, ?, ?) RETURNING id;

-- name: ListCustomFormats :many
SELECT * FROM custom_formats ORDER BY name;

-- name: DeleteCustomFormat :execrows
DELETE FROM custom_formats WHERE id = ?;

-- name: InsertImportList :one
INSERT INTO import_lists (name, type, config, kind, root_folder_id, quality_profile_id, monitored, enabled)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: ListImportLists :many
SELECT * FROM import_lists ORDER BY name;

-- name: DeleteImportList :execrows
DELETE FROM import_lists WHERE id = ?;

-- name: UpdateMediaItemBulk :execrows
UPDATE media_items SET
    monitored          = COALESCE(sqlc.narg('monitored'), monitored),
    quality_profile_id = COALESCE(sqlc.narg('quality_profile_id'), quality_profile_id),
    updated_at         = sqlc.arg('updated_at')
WHERE id = sqlc.arg('id');

-- name: UpdateNotifier :exec
UPDATE notifiers
   SET type = ?, name = ?, settings = ?, on_grab = ?, on_import = ?,
       on_failed = ?, on_health = ?, enabled = ?
 WHERE id = ?;

-- name: DueDeliveries :many
SELECT * FROM notifier_deliveries
 WHERE status = 'pending' AND next_at <= ?
 ORDER BY next_at, id
 LIMIT ?;

-- name: SettleDelivery :exec
UPDATE notifier_deliveries
   SET attempts = ?, last_error = ?, result = ?, status = ?, next_at = ?,
       attempt = ?, remote_request_id = ?, remote_state = ?, waiting_on = ?,
       visible_at = ?, item_ids_json = ?, file_results_json = ?, updated_at = ?
 WHERE id = ?;

-- name: ListItemDeliveries :many
-- An item's Cinema sub-deliveries, newest first (the status panel).
-- notifier_deliveries_item is a partial index (WHERE media_item_id != 0):
-- the planner uses it only when the query repeats that term, because it
-- cannot prove a bound parameter is non-zero. Without it this is a scan of
-- every delivery.
SELECT * FROM notifier_deliveries
 WHERE media_item_id = ? AND media_item_id != 0 AND idempotency_key != ''
 ORDER BY id DESC
 LIMIT ?;

-- name: ListDeliveries :many
SELECT * FROM notifier_deliveries
 WHERE notifier_id = ?
 ORDER BY id DESC
 LIMIT ?;

-- A retry keeps the sub-delivery's key and advances its attempt: the
-- operator retries because something changed, so Cinema must scan afresh
-- rather than replay the answer it gave the last attempt.
-- name: RetryDelivery :one
UPDATE notifier_deliveries
   SET status = 'pending', attempts = 0, result = '', next_at = ?, updated_at = ?,
       attempt = attempt + 1, remote_request_id = '', remote_state = '', waiting_on = '', file_results_json = '[]'
 WHERE id = ? AND notifier_id = ? AND status = 'failed' AND last_error NOT LIKE 'cancelled%'
RETURNING *;

-- A delivery cancelled by Re-acquire or Stop (last_error 'cancelled: ...') is
-- never revived: its files are on disk again, or never left.
-- name: RetryFailedDeliveries :execrows
UPDATE notifier_deliveries
   SET status = 'pending', attempts = 0, result = '', next_at = ?, updated_at = ?,
       attempt = attempt + 1, remote_request_id = '', remote_state = '', waiting_on = '', file_results_json = '[]'
 WHERE notifier_id = ? AND status = 'failed' AND last_error NOT LIKE 'cancelled%';

-- name: DeleteDeliveriesForNotifier :exec
DELETE FROM notifier_deliveries WHERE notifier_id = ?;

-- name: ListOperationDeliveries :many
-- Every delivery a Re-match wrote (ADR 0027), oldest first.
SELECT * FROM notifier_deliveries WHERE operation_id = ? ORDER BY id;
