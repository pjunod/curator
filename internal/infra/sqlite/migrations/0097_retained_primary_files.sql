-- +goose Up
CREATE TABLE retained_primary_files (
    media_item_id INTEGER NOT NULL REFERENCES media_items(id) ON DELETE CASCADE,
    media_file_id INTEGER NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
    episode_id INTEGER NOT NULL, -- 0 for a movie
    file_generation TEXT NOT NULL,
    removed_file_id INTEGER NOT NULL,
    removed_file_generation TEXT NOT NULL,
    PRIMARY KEY (media_item_id, media_file_id, episode_id, removed_file_id, removed_file_generation)
);
CREATE INDEX retained_primary_files_file ON retained_primary_files(media_file_id);

-- +goose Down
DROP TABLE retained_primary_files;
