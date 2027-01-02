-- +goose Up
-- Minutes, as the metadata provider gives them for the one episode; 0 = not
-- known. A show's single runtime is not a fact about any episode of it: a
-- series listed at 110 minutes had each of its 28-minute episodes disbelieved
-- as half a file, and fetched again. Filled by the next metadata refresh.
ALTER TABLE episodes ADD COLUMN runtime INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE episodes DROP COLUMN runtime;
