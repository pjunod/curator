-- +goose Up
-- The Runner priority Curator is about to set on a plan grab's job (ADR 0033
-- §9), written before the request and cleared once its outcome is recorded.
--
-- After a crash between the two, the job reports a priority other than
-- runner_priority. This column says whether that one was Curator's own
-- change (they match) or a person's. Without it a priority a person set by
-- hand to the value Curator wanted next read as Curator's own, and the next
-- move of the window overwrote it. NULL: no change is in flight.
ALTER TABLE binge_download_origins ADD COLUMN runner_priority_next INTEGER;

-- +goose Down
ALTER TABLE binge_download_origins DROP COLUMN runner_priority_next;
