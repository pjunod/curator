package sqlite

import (
	"context"
	"time"
)

// PrimaryCoverage identifies the additional file retained by an intentional
// primary file deletion, and the movie or episode it was retained for.
type PrimaryCoverage struct {
	FileID, EpisodeID int64
}

// PrepareFileRemoval journals both effects of an intentional deletion before
// unlinking. The survivor remains dormant until the primary record is retired.
func (d *DB) PrepareFileRemoval(ctx context.Context, itemID, fileID int64, coverage []PrimaryCoverage, deliveries []OutboxWrite) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, c := range coverage {
		if _, err := tx.ExecContext(ctx, `INSERT INTO retained_primary_files
			(media_item_id,media_file_id,episode_id,file_generation,removed_file_id,removed_file_generation)
			SELECT f.media_item_id,f.id,?,f.file_generation,original.id,original.file_generation
			FROM media_files f JOIN media_files original ON original.media_item_id=f.media_item_id
			WHERE f.id=? AND original.id=? AND f.media_item_id=? AND f.copy_id IS NOT NULL
			ON CONFLICT (media_item_id,media_file_id,episode_id,removed_file_id,removed_file_generation)
			DO UPDATE SET file_generation=excluded.file_generation`, c.EpisodeID, c.FileID, fileID, itemID); err != nil {
			return err
		}
	}
	if err := insertOutboxTx(ctx, tx, deliveries, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// RetainedPrimaryFiles returns surviving coverage for the original item and
// file generation. Re-matched or replaced files cannot inherit it.
func (d *DB) RetainedPrimaryFiles(ctx context.Context, itemID int64) ([]PrimaryCoverage, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT DISTINCT r.media_file_id, r.episode_id
		FROM retained_primary_files r JOIN media_files f ON f.id=r.media_file_id
		WHERE r.media_item_id=? AND f.media_item_id=r.media_item_id
		  AND f.copy_id IS NOT NULL AND f.file_generation=r.file_generation
		  AND f.quality_provenance<>'implausible'
		  AND NOT EXISTS (SELECT 1 FROM media_files original WHERE original.id=r.removed_file_id
		    AND original.file_generation=r.removed_file_generation)
		  AND (r.episode_id=0 OR EXISTS (
		    SELECT 1 FROM media_file_episodes e
		    WHERE e.media_file_id=f.id AND e.episode_id=r.episode_id))`, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var coverage []PrimaryCoverage
	for rows.Next() {
		var c PrimaryCoverage
		if err := rows.Scan(&c.FileID, &c.EpisodeID); err != nil {
			return nil, err
		}
		coverage = append(coverage, c)
	}
	return coverage, rows.Err()
}
