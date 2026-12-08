-- +goose Up
-- Disk-aware storage work (ADR 0032).
--
-- 1. Each library store (root folder) may declare the physical device it
--    lives on and its limits. NULL limits mean "auto": the floor is the
--    lesser of 100 GB and 2% of the store's capacity, and the device's import
--    concurrency follows its kind (USB disk 1, disk 2, RAID or SSD or unset:
--    every import worker). device_id '' means "the device is the store's own
--    filesystem identity"; a declared id groups shares that sit on one disk.
ALTER TABLE root_folders ADD COLUMN device_id TEXT NOT NULL DEFAULT '';
ALTER TABLE root_folders ADD COLUMN device_kind TEXT NOT NULL DEFAULT ''
    CHECK (device_kind IN ('', 'usb', 'disk', 'raid', 'ssd'));
ALTER TABLE root_folders ADD COLUMN free_floor_bytes INTEGER CHECK (free_floor_bytes IS NULL OR free_floor_bytes >= 0);
ALTER TABLE root_folders ADD COLUMN import_concurrency INTEGER CHECK (import_concurrency IS NULL OR import_concurrency >= 1);

-- 2. After watching: one rule per show. No row means "Keep every episode".
--    acknowledged_at is when someone ticked "deletes are deletes" for the
--    rule as it stands; a changed rule needs the tick again.
CREATE TABLE after_watching_rules (
    media_item_id   INTEGER PRIMARY KEY REFERENCES media_items(id) ON DELETE CASCADE,
    mode            TEXT NOT NULL CHECK (mode IN ('episodes', 'seasons')),
    keep            INTEGER NOT NULL CHECK (keep >= 0),
    watchers        TEXT NOT NULL CHECK (watchers IN ('anyone', 'everyone', 'chosen')),
    chosen_users    TEXT NOT NULL DEFAULT '[]',
    wait_days       INTEGER NOT NULL DEFAULT 0 CHECK (wait_days >= 0),
    acknowledged_at INTEGER NOT NULL,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
) STRICT;

-- One pass of a rule over one show that found something to offload. Its
-- offloads point back at it; its progress is read from them. state is only
-- what the offloads cannot say: waiting (not started: a higher-class claim
-- or the title was busy) and needs_review (Cinema cannot keep the watch
-- history, so nothing was started unattended).
CREATE TABLE after_watching_runs (
    id            INTEGER PRIMARY KEY,
    media_item_id INTEGER NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
    state         TEXT NOT NULL CHECK (state IN ('started', 'waiting', 'needs_review')),
    mode          TEXT NOT NULL,
    wait_days     INTEGER NOT NULL DEFAULT 0,
    targets       INTEGER NOT NULL DEFAULT 0,
    detail        TEXT NOT NULL DEFAULT '',
    started_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL,
    dismissed_at  INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX after_watching_runs_item ON after_watching_runs(media_item_id, started_at DESC);

ALTER TABLE offload_operations ADD COLUMN after_watching_run_id INTEGER NOT NULL DEFAULT 0;
CREATE INDEX offload_operations_after_watching ON offload_operations(after_watching_run_id) WHERE after_watching_run_id != 0;

-- +goose Down
DROP INDEX offload_operations_after_watching;
ALTER TABLE offload_operations DROP COLUMN after_watching_run_id;
DROP INDEX after_watching_runs_item;
DROP TABLE after_watching_runs;
DROP TABLE after_watching_rules;
ALTER TABLE root_folders DROP COLUMN import_concurrency;
ALTER TABLE root_folders DROP COLUMN free_floor_bytes;
ALTER TABLE root_folders DROP COLUMN device_kind;
ALTER TABLE root_folders DROP COLUMN device_id;
