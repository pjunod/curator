-- +goose Up
-- Binge plan acquisition (ADR 0033 §6, §8; contract §4.8), phase 2b: the
-- plan's own targets, the origin a plan grab carries, the plan id on the
-- files it imports, and the owner-offloaded episodes an approval lists for
-- re-acquisition.
--
-- Times are unix ms; 0 means "never".

-- One row per episode a plan admitted (§8). Rows are added and retired as
-- the window moves, never deleted while the plan exists, so a target's
-- attempts and backoff survive both a restart and a trip out of and back
-- into the window.
--
-- state:
--   wanted           admitted, waiting for its next search (next_at)
--   searching        the target worker is searching it now; a crash leaves
--                    it due again at next_at
--   downloading      a grab covering it is in flight (download_id)
--   importing        its grab finished and is being imported
--   ready            its episode is on disk
--   failed_retrying  its grab failed; the release is blocklisted and the
--                    target searches again at next_at, never waiting for
--                    review
--   retired          the window moved past it; a grab already in flight
--                    keeps going and still counts toward the budget
--
-- episode_searched: a full exact-episode search pass found no episode
-- release, so a season pack may now be admitted if it fits the remaining
-- budget (§8). waiting is why a due target is not grabbing: '' (nothing),
-- pack_over_budget (packs exist, none fits), floor (its store is below its
-- free-space floor; no attempt is spent) or library_blocked (what the
-- library holds at the destination refused the last grab's import, so
-- another release would meet the same verdict; searched again daily).
-- max_bytes caps the size of an exact-episode release for it: the budget's
-- room, or twice the expected size when that is larger (an episode the
-- trail waits for is admitted over the budget); -1 = no cap (no budget).
-- acquired: the episode's file was imported from this plan's grab (it
-- carried the plan id), so a later offload of it is the plan's own and
-- re-acquiring it for backfill needs no further approval (§11).
CREATE TABLE binge_targets (
    id                  INTEGER PRIMARY KEY,
    plan_id             INTEGER NOT NULL REFERENCES binge_plans(id) ON DELETE CASCADE,
    media_item_id       INTEGER NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
    season              INTEGER NOT NULL CHECK (season >= 1),
    episode             INTEGER NOT NULL CHECK (episode >= 1),
    state               TEXT    NOT NULL CHECK (state IN
        ('wanted','searching','downloading','importing','ready','failed_retrying','retired')),
    attempts            INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    next_at             INTEGER NOT NULL DEFAULT 0,
    download_id         INTEGER,
    download_generation TEXT    NOT NULL DEFAULT '',
    episode_searched    INTEGER NOT NULL DEFAULT 0 CHECK (episode_searched IN (0,1)),
    waiting             TEXT    NOT NULL DEFAULT '' CHECK (waiting IN ('','pack_over_budget','floor','library_blocked')),
    max_bytes           INTEGER NOT NULL DEFAULT -1,
    acquired            INTEGER NOT NULL DEFAULT 0 CHECK (acquired IN (0,1)),
    last_error          TEXT    NOT NULL DEFAULT '',
    expected_bytes      INTEGER NOT NULL DEFAULT 0 CHECK (expected_bytes >= 0),
    -- bumped by every write: the target worker and the reconcile pass write
    -- a row only if it is still the revision they read
    revision            INTEGER NOT NULL DEFAULT 0,
    created_at          INTEGER NOT NULL,
    updated_at          INTEGER NOT NULL,
    UNIQUE (plan_id, season, episode)
) STRICT;
CREATE INDEX binge_targets_due ON binge_targets (state, next_at);
CREATE INDEX binge_targets_item ON binge_targets (media_item_id, season, episode);

-- The frozen origin of a plan grab, keyed like household origins by the
-- download's immutable generation. CommitPlacement reads it to set
-- media_files.binge_plan_id; the reducer reads it to leave the retry to the
-- plan's own target instead of a generic replacement grab.
CREATE TABLE binge_download_origins (
    download_id INTEGER NOT NULL,
    generation  TEXT    NOT NULL,
    plan_id     INTEGER NOT NULL REFERENCES binge_plans(id) ON DELETE CASCADE,
    target_id   INTEGER REFERENCES binge_targets(id) ON DELETE SET NULL,
    season      INTEGER NOT NULL,
    episode     INTEGER NOT NULL DEFAULT 0, -- 0: a season pack
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (download_id, generation)
) STRICT;
CREATE INDEX binge_download_origins_plan ON binge_download_origins (plan_id);

-- A plan grab that fails is retried by its target, with backoff; the
-- generic replacement grab must never pick it up (the reducer also skips
-- it; this is the belt to those braces, as for household origins).
-- +goose StatementBegin
CREATE TRIGGER binge_no_generic_replacement BEFORE INSERT ON replacement_grabs
WHEN EXISTS(SELECT 1 FROM binge_download_origins b JOIN downloads d ON d.id=b.download_id AND d.generation_key=b.generation WHERE d.id=NEW.download_id)
BEGIN
 SELECT RAISE(IGNORE);
END;
-- +goose StatementEnd

-- The plan that acquired a file (§5, §8). Set at import from the grab's
-- origin; Re-match keeps it within the show; an upgrade, an owner's
-- Re-acquire and the plan's end clear it. Only files carrying it are ever
-- offloaded by a plan.
ALTER TABLE media_files ADD COLUMN binge_plan_id INTEGER REFERENCES binge_plans(id) ON DELETE SET NULL;
CREATE INDEX media_files_binge_plan ON media_files (binge_plan_id) WHERE binge_plan_id IS NOT NULL;

-- Owner-offloaded episodes the approval listed inside a member's window
-- (§6, §11): only these are re-acquired. Episodes the plan itself acquired
-- and offloaded need no listing.
CREATE TABLE binge_reacquire (
    plan_id INTEGER NOT NULL REFERENCES binge_plans(id) ON DELETE CASCADE,
    season  INTEGER NOT NULL,
    episode INTEGER NOT NULL,
    PRIMARY KEY (plan_id, season, episode)
) STRICT;

-- Who ended a plan from Cinema (contract §4.8 binge_end): the requester's or
-- the Cinema admin's user id. Empty for the owner and for automatic ends.
ALTER TABLE binge_plans ADD COLUMN ended_by TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE binge_plans DROP COLUMN ended_by;
DROP TABLE binge_reacquire;
DROP INDEX media_files_binge_plan;
ALTER TABLE media_files DROP COLUMN binge_plan_id;
DROP TRIGGER binge_no_generic_replacement;
DROP TABLE binge_download_origins;
DROP TABLE binge_targets;
