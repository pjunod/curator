-- +goose Up
-- What a release was measured to be, kept after the search or the download
-- that measured it (ADR 0031 §11). A release name claiming HDR10 over a file
-- measured SDR reads as an upgrade every time it is seen; without this row the
-- same release was grabbed, imported as SDR and grabbed again without end.
--
-- post_key names one indexer post, for a pre-flight probe of its first bytes.
-- It is '' for an import, whose measurement stands for the release name on
-- every indexer. season and episode are -1 for a measurement of the whole
-- release; an import of a series records each episode, because one pack can
-- carry HDR and SDR episodes.
--
-- resolution is the measured resolution of an import, 0 for a probe: a name
-- claiming 2160p on a 1080p file loops the same way.
--
-- prober is the revision that measured: a row an older prober wrote is not
-- read, as a file it measured is measured again (ADR 0031 §8).
CREATE TABLE release_measurements (
    media_item_id INTEGER NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
    release_key   TEXT    NOT NULL,
    post_key      TEXT    NOT NULL DEFAULT '',
    season        INTEGER NOT NULL DEFAULT -1,
    episode       INTEGER NOT NULL DEFAULT -1,
    tier          TEXT    NOT NULL,
    resolution    INTEGER NOT NULL DEFAULT 0,
    prober        INTEGER NOT NULL,
    measured_at   INTEGER NOT NULL,
    PRIMARY KEY (media_item_id, release_key, post_key, season, episode)
) WITHOUT ROWID;

-- +goose Down
DROP TABLE release_measurements;
