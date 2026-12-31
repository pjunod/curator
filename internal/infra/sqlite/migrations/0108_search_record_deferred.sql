-- +goose Up
-- Whether an indexer could not be asked in this search because it was backing
-- off or its request allowance was spent. The backlog pass searches the
-- longest-unsearched title first, and a search one indexer sat out does not
-- count as that title's turn: otherwise a limited indexer would be asked about
-- the same first titles on every pass and never reach the rest.
ALTER TABLE search_records ADD COLUMN deferred INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE search_records DROP COLUMN deferred;
