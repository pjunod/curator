-- +goose Up
-- TVmaze covers series only, but every movie with an IMDb ID was offered to
-- it and got a failure recorded that no retry could clear. Movies are no
-- longer offered, so nothing would replace those rows: the detail page would
-- keep showing the error, and the failed source would keep the matcher from
-- using the movie's complete TMDB snapshot. No movie ever got data from it.
DELETE FROM media_identity_sources
 WHERE source = 'tvmaze'
   AND media_item_id IN (SELECT id FROM media_items WHERE kind = 'movie');

-- +goose Down
SELECT 1;
