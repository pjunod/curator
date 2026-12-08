-- +goose Up
-- The unattended Cinema confirmation sweep (ADR 0026 addendum) asks once
-- per item for the files it holds at that moment. swept_at is when it last
-- asked; an item is asked again only when a file newer than that appears,
-- so files Cinema can never be asked about (a folder over the per-request
-- file cap, an unreadable file) do not make it re-ask, and reset the
-- read-back, forever.
CREATE TABLE cinema_confirm_sweeps (
 media_item_id INTEGER PRIMARY KEY REFERENCES media_items(id) ON DELETE CASCADE,
 swept_at INTEGER NOT NULL
) STRICT;

-- +goose Down
DROP TABLE cinema_confirm_sweeps;
