-- +goose Up
-- The inode, size and times a download's file had when Curator first took it
-- up, before any of it was copied. A file that still has them at cleanup is the
-- one the import read (and proved) or passed over, so it is removed without
-- reading it a second time. '' for rows from before this: those are read.
ALTER TABLE publication_files ADD COLUMN source_generation TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE publication_files DROP COLUMN source_generation;
