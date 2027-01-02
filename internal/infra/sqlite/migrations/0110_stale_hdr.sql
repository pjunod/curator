-- +goose Up
-- Keep hdr_tier in step with Info.HDRTier, which no longer reads "SDR" (or a
-- bare HDR10) out of a record an older prober made: what that prober could not
-- look for is unknown until the next scan measures the file again. Read as SDR,
-- those files looked improvable by the very release they came from.
UPDATE media_files
   SET hdr_tier = ''
 WHERE hdr_tier != ''
   AND media_info != ''
   AND json_valid(media_info)
   AND json_type(media_info, '$.video') = 'object'
   AND json_extract(media_info, '$.video.dovi') IS NULL
   AND NOT EXISTS (SELECT 1 FROM json_each(media_files.media_info, '$.video.hdr') h WHERE h.value = 'dv')
   AND (
        (json_extract(media_info, '$.video.codec') = 'av1' AND COALESCE(json_extract(media_info, '$.prober'), 0) < 4)
     OR (json_extract(media_info, '$.video.codec') = 'hevc' AND COALESCE(json_extract(media_info, '$.prober'), 0) < 2)
     OR (json_extract(media_info, '$.video.codec') = 'hevc' AND json_extract(media_info, '$.prober') = 2
         AND NOT EXISTS (SELECT 1 FROM json_each(media_files.media_info, '$.video.hdr')))
   );

-- The codec behind a release measurement, so that a prober revision retires
-- only the measurements it could have changed, as it does for files. Before
-- this, every revision hid every row and release names were believed again.
-- Rows from before the column are taken for AV1 when the name says so, the
-- only codec revision 4 reads anew.
ALTER TABLE release_measurements ADD COLUMN codec TEXT NOT NULL DEFAULT '';
UPDATE release_measurements SET codec = 'av1' WHERE release_key LIKE '%av1%' OR tier = 'dv';

-- +goose Down
ALTER TABLE release_measurements DROP COLUMN codec;
