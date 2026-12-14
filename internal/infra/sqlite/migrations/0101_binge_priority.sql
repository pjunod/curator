-- +goose Up
-- Binge plan Runner priority (ADR 0033 §9), phase 4.
--
-- binge_targets.priority is the Runner priority the plan wants for the
-- target's episode, kept by the reconcile pass: 100 while it is an active
-- member's next episode, 50 for the rest of the window and backfill. A grab
-- for the target is admitted at it; never 900 (force ignores Runner's pause
-- and quota, and a person's pause must win).
ALTER TABLE binge_targets ADD COLUMN priority INTEGER NOT NULL DEFAULT 50;

-- binge_download_origins.runner_priority is the priority Curator last set on
-- the plan grab's Runner job: the one it was admitted at, then each change
-- the reconcile pass made. Curator changes the job only while Runner still
-- reports this value, so a priority a person set by hand is never
-- overwritten; on seeing one it clears this column and leaves the job alone
-- for good. NULL: not Curator's to change (a person changed it, or the grab
-- predates this migration).
ALTER TABLE binge_download_origins ADD COLUMN runner_priority INTEGER;
-- The priority pass reads only grabs Curator still orders; a grab that leaves
-- flight has its runner_priority cleared, so this index stays small.
CREATE INDEX binge_download_origins_runner_priority ON binge_download_origins (download_id) WHERE runner_priority IS NOT NULL;

-- +goose Down
DROP INDEX binge_download_origins_runner_priority;
ALTER TABLE binge_download_origins DROP COLUMN runner_priority;
ALTER TABLE binge_targets DROP COLUMN priority;
