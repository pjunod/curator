-- +goose Up
-- Keep the grid in step with Info.HDRTier even before the next scan.
UPDATE media_files
   SET hdr_tier = CASE
         WHEN json_extract(media_info, '$.video.dovi') IS NULL THEN 'dv-p10-any'
         WHEN json_extract(media_info, '$.video.dovi.rpuBase') = 'compatible' THEN 'dv-p10'
         WHEN COALESCE(json_extract(media_info, '$.video.dovi.blCompatId'), 0) = 0 THEN 'dv-p10-0'
         ELSE 'dv-p10' END
 WHERE media_info != ''
   AND json_valid(media_info)
   AND json_type(media_info, '$.video') = 'object'
   AND COALESCE(json_extract(media_info, '$.video.width'), 0) > 0
   AND COALESCE(json_extract(media_info, '$.video.height'), 0) > 0
   AND quality_provenance != 'failed'
   AND json_extract(media_info, '$.video.codec') = 'av1'
   AND EXISTS (SELECT 1 FROM json_each(media_files.media_info, '$.video.hdr') WHERE value = 'dv');

-- +goose Down
-- Derived from media_info. No schema change to undo.
