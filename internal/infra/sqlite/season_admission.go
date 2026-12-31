package sqlite

import (
	"context"
	"errors"
	"time"
)

// Season comparisons share one admission slot per allowance class (ADR 0024
// and its 2026-12-08 addendum). A comparison holds the slot from the moment
// it is started until it finishes, unless it let the slot go while waiting
// (slotReleased). A released comparison that is ready to go on and waits
// only for the slot (slotWaiting) goes before any comparison not yet
// started, and before later waiting ones, so it cannot be overtaken forever.

// seasonSlotBlocker is true when another season comparison keeps the row
// "jobs" out of the slot. Arguments: the claimant's manual flag (a manual
// comparison waits only behind manual ones) and whether the claimant is a
// released comparison resuming (it waits only behind earlier waiters).
const seasonSlotBlocker = `EXISTS (SELECT 1 FROM jobs h
	WHERE h.kind=jobs.kind AND h.id!=jobs.id AND h.state IN ('queued','leased')
		AND COALESCE(json_extract(h.payload,'$.started'),'0001-01-01T00:00:00Z')!='0001-01-01T00:00:00Z'
		AND (COALESCE(json_extract(h.payload,'$.slotReleased'),0)=0
			OR (COALESCE(json_extract(h.payload,'$.slotWaiting'),0)=1 AND (?=0 OR h.id<jobs.id)))
		AND (?=0 OR COALESCE(json_extract(h.payload,'$.manual'),0)=1)
		AND (json_type(h.payload,'$.replacementOrigin') IS NULL OR EXISTS (
			SELECT 1 FROM downloads origin
			WHERE origin.id=json_extract(h.payload,'$.replacementOrigin.downloadId')
				AND origin.generation_key=json_extract(h.payload,'$.replacementOrigin.generationKey')
				AND NOT EXISTS (SELECT 1 FROM download_dispositions x
					WHERE x.download_id=origin.id AND x.generation_key=origin.generation_key))))`

// SeasonSlotTaken reports whether another comparison keeps this one out of
// the admission slot. It is advisory, to skip work that would be wasted;
// ClaimSeasonSlot decides.
func (d *DB) SeasonSlotTaken(ctx context.Context, id int64, manual, resuming bool) (bool, error) {
	var taken bool
	err := d.R.QueryRowContext(ctx, `SELECT `+seasonSlotBlocker+` FROM jobs WHERE id=?`, resuming, manual, id).Scan(&taken)
	return taken, err
}

// SeasonWaiterAhead reports whether a comparison queued for the slot comes
// before this one, by priority and then age.
func (d *DB) SeasonWaiterAhead(ctx context.Context, id int64, reason string) (bool, error) {
	var ahead bool
	err := d.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs h WHERE h.kind=jobs.kind AND h.state='queued'
		AND substr(h.last_error,1,length(?))=? AND (h.priority<jobs.priority OR h.priority=jobs.priority AND h.id<jobs.id))
		FROM jobs WHERE id=?`, reason, reason, id).Scan(&ahead)
	return ahead, err
}

// WakeSeasonWaiter makes the next comparison waiting for the admission slot due
// at the given time: a released one ready to go on first, then by priority and
// age. It only ever brings a retry forward.
func (d *DB) WakeSeasonWaiter(ctx context.Context, kind, reason string, at time.Time) error {
	_, err := d.W.ExecContext(ctx, `UPDATE jobs SET run_after=? WHERE run_after>? AND id=(
		SELECT id FROM jobs WHERE kind=? AND state='queued' AND substr(last_error,1,length(?))=?
		ORDER BY COALESCE(json_extract(payload,'$.slotWaiting'),0) DESC, priority, id LIMIT 1)`,
		at.UnixMilli(), at.UnixMilli(), kind, reason, reason)
	return err
}

// ClaimSeasonSlot saves the checkpoint that takes the admission slot only if
// no other comparison keeps this one out, in one statement, so two workers
// cannot both take it. It reports false when the slot is taken; a lost lease
// is an error.
func (d *DB) ClaimSeasonSlot(ctx context.Context, id int64, owner, payload string, manualSpent bool, backgroundPriority int64, manual, resuming bool) (bool, error) {
	n, err := d.updateJobCheckpoint(ctx, id, owner, payload, manualSpent, backgroundPriority,
		` AND NOT `+seasonSlotBlocker, resuming, manual)
	if err != nil || n == 1 {
		return n == 1, err
	}
	var held bool
	if err = d.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs WHERE id=? AND state='leased' AND lease_owner=? AND lease_expires_at>?)`,
		id, owner, time.Now().UnixMilli()).Scan(&held); err != nil {
		return false, err
	}
	if !held {
		return false, errors.New("discovery lease lost")
	}
	return false, nil
}
