-- +goose Up
-- When the external ratings (IMDb/RT/Metacritic, via OMDb) on an item were
-- last fetched, as unix ms; 0 = never. metadata.refresh skips the OMDb call
-- while they are fresh: OMDb is rate-limited to 1 req/s with a daily quota,
-- and asking for every item every 12 h made each refresh take ~16 minutes.
ALTER TABLE media_items ADD COLUMN ratings_fetched_at INTEGER NOT NULL DEFAULT 0;

-- Items that already hold external ratings got them from a refresh at most
-- 12 h ago. Spread their timestamps over the past week so they come due a
-- few at a time instead of all on the first refresh after this migration.
UPDATE media_items
   SET ratings_fetched_at = CAST(strftime('%s','now') AS INTEGER) * 1000
                            - (abs(random()) % 604800000)
 WHERE EXISTS (SELECT 1 FROM json_each(media_items.ratings)
                WHERE json_extract(json_each.value, '$.source') IN ('imdb', 'rt', 'metacritic'));

-- +goose Down
ALTER TABLE media_items DROP COLUMN ratings_fetched_at;
