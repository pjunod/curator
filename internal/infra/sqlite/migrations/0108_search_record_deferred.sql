-- +goose Up
-- Whether an indexer's request allowance was spent in this search. The backlog
-- pass searches the longest-unsearched title first, and a search one limited
-- indexer sat out does not count as that title's turn: otherwise a limited indexer would be asked about
-- the same first titles on every pass and never reach the rest.
ALTER TABLE search_records ADD COLUMN deferred INTEGER NOT NULL DEFAULT 0;

-- Queueing a season comparison reads the season's finished ones by key. Without
-- an index that walks every finished comparison and its stored evidence.
CREATE INDEX idx_jobs_finished_key ON jobs (kind, dedupe_key, id) WHERE state = 'done';

-- +goose Down
DROP INDEX idx_jobs_finished_key;
ALTER TABLE search_records DROP COLUMN deferred;
