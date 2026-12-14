-- +goose Up
-- Watch state keyed by Cinema identity, not username (ADR 0033 phase 1,
-- contract §4.8 "Identity on every event").
--
-- Why the table is rebuilt rather than altered:
--
--   - The natural key changes. A person is now (issuer, user_id): Cinema's
--     issuer UUID and the user's permanent wire UUID. A username is a display
--     name; keying on it meant a rename made someone a new person, and two
--     servers' "sam" were one person.
--   - ON CONFLICT REPLACE goes. Once `started` and `unwatched` arrive, one
--     row per person and episode holds three separate facts, and replacing
--     the whole row on any of them would let a rewatch's `started` erase the
--     earlier `watched`. Each event now updates its own column.
--
-- Rows from before this migration, and from a Cinema that sends no user_id,
-- keep their username in `legacy_username` with empty issuer and user_id.
-- They still count for after-watching (ADR 0032) and never count for a plan.
-- `username` is the display name on every row.
--
-- Times are unix ms; 0 means "never". A watch counts while watched_at > 0
-- and unwatched_at < watched_at.
CREATE TABLE plurx_watched_v2 (
    id              INTEGER PRIMARY KEY,
    media_item_id   INTEGER NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
    issuer          TEXT    NOT NULL DEFAULT '',
    user_id         TEXT    NOT NULL DEFAULT '',
    legacy_username TEXT    NOT NULL DEFAULT '',
    username        TEXT    NOT NULL DEFAULT '',
    season          INTEGER NOT NULL DEFAULT 0,
    episode         INTEGER NOT NULL DEFAULT 0,
    started_at      INTEGER NOT NULL DEFAULT 0,
    watched_at      INTEGER NOT NULL DEFAULT 0,
    unwatched_at    INTEGER NOT NULL DEFAULT 0,
    skipped_at      INTEGER NOT NULL DEFAULT 0,
    -- playback | mark | '' (unknown: legacy rows and old Cinemas)
    watch_source    TEXT    NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    UNIQUE (media_item_id, issuer, user_id, legacy_username, season, episode)
) STRICT;

INSERT INTO plurx_watched_v2
    (id, media_item_id, issuer, user_id, legacy_username, username,
     season, episode, watched_at, created_at, updated_at)
SELECT id, media_item_id, '', '', username, username,
       season, episode, watched_at, created_at, created_at
  FROM plurx_watched;

DROP TABLE plurx_watched;
ALTER TABLE plurx_watched_v2 RENAME TO plurx_watched;
CREATE INDEX idx_plurx_watched_item ON plurx_watched (media_item_id, watched_at DESC);

-- The last `seq` applied per person and show (contract §4.8). Cinema's seq
-- only increases per (user_id, show); an event at or below the stored value
-- is a duplicate or arrived out of order, and is dropped so a late delivery
-- cannot undo a newer `unwatched`.
CREATE TABLE plurx_watch_seq (
    issuer        TEXT    NOT NULL,
    user_id       TEXT    NOT NULL,
    media_item_id INTEGER NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
    seq           INTEGER NOT NULL,
    PRIMARY KEY (issuer, user_id, media_item_id)
) STRICT;

-- +goose Down
DROP TABLE plurx_watch_seq;
CREATE TABLE plurx_watched_v1 (
    id            INTEGER PRIMARY KEY,
    media_item_id INTEGER NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
    username      TEXT NOT NULL DEFAULT '',
    season        INTEGER NOT NULL DEFAULT 0,
    episode       INTEGER NOT NULL DEFAULT 0,
    watched_at    INTEGER NOT NULL,
    created_at    INTEGER NOT NULL,
    UNIQUE (media_item_id, username, season, episode) ON CONFLICT REPLACE
) STRICT;
INSERT INTO plurx_watched_v1 (media_item_id, username, season, episode, watched_at, created_at)
SELECT media_item_id, username, season, episode, watched_at, created_at
  FROM plurx_watched
 WHERE watched_at > 0 AND unwatched_at < watched_at
 ORDER BY watched_at;
DROP TABLE plurx_watched;
ALTER TABLE plurx_watched_v1 RENAME TO plurx_watched;
CREATE INDEX idx_plurx_watched_item ON plurx_watched (media_item_id, watched_at DESC);
