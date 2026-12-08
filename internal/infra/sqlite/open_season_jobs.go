package sqlite

import "context"

// OpenSeasonJob is a season comparison job still queued or running, with
// its item's title, for the read-only "open searches" projection.
type OpenSeasonJob struct {
	ID        int64
	State     string
	Priority  int64
	RunAfter  int64 // unix ms
	LastError string
	Payload   string
	Title     string
}

// OpenSeasonJobs lists open acquisition.season jobs, for one item or (itemID
// 0) all, in the order the queue leases them (priority, run_after, id).
func (d *DB) OpenSeasonJobs(ctx context.Context, kind string, itemID int64, limit int) ([]OpenSeasonJob, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT j.id, j.state, j.priority, j.run_after, j.last_error, j.payload, COALESCE(m.title,'')
 FROM jobs j LEFT JOIN media_items m ON m.id = json_extract(j.payload,'$.itemId')
 WHERE j.kind = ? AND j.state IN ('queued','leased') AND json_valid(j.payload)
   AND (? = 0 OR json_extract(j.payload,'$.itemId') = ?)
 ORDER BY j.priority, j.run_after, j.id LIMIT ?`, kind, itemID, itemID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []OpenSeasonJob
	for rows.Next() {
		var j OpenSeasonJob
		if err := rows.Scan(&j.ID, &j.State, &j.Priority, &j.RunAfter, &j.LastError, &j.Payload, &j.Title); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// notStarted matches a season checkpoint whose comparison has not started:
// Go writes the zero time, older payloads may omit it.
const notStarted = `COALESCE(json_extract(payload,'$.started'),'0001-01-01T00:00:00Z') LIKE '0001-01-01%'`

// QueuedSeasonJobsAhead counts not-yet-started queued season comparisons of
// the same class (manual or not) the queue would lease before this one. A
// manual comparison waits only behind manual ones (season_discovery.go).
func (d *DB) QueuedSeasonJobsAhead(ctx context.Context, kind string, manual bool, priority, runAfter, id int64) (int, error) {
	class := 0
	if manual {
		class = 1
	}
	var n int
	err := d.R.QueryRowContext(ctx, `SELECT count(*) FROM jobs
 WHERE kind = ? AND state = 'queued' AND json_valid(payload) AND `+notStarted+`
   AND COALESCE(json_extract(payload,'$.manual'),0) = ?
   AND (priority < ? OR (priority = ? AND (run_after < ? OR (run_after = ? AND id < ?))))`,
		kind, class, priority, priority, runAfter, runAfter, id).Scan(&n)
	return n, err
}
