package sqlite

import (
	"context"
	"time"
)

const itemsWithUnrequestedFilesQuery = `SELECT DISTINCT f.media_item_id FROM media_files f
 LEFT JOIN cinema_confirm_sweeps s ON s.media_item_id = f.media_item_id
 WHERE f.media_item_id > ? AND f.added_at < ?
   AND (s.swept_at IS NULL OR f.added_at > s.swept_at)
   AND NOT EXISTS (
     SELECT 1 FROM notifier_deliveries dl, json_each(dl.expected_files_json) j
      WHERE dl.media_item_id = f.media_item_id AND dl.media_item_id != 0
        AND dl.idempotency_key != ''
        AND json_extract(j.value, '$.path') = f.path)
 ORDER BY f.media_item_id LIMIT ?`

// ItemsWithUnrequestedFiles returns, in id order after afterID, up to limit
// items holding a library file that none of the item's Cinema
// sub-deliveries names as an expected file: files imported before deliveries
// were recorded, adopted by a scan, or added by hand. Those are exactly the
// files the status panel shows as "no scan request on record". A file added
// at or after addedBefore is left to the import that wrote it, and an item
// the sweep already asked about is skipped unless a file arrived since.
//
// The "dl.media_item_id != 0" term is what lets the correlated subquery use
// notifier_deliveries_item, a partial index (WHERE media_item_id != 0): the
// planner cannot infer it from the join. Without it every candidate file
// scanned every delivery — measured on a production library at 21 GB of
// reads and 5 s per call, every 15 minutes, to return no rows.
func (d *DB) ItemsWithUnrequestedFiles(ctx context.Context, afterID, addedBefore int64, limit int) ([]int64, error) {
	rows, err := d.R.QueryContext(ctx, itemsWithUnrequestedFilesQuery, afterID, addedBefore, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// MarkCinemaConfirmSwept records that the sweep asked about the item's files.
func (d *DB) MarkCinemaConfirmSwept(ctx context.Context, itemID int64, at time.Time) error {
	_, err := d.W.ExecContext(ctx, `INSERT INTO cinema_confirm_sweeps(media_item_id, swept_at) VALUES(?, ?)
 ON CONFLICT(media_item_id) DO UPDATE SET swept_at = excluded.swept_at`, itemID, at.UnixMilli())
	return err
}

// PendingCinemaRequests counts scan requests Cinema has not taken yet, so
// the sweep can hold off instead of queueing ahead of real imports.
func (d *DB) PendingCinemaRequests(ctx context.Context) (int, error) {
	var n int
	err := d.R.QueryRowContext(ctx, `SELECT count(*) FROM notifier_deliveries WHERE status = 'pending' AND idempotency_key != ''`).Scan(&n)
	return n, err
}
