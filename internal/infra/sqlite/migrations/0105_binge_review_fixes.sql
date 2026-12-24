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

-- When the member last left the plan in Cinema (ADR 0033 §5). left_at is also
-- the owner's removal, which Cinema is not told about: until the person
-- leaves there too, their own events still name them. 0: not left.
ALTER TABLE binge_members ADD COLUMN gone_at INTEGER NOT NULL DEFAULT 0;
UPDATE binge_members SET gone_at = left_at WHERE state = 'left';

-- +goose Down
ALTER TABLE binge_members DROP COLUMN gone_at;
ALTER TABLE binge_download_origins DROP COLUMN runner_priority_next;
