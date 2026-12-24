package sqlite

import (
	"context"
	"database/sql"
	"time"
)

// Binge plan Runner priority storage (ADR 0033 §9; migration 0101). The
// reconcile pass keeps each target's wanted priority; acquisition brings the
// plan's Runner jobs in step with it.

// SetBingeTargetPriority records the Runner priority the plan wants for a
// live target's episode. It never bumps the target's revision: the worker
// and the reconcile pass never write this column through UpdateBingeTarget,
// so changing it can never make either one's write lose. It reports whether
// the stored value changed.
func (d *DB) SetBingeTargetPriority(ctx context.Context, planID int64, season, episode, priority int) (bool, error) {
	priority = BingePriority(priority)
	res, err := d.W.ExecContext(ctx, `UPDATE binge_targets SET priority = ?, updated_at = ?
 WHERE plan_id = ? AND season = ? AND episode = ? AND state NOT IN ('ready','retired') AND priority != ?`,
		priority, time.Now().UnixMilli(), planID, season, episode, priority)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// BingePriorityJob is a plan grab still in a client's queue whose priority
// Curator manages.
type BingePriorityJob struct {
	DownloadID  int64
	Generation  string
	PlanID      int64
	MediaItemID int64
	ClientID    int64
	Handle      string
	// Last is the priority Curator last set on the job.
	Last int
	// Next is the priority Curator was setting when its outcome was last
	// not recorded; nil when no change is in flight.
	Next *int
	// Wanted is the highest priority of the plan's live targets the grab
	// covers (its own, or for a season pack every live target of that
	// season); 0 when it covers none (the window moved past it, or the plan
	// stopped admitting or ended), so it goes back to the show's ordinary
	// priority.
	Wanted int
}

// BingePriorityJobs returns the plan grabs whose Runner priority Curator
// still manages (runner_priority set) and that are still in the client's
// queue with a handle: grabbed, submitted, downloading or held. A finished
// download has nothing left to order. planID 0 reads every plan's, ended
// plans included, so a reset that failed when a plan ended is retried.
func (d *DB) BingePriorityJobs(ctx context.Context, planID int64) ([]BingePriorityJob, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT o.download_id, o.generation, o.plan_id, dl.media_item_id, COALESCE(dl.client_id, 0),
 COALESCE(dl.handle, ''), o.runner_priority, o.runner_priority_next,
 COALESCE((SELECT MAX(t.priority) FROM binge_targets t WHERE t.plan_id = o.plan_id AND t.state NOT IN ('ready','retired')
   AND ((t.download_id = o.download_id AND t.download_generation = o.generation) OR (o.episode = 0 AND t.season = o.season))), 0)
 FROM binge_download_origins o JOIN downloads dl ON dl.id = o.download_id AND dl.generation_key = o.generation
 WHERE (? = 0 OR o.plan_id = ?) AND o.runner_priority IS NOT NULL AND dl.superseded = 0
   AND dl.state IN ('grabbed','submitting','downloading','held') AND COALESCE(dl.handle, '') != ''
 ORDER BY o.download_id`, planID, planID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []BingePriorityJob
	for rows.Next() {
		var j BingePriorityJob
		var next sql.NullInt64
		if err := rows.Scan(&j.DownloadID, &j.Generation, &j.PlanID, &j.MediaItemID, &j.ClientID, &j.Handle, &j.Last, &next, &j.Wanted); err != nil {
			return nil, err
		}
		if next.Valid {
			v := int(next.Int64)
			j.Next = &v
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ForgetFinishedBingePriorities clears the recorded priority of plan grabs
// no longer in flight (finished, failed, removed or superseded): nothing is
// left to order, and the priority pass then reads only live jobs through the
// partial index on runner_priority. It returns how many it cleared.
func (d *DB) ForgetFinishedBingePriorities(ctx context.Context) (int64, error) {
	res, err := d.W.ExecContext(ctx, `UPDATE binge_download_origins SET runner_priority = NULL, runner_priority_next = NULL
 WHERE runner_priority IS NOT NULL AND NOT EXISTS (SELECT 1 FROM downloads dl
   WHERE dl.id = binge_download_origins.download_id AND dl.generation_key = binge_download_origins.generation AND `+bingeInFlight+`)`)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// IntendBingeRunnerPriority records, before the request, the priority Curator
// is about to set on a plan grab's job, if the recorded one is still from. It
// reports whether it wrote.
func (d *DB) IntendBingeRunnerPriority(ctx context.Context, downloadID int64, generation string, from, next int) (bool, error) {
	res, err := d.W.ExecContext(ctx, `UPDATE binge_download_origins SET runner_priority_next = ?
 WHERE download_id = ? AND generation = ? AND runner_priority = ?`, next, downloadID, generation, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SetBingeRunnerPriority records the priority Curator set on a plan grab's
// job, if the recorded one is still from, and that no change is in flight;
// next nil releases the job for good (a person changed its priority by hand).
// It reports whether it wrote.
func (d *DB) SetBingeRunnerPriority(ctx context.Context, downloadID int64, generation string, from int, next *int) (bool, error) {
	var value sql.NullInt64
	if next != nil {
		value = sql.NullInt64{Int64: int64(*next), Valid: true}
	}
	res, err := d.W.ExecContext(ctx, `UPDATE binge_download_origins SET runner_priority = ?, runner_priority_next = NULL
 WHERE download_id = ? AND generation = ? AND runner_priority = ?`, value, downloadID, generation, from)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
