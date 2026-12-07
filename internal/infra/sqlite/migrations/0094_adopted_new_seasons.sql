-- +goose Up
-- Adopted series acquire the seasons that begin after adoption (ADR 0010 §6).
--
-- Before monitoring policy was stored (0036), adoption applied manual
-- selection once: every season and episode unchecked. 0036 then labelled
-- every existing series 'all' with no boundary (monitor_since = ''). A season
-- that was known but empty when adopted kept its unchecked flag, its episodes
-- inherited it as they aired, and it was never acquired, while seasons
-- announced after the upgrade arrived checked under 'all'.
--
-- Two cohorts, both moved to 'new_seasons' from their add date with the
-- boundary applyMonitorPreset computes (one past the highest season that
-- began before that date):
--
-- 1. Adopted before 0036. Identified by signature, not by origin (0080
--    recorded every legacy row as 'user'): still on 'all' with no boundary,
--    at least one episode aired before it was added, and none of those
--    episodes or their seasons checked.
-- 2. Adopted from 0036 until this release, when adoption stored 'none': origin
--    'adopted' (recorded since 0080) and a monitor_since equal to the add
--    date. A person who later chose Manual selection in Edit moved
--    monitor_since to that day, so that choice is left alone.
--
-- Offloaded series are skipped (ADR 0028).
CREATE TEMP TABLE adopted_new_seasons AS
SELECT m.id AS media_item_id,
       date(m.added_at / 1000, 'unixepoch') AS since,
       COALESCE(1 + (SELECT MAX(e.season_number) FROM episodes e
                      WHERE e.media_item_id = m.id AND e.season_number > 0
                        AND e.air_date != '' AND e.air_date < date(m.added_at / 1000, 'unixepoch')), 0) AS boundary
  FROM media_items m
 WHERE m.kind = 'series' AND m.offloaded_at = 0
   AND ((m.monitor = 'all' AND m.monitor_since = ''
         AND EXISTS (SELECT 1 FROM episodes e
                      WHERE e.media_item_id = m.id AND e.season_number > 0
                        AND e.air_date != '' AND e.air_date < date(m.added_at / 1000, 'unixepoch'))
         AND NOT EXISTS (SELECT 1 FROM episodes e
                           JOIN seasons s ON s.media_item_id = e.media_item_id AND s.number = e.season_number
                          WHERE e.media_item_id = m.id AND e.season_number > 0
                            AND e.air_date != '' AND e.air_date < date(m.added_at / 1000, 'unixepoch')
                            AND (e.monitored = 1 OR s.monitored = 1)))
     OR (m.monitor = 'none' AND m.origin = 'adopted'
         AND m.monitor_since = date(m.added_at / 1000, 'unixepoch')));

CREATE TEMP TABLE adopted_new_season_rows AS
SELECT s.media_item_id, s.number
  FROM seasons s
  JOIN adopted_new_seasons a ON a.media_item_id = s.media_item_id
 WHERE s.number > 0 AND s.number >= a.boundary AND s.offloaded_at = 0
   AND NOT EXISTS (SELECT 1 FROM episodes e
                     JOIN media_file_episodes l ON l.episode_id = e.id
                    WHERE e.media_item_id = s.media_item_id AND e.season_number = s.number);

UPDATE episodes SET monitored = 1
 WHERE monitored = 0 AND offloaded_at = 0
   AND EXISTS (SELECT 1 FROM adopted_new_season_rows r
                WHERE r.media_item_id = episodes.media_item_id AND r.number = episodes.season_number);

UPDATE seasons SET monitored = 1
 WHERE monitored = 0
   AND EXISTS (SELECT 1 FROM adopted_new_season_rows r
                WHERE r.media_item_id = seasons.media_item_id AND r.number = seasons.number);

UPDATE media_items
   SET monitor = 'new_seasons',
       monitor_since = (SELECT since FROM adopted_new_seasons a WHERE a.media_item_id = media_items.id),
       monitor_season = (SELECT boundary FROM adopted_new_seasons a WHERE a.media_item_id = media_items.id)
 WHERE id IN (SELECT media_item_id FROM adopted_new_seasons);

DROP TABLE adopted_new_season_rows;
DROP TABLE adopted_new_seasons;

-- +goose Down
-- A one-time data repair: the prior flags are not recorded, so there is
-- nothing to restore. The rows stay valid under the earlier code.
SELECT 1;
