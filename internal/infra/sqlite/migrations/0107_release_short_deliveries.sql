-- +goose Up
-- The downloads in which one indexer post of a release arrived cut short: the
-- file's container declares more bytes than came (ADR 0031 §11). One can be a
-- transfer that stopped, so the post is tried again. The same post twice is the
-- post itself, and without these rows it was fetched three times a day without
-- end. There is a row per download, so importing one payload again is not a
-- second delivery; it is the download's generation_key, because SQLite gives the
-- id of a cleared download to the next one. Unlike release_outcomes this does not depend on the file
-- held or the profile: a post does not grow. season and episode are -1 for a
-- movie. post_key is the indexer and the post's GUID.
CREATE TABLE release_short_deliveries (
    media_item_id INTEGER NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
    release_key   TEXT    NOT NULL,
    post_key      TEXT    NOT NULL,
    season        INTEGER NOT NULL DEFAULT -1,
    episode       INTEGER NOT NULL DEFAULT -1,
    download_key  TEXT    NOT NULL,
    recorded_at   INTEGER NOT NULL,
    PRIMARY KEY (media_item_id, release_key, post_key, season, episode, download_key)
) WITHOUT ROWID;

-- +goose Down
DROP TABLE release_short_deliveries;
