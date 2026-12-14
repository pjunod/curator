package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Offload (ADR 0028): the durable operation, its per-file journal, and the
// stored offloaded_at state on movies, seasons and episodes.

// ErrOffloadRequestConflict is a request id reused for a different request.
var ErrOffloadRequestConflict = errors.New("offload request id was already used for a different request")

// OffloadOperation is one offload_operations row.
type OffloadOperation struct {
	ID          string          `json:"operationId"`
	RequestID   string          `json:"requestId"`
	Fingerprint string          `json:"-"`
	State       string          `json:"state"`
	ItemID      int64           `json:"itemId"`
	Scope       string          `json:"scope"`
	Plan        json.RawMessage `json:"plan"`
	Result      json.RawMessage `json:"result"`
	FilesTotal  int             `json:"filesTotal"`
	BytesTotal  int64           `json:"bytesTotal"`
	BytesFreed  int64           `json:"bytesFreed"`
	LastError   string          `json:"lastError,omitempty"`
	CreatedAt   int64           `json:"createdAt"`
	UpdatedAt   int64           `json:"updatedAt"`
	DismissedAt int64           `json:"-"`
	// AfterWatchingRunID is the after-watching run that started it (0 = a
	// person did, from the Offload dialog).
	AfterWatchingRunID int64 `json:"afterWatchingRunId,omitempty"`
}

// OffloadOpen reports whether the operation still has work to do.
func OffloadOpen(state string) bool {
	switch state {
	case "queued", "deleting", "waiting", "retrying", "stopping":
		return true
	}
	return false
}

// OffloadWorking reports whether the operation is still deleting (stopping
// is open, but nothing more is deleted).
func OffloadWorking(state string) bool {
	return state != "queued" && state != "stopping" && OffloadOpen(state)
}

const offloadSelect = `SELECT operation_id,request_id,fingerprint,state,media_item_id,scope,plan,result,files_total,bytes_total,bytes_freed,last_error,created_at,updated_at,dismissed_at,after_watching_run_id FROM offload_operations`

func scanOffload(row rowScanner) (OffloadOperation, error) {
	var op OffloadOperation
	var plan, result string
	err := row.Scan(&op.ID, &op.RequestID, &op.Fingerprint, &op.State, &op.ItemID, &op.Scope, &plan, &result,
		&op.FilesTotal, &op.BytesTotal, &op.BytesFreed, &op.LastError, &op.CreatedAt, &op.UpdatedAt, &op.DismissedAt, &op.AfterWatchingRunID)
	op.Plan, op.Result = json.RawMessage(plan), json.RawMessage(result)
	return op, err
}

// OffloadFile is one journaled file: a library media file, a sidecar or an
// untracked subtitle beside it.
type OffloadFile struct {
	UnlinkStarted bool   `json:"-"`
	Path          string `json:"path"`
	Kind          string `json:"kind"` // media | sidecar
	FileID        int64  `json:"fileId,omitempty"`
	Size          int64  `json:"size"`
	State         string `json:"state"` // pending | deleted | failed
	Error         string `json:"error,omitempty"`
}

// OffloadRecord is everything the one transaction that starts an Offload
// writes: the operation and its file list, the offloaded state, and the
// operation-keyed sub-deliveries for Cinema.
type OffloadRecord struct {
	Op    OffloadOperation
	Files []OffloadFile
	// Movie sets the movie row's state; Seasons and Episodes the series'.
	Movie bool
	// Whole records the item-scope intent of a series (media_items.offloaded_at):
	// a season that appears later arrives unmonitored (ADR 0028).
	Whole    bool
	Seasons  []int
	Episodes []int64
	Outbox   []OutboxWrite
	Revision OffloadRevision
}

type OffloadRevision struct {
	Item, Shared int64
	Recipients   string
}

const offloadRevisionSQL = `SELECT COALESCE((SELECT revision FROM lifecycle_item_revision WHERE media_item_id=?),0),
	revision, (SELECT json_group_array(json_array(id,name,settings,features)) FROM
	 (SELECT id,name,settings,features FROM notifiers WHERE type='plurx' AND enabled=1 AND on_import=1 ORDER BY id))
	FROM lifecycle_shared_revision WHERE id=1`

func scanOffloadRevision(row rowScanner) (OffloadRevision, error) {
	var revision OffloadRevision
	err := row.Scan(&revision.Item, &revision.Shared, &revision.Recipients)
	return revision, err
}

func (d *DB) OffloadRevision(ctx context.Context, itemID int64) (OffloadRevision, error) {
	return scanOffloadRevision(d.R.QueryRowContext(ctx, offloadRevisionSQL, itemID))
}

// CreateOffloadOperation records an operation and sets what it offloads, in
// one transaction. The same request id with the same fingerprint returns the
// stored operation (existing true); with another it is
// ErrOffloadRequestConflict.
func (d *DB) CreateOffloadOperation(ctx context.Context, rec OffloadRecord) (OffloadOperation, bool, error) {
	return d.createOffloadOperation(ctx, rec, false)
}

// LinkEquivalentOffload recognizes a reviewed scope even after its writer has
// applied the flags that make the original preview unavailable.
func (d *DB) LinkEquivalentOffload(ctx context.Context, itemID int64, requestID, fingerprint string) (OffloadOperation, error) {
	rec := OffloadRecord{Op: OffloadOperation{ItemID: itemID, RequestID: requestID, Fingerprint: fingerprint, State: "queued"}}
	op, _, err := d.createOffloadOperation(ctx, rec, true)
	return op, err
}

func (d *DB) createOffloadOperation(ctx context.Context, rec OffloadRecord, linkOnly bool) (OffloadOperation, bool, error) {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return rec.Op, false, err
	}
	defer func() { _ = tx.Rollback() }()
	stored, err := scanOffload(tx.QueryRowContext(ctx, offloadSelect+` WHERE request_id=? OR operation_id=(SELECT operation_id FROM offload_request_aliases WHERE request_id=?)`, rec.Op.RequestID, rec.Op.RequestID))
	if err == nil {
		if stored.ItemID != rec.Op.ItemID || stored.Fingerprint != rec.Op.Fingerprint {
			return rec.Op, false, ErrOffloadRequestConflict
		}
		return stored, true, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return rec.Op, false, err
	}
	if rec.Op.State == "queued" {
		stored, err = scanOffload(tx.QueryRowContext(ctx, offloadSelect+` WHERE media_item_id=? AND fingerprint=? AND state IN ('queued','deleting','waiting','retrying') LIMIT 1`,
			rec.Op.ItemID, rec.Op.Fingerprint))
		if err == nil {
			if _, err := tx.ExecContext(ctx, `INSERT INTO offload_request_aliases(request_id,operation_id) VALUES(?,?)`, rec.Op.RequestID, stored.ID); err != nil {
				return rec.Op, false, err
			}
			return stored, true, tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return rec.Op, false, err
		}
	}
	if linkOnly {
		return rec.Op, false, ErrNotFound
	}
	now := time.Now().UnixMilli()
	op := rec.Op
	op.CreatedAt, op.UpdatedAt = now, now
	if len(op.Plan) == 0 {
		op.Plan = json.RawMessage(`{}`)
	}
	if len(op.Result) == 0 {
		op.Result = json.RawMessage(`{}`)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO offload_operations(operation_id,request_id,fingerprint,state,media_item_id,scope,plan,result,files_total,bytes_total,bytes_freed,last_error,created_at,updated_at,after_watching_run_id)
		VALUES(?,?,?,?,?,?,?,?,?,?,0,'',?,?,?)`,
		op.ID, op.RequestID, op.Fingerprint, op.State, op.ItemID, op.Scope, string(op.Plan), string(op.Result), op.FilesTotal, op.BytesTotal, now, now, op.AfterWatchingRunID); err != nil {
		return op, false, err
	}
	for _, f := range rec.Files {
		if _, err = tx.ExecContext(ctx, `INSERT INTO offload_operation_files(operation_id,path,kind,file_id,size,state) VALUES(?,?,?,?,?,'pending')`,
			op.ID, f.Path, f.Kind, f.FileID, f.Size); err != nil {
			return op, false, err
		}
	}
	if op.State != "queued" {
		if err := applyOffloadTx(ctx, tx, rec, now); err != nil {
			return op, false, err
		}
	}
	return op, false, tx.Commit()
}

// ActivateOffload commits all effects of a queued operation before its first delete.
func (d *DB) ActivateOffload(ctx context.Context, rec OffloadRecord) (bool, error) {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	revision, err := scanOffloadRevision(tx.QueryRowContext(ctx, offloadRevisionSQL, rec.Op.ItemID))
	if err != nil || revision != rec.Revision {
		return false, err
	}
	now := time.Now().UnixMilli()
	res, err := tx.ExecContext(ctx, `UPDATE offload_operations SET state='deleting',last_error='',updated_at=?
		WHERE operation_id=? AND state='queued'
		AND NOT EXISTS (SELECT 1 FROM offload_operations prior
			WHERE prior.media_item_id=offload_operations.media_item_id AND
			(prior.state IN ('deleting','waiting','retrying','stopping') OR
			 (prior.state='queued' AND prior.rowid<offload_operations.rowid)))`, now, rec.Op.ID)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return false, nil
	}
	if err := applyOffloadTx(ctx, tx, rec, now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func applyOffloadTx(ctx context.Context, tx *sql.Tx, rec OffloadRecord, now int64) error {
	if rec.Movie || rec.Whole {
		if _, err := tx.ExecContext(ctx, `UPDATE media_items SET offloaded_at=? WHERE id=?`, now, rec.Op.ItemID); err != nil {
			return err
		}
	}
	for _, n := range rec.Seasons {
		if _, err := tx.ExecContext(ctx, `UPDATE seasons SET offloaded_at=? WHERE media_item_id=? AND number=?`, now, rec.Op.ItemID, n); err != nil {
			return err
		}
	}
	for _, id := range rec.Episodes {
		if _, err := tx.ExecContext(ctx, `UPDATE episodes SET offloaded_at=? WHERE id=? AND media_item_id=?`, now, id, rec.Op.ItemID); err != nil {
			return err
		}
	}
	if err := insertOutboxTx(ctx, tx, rec.Outbox, now); err != nil {
		return err
	}
	return nil
}

// SetQueuedOffloadReason records a temporary blocker without committing effects.
func (d *DB) SetQueuedOffloadReason(ctx context.Context, id, reason string) error {
	_, err := d.W.ExecContext(ctx, `UPDATE offload_operations SET last_error=?,updated_at=? WHERE operation_id=? AND state='queued'`, reason, time.Now().UnixMilli(), id)
	return err
}

// ReviewQueuedOffload ends a queued intent whose confirmed inputs changed.
func (d *DB) ReviewQueuedOffload(ctx context.Context, id, reason string) error {
	_, err := d.W.ExecContext(ctx, `UPDATE offload_operations SET state='needs_review',last_error=?,updated_at=? WHERE operation_id=? AND state='queued'`, reason, time.Now().UnixMilli(), id)
	return err
}

// GetOffloadOperation returns one operation or ErrNotFound.
func (d *DB) GetOffloadOperation(ctx context.Context, id string) (OffloadOperation, error) {
	op, err := scanOffload(d.R.QueryRowContext(ctx, offloadSelect+` WHERE operation_id=?`, id))
	return op, wrapNotFound(err)
}

// OffloadOperationByRequest returns the operation a request id started.
func (d *DB) OffloadOperationByRequest(ctx context.Context, requestID string) (OffloadOperation, error) {
	op, err := scanOffload(d.R.QueryRowContext(ctx, offloadSelect+` WHERE request_id=? OR operation_id=(SELECT operation_id FROM offload_request_aliases WHERE request_id=?)`, requestID, requestID))
	return op, wrapNotFound(err)
}

// OpenOffloadOperations lists every operation with deletes still to do,
// oldest first: what a restart resumes.
func (d *DB) OpenOffloadOperations(ctx context.Context) ([]OffloadOperation, error) {
	rows, err := d.R.QueryContext(ctx, offloadSelect+` WHERE state IN ('queued','deleting','waiting','retrying','stopping') ORDER BY state='queued', rowid`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []OffloadOperation
	for rows.Next() {
		op, err := scanOffload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// ListOffloadFiles is an operation's journal in path order.
func (d *DB) ListOffloadFiles(ctx context.Context, id string) ([]OffloadFile, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT path,kind,file_id,size,state,error,unlink_started FROM offload_operation_files WHERE operation_id=? ORDER BY kind, path`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []OffloadFile
	for rows.Next() {
		var f OffloadFile
		if err := rows.Scan(&f.Path, &f.Kind, &f.FileID, &f.Size, &f.State, &f.Error, &f.UnlinkStarted); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// SetOffloadState moves an open operation between its working states
// (deleting, waiting, retrying), recording why. A finished or stopped
// operation never moves again.
func (d *DB) SetOffloadState(ctx context.Context, id, state, lastError string) error {
	_, err := d.W.ExecContext(ctx, `UPDATE offload_operations SET state=?,last_error=?,updated_at=? WHERE operation_id=? AND state IN ('deleting','waiting','retrying')`,
		state, lastError, time.Now().UnixMilli(), id)
	return err
}

// MarkOffloadFile records one file's outcome and, for a deleted file, adds
// the bytes it actually released (freed: 0 for a file that was already gone or
// has other hard links) to what the operation freed.
func (d *DB) MarkOffloadFile(ctx context.Context, id, path, state, errMsg string, freed int64) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var size int64
	var was string
	if err := tx.QueryRowContext(ctx, `SELECT size,state FROM offload_operation_files WHERE operation_id=? AND path=?`, id, path).Scan(&size, &was); err != nil {
		return wrapNotFound(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE offload_operation_files SET state=?,error=? WHERE operation_id=? AND path=?`, state, errMsg, id, path); err != nil {
		return err
	}
	if state == "deleted" && was != "deleted" {
		if _, err := tx.ExecContext(ctx, `UPDATE offload_operations SET bytes_freed=bytes_freed+?,updated_at=? WHERE operation_id=?`, freed, time.Now().UnixMilli(), id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// BeginOffloadUnlink persists the crash-recovery boundary before a delete.
func (d *DB) BeginOffloadUnlink(ctx context.Context, id, path string) (bool, error) {
	res, err := d.W.ExecContext(ctx, `UPDATE offload_operation_files SET unlink_started=1
		WHERE operation_id=? AND path=? AND state!='deleted' AND EXISTS (
		 SELECT 1 FROM offload_operations WHERE operation_id=? AND state IN ('deleting','waiting','retrying')
		)`, id, path, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RecordOffloadFileRemoved retires the exact library generation and its
// operation journal together. An already retired row is an idempotent replay.
func (d *DB) RecordOffloadFileRemoved(ctx context.Context, itemID int64, id string, file OffloadFile, generation string, freed int64) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE offload_operation_files SET state='deleted',error=''
		WHERE operation_id=? AND path=? AND file_id=? AND state!='deleted'`, id, file.Path, file.FileID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	if file.Kind == "media" && file.FileID != 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM media_files WHERE id=? AND media_item_id=? AND path=? AND file_generation=?`,
			file.FileID, itemID, file.Path, generation); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE offload_operations SET bytes_freed=bytes_freed+?,updated_at=? WHERE operation_id=?`,
		freed, time.Now().UnixMilli(), id); err != nil {
		return err
	}
	return tx.Commit()
}

// CompleteOffload ends an operation with its result and writes the
// `offloaded` history event in the same transaction.
func (d *DB) CompleteOffload(ctx context.Context, id string, result json.RawMessage, h HistoryWrite) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	res, err := tx.ExecContext(ctx, `UPDATE offload_operations SET state='complete',last_error='',result=?,updated_at=? WHERE operation_id=? AND state IN ('deleting','waiting','retrying')`, string(result), now, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return tx.Commit() // already ended: nothing more to write
	}
	// The files are gone: Cinema is told now, not before (a path it still
	// finds would be answered present).
	if _, err := tx.ExecContext(ctx, `UPDATE notifier_deliveries SET next_at=?,updated_at=? WHERE operation_id=? AND status='pending' AND next_at>=?`, now, now, id, holdUntil); err != nil {
		return err
	}
	if err := insertHistoryTx(ctx, d.Write.WithTx(tx), h, now); err != nil {
		return err
	}
	return tx.Commit()
}

// RequestStopOffload moves a working operation to stopping and reports
// whether it did (false: already stopping or ended). Nothing else changes: the
// worker finishes the stop (FinishStopOffload) once the runner is out.
func (d *DB) RequestStopOffload(ctx context.Context, id string) (bool, error) {
	res, err := d.W.ExecContext(ctx, `UPDATE offload_operations SET state=CASE state WHEN 'queued' THEN 'cancelled' ELSE 'stopping' END,last_error='',updated_at=? WHERE operation_id=? AND state IN ('queued','deleting','waiting','retrying')`,
		time.Now().UnixMilli(), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// Automatic offloaders (binge plans, ADR 0033 §5) name their requests with
// a reserved prefix. An operation can carry several request ids: its own and
// the aliases of equivalent requests that joined it (createOffloadOperation).

// offloadRequestedAs: some request of the operation, its own id or an alias,
// starts with the first argument (passed twice).
const offloadRequestedAs = `(substr(request_id,1,length(?))=? OR operation_id IN
 (SELECT operation_id FROM offload_request_aliases WHERE substr(request_id,1,length(?))=?))`

// offloadOnlyRequestedAs: the operation's own id starts with the first
// argument and no request outside the second argument (the reserved prefix)
// joined it, so no person also asked for it (arguments: prefix, prefix,
// owner, owner).
const offloadOnlyRequestedAs = `substr(request_id,1,length(?))=? AND NOT EXISTS (SELECT 1 FROM offload_request_aliases a
 WHERE a.operation_id=offload_operations.operation_id AND substr(a.request_id,1,length(?))<>?)`

// OffloadsOpenRequestedAs reports whether any operation requested under an
// id starting with prefix (its own or an alias) is still open.
func (d *DB) OffloadsOpenRequestedAs(ctx context.Context, prefix string) (bool, error) {
	var open bool
	err := d.R.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM offload_operations
		WHERE state IN ('queued','deleting','waiting','retrying','stopping') AND `+offloadRequestedAs+`)`,
		prefix, prefix, prefix, prefix).Scan(&open)
	return open, err
}

// LatestOffloadRequestedAs is the newest operation requested under an id
// starting with prefix, its own or an alias.
func (d *DB) LatestOffloadRequestedAs(ctx context.Context, prefix string) (OffloadOperation, error) {
	op, err := scanOffload(d.R.QueryRowContext(ctx, offloadSelect+` WHERE `+offloadRequestedAs+` ORDER BY created_at DESC, rowid DESC LIMIT 1`,
		prefix, prefix, prefix, prefix))
	return op, wrapNotFound(err)
}

// QueuedOffloadsOnlyRequestedAs lists the queued operations whose own id
// starts with prefix and that no request outside owner joined.
func (d *DB) QueuedOffloadsOnlyRequestedAs(ctx context.Context, prefix, owner string) ([]OffloadOperation, error) {
	rows, err := d.R.QueryContext(ctx, offloadSelect+` WHERE state='queued' AND `+offloadOnlyRequestedAs+` ORDER BY rowid`,
		prefix, prefix, owner, owner)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []OffloadOperation
	for rows.Next() {
		op, err := scanOffload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// OffloadOnlyRequestedAs reports whether the operation's own id starts with
// prefix and no request outside owner joined it.
func (d *DB) OffloadOnlyRequestedAs(ctx context.Context, id, prefix, owner string) (bool, error) {
	var only bool
	err := d.R.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM offload_operations WHERE operation_id=? AND `+offloadOnlyRequestedAs+`)`,
		id, prefix, prefix, owner, owner).Scan(&only)
	return only, err
}

// CancelOffloadsOnlyRequestedAs cancels, with reason, the operations whose
// own id starts with prefix, that no request outside owner joined, and that
// are queued (or, with review, waiting for review), and reports how many.
// Neither has deleted anything or marked anything offloaded, as
// RequestStopOffload's cancel of a queued operation; one already working is
// left to finish, and one a person also asked for is left alone.
func (d *DB) CancelOffloadsOnlyRequestedAs(ctx context.Context, prefix, owner, reason string, review bool) (int64, error) {
	states := `('queued')`
	if review {
		states = `('queued','needs_review')`
	}
	res, err := d.W.ExecContext(ctx, `UPDATE offload_operations SET state='cancelled',last_error=?,updated_at=?
		WHERE state IN `+states+` AND `+offloadOnlyRequestedAs, reason, time.Now().UnixMilli(), prefix, prefix, owner, owner)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// OffloadStop is what finishing a Stop writes, in one transaction.
type OffloadStop struct {
	Result json.RawMessage
	// ClearItem un-offloads the movie row (or a series' whole-show intent)
	// even when it has no file: nothing of it was deleted.
	ClearItem bool
	// Fileless are in-scope episodes that had no file at plan time: nothing
	// of them was deleted, so Stop un-offloads them.
	Fileless []int64
	Episodes []int64
	Seasons  []int
	// History is the `offloaded` event for what was deleted (nil: nothing).
	History *HistoryWrite
	// Keep is Cinema's narrowed outbox (what was deleted); every other
	// unconfirmed sub-delivery of the operation is cancelled.
	Keep []OutboxWrite
}

// FinishStopOffload ends a stopping operation as cancelled: it clears the
// offloaded state of everything that still has a file (and of what nothing was
// deleted for), writes the history and rewrites the Cinema outbox, in one
// transaction. It reports whether it ended it (false: not stopping).
func (d *DB) FinishStopOffload(ctx context.Context, id string, st OffloadStop) (bool, error) {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	var itemID int64
	if err := tx.QueryRowContext(ctx, `SELECT media_item_id FROM offload_operations WHERE operation_id=? AND state='stopping'`, id).Scan(&itemID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE offload_operations SET state='cancelled',last_error='',result=?,updated_at=? WHERE operation_id=?`, string(st.Result), now, id); err != nil {
		return false, err
	}
	clearItem := 0
	if st.ClearItem {
		clearItem = 1
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE media_items SET offloaded_at=0 WHERE id=? AND offloaded_at!=0 AND ?`, []any{itemID, clearItem}},
		{`UPDATE episodes SET offloaded_at=0 WHERE media_item_id=? AND offloaded_at!=0 AND id IN (` + idList(st.Episodes) + `) AND (id IN (` + idList(st.Fileless) + `) OR EXISTS (SELECT 1 FROM media_file_episodes l WHERE l.episode_id=episodes.id))`, []any{itemID}},
		{`UPDATE seasons SET offloaded_at=0 WHERE media_item_id=? AND offloaded_at!=0 AND number IN (` + intList(st.Seasons) + `)
			AND NOT EXISTS (SELECT 1 FROM episodes e WHERE e.media_item_id=seasons.media_item_id AND e.season_number=seasons.number AND e.offloaded_at!=0)`, []any{itemID}},
	} {
		if _, err := tx.ExecContext(ctx, q.sql, q.args...); err != nil {
			return false, err
		}
	}
	if st.History != nil {
		if err := insertHistoryTx(ctx, d.Write.WithTx(tx), *st.History, now); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE notifier_deliveries SET status='failed',last_error='cancelled: the offload was stopped',next_at=0,updated_at=? WHERE operation_id=? AND status='pending'`, now, id); err != nil {
		return false, err
	}
	for i := range st.Keep {
		st.Keep[i].Hold = false
	}
	if err := insertOutboxTx(ctx, tx, st.Keep, now); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// FailOffload ends an operation that cannot run (an unreadable plan).
func (d *DB) FailOffload(ctx context.Context, id, reason string) error {
	_, err := d.W.ExecContext(ctx, `UPDATE offload_operations SET state='failed',last_error=?,updated_at=? WHERE operation_id=? AND state IN ('deleting','waiting','retrying')`, reason, time.Now().UnixMilli(), id)
	return err
}

// OpenOffloadForItem is the newest operation with deletes still to do on the
// item ("" when there is none).
func (d *DB) OpenOffloadForItem(ctx context.Context, itemID int64) (string, error) {
	var id string
	err := d.R.QueryRowContext(ctx, `SELECT operation_id FROM offload_operations WHERE media_item_id=? AND state IN ('deleting','waiting','retrying','stopping') ORDER BY created_at DESC LIMIT 1`, itemID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// LatestEndedOffloadForItem is the newest finished operation (complete,
// cancelled or failed) on the item, not dismissed, ended since `since`.
func (d *DB) LatestEndedOffloadForItem(ctx context.Context, itemID, since int64) (OffloadOperation, bool, error) {
	op, err := scanOffload(d.R.QueryRowContext(ctx, offloadSelect+` WHERE media_item_id=? AND state IN ('complete','cancelled','failed','needs_review') AND dismissed_at=0 AND updated_at>=? ORDER BY created_at DESC LIMIT 1`, itemID, since))
	if errors.Is(err, sql.ErrNoRows) {
		return OffloadOperation{}, false, nil
	}
	return op, err == nil, err
}

// DismissOffload hides a finished operation from the status panel.
func (d *DB) DismissOffload(ctx context.Context, id string) (bool, error) {
	res, err := d.W.ExecContext(ctx, `UPDATE offload_operations SET dismissed_at=? WHERE operation_id=? AND state IN ('complete','cancelled','failed','needs_review')`, time.Now().UnixMilli(), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// OffloadedScope is the offloaded state inside one item that a Re-acquire (or
// the status panel) reads: the movie row, seasons and episodes still offloaded.
type OffloadedScope struct {
	Movie    bool
	Seasons  []int
	Episodes []int64
}

// ClearOffloaded clears the offloaded state inside a scope and monitors what
// it clears (Re-acquire, ADR 0028). Scope: movie (the movie row), whole (every
// season and episode of the series), season (that season and its episodes),
// episode (that episode). It returns what it cleared.
func (d *DB) ClearOffloaded(ctx context.Context, itemID int64, scope string, season int, episodeID int64) (OffloadedScope, error) {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return OffloadedScope{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var out OffloadedScope
	collect := func(q string, args ...any) ([]int64, error) {
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		return ids, rows.Err()
	}
	switch scope {
	case "movie":
		res, err := tx.ExecContext(ctx, `UPDATE media_items SET offloaded_at=0,monitored=1 WHERE id=? AND offloaded_at!=0`, itemID)
		if err != nil {
			return out, err
		}
		n, _ := res.RowsAffected()
		out.Movie = n == 1
		if !out.Movie {
			if _, err := tx.ExecContext(ctx, `UPDATE media_items SET monitored=1 WHERE id=?`, itemID); err != nil {
				return out, err
			}
		}
	case "whole", "season":
		// Any re-acquire ends the stored whole-show intent.
		if _, err := tx.ExecContext(ctx, `UPDATE media_items SET offloaded_at=0 WHERE id=? AND offloaded_at!=0`, itemID); err != nil {
			return out, err
		}
		cond, args := ``, []any{itemID}
		if scope == "season" {
			cond, args = ` AND season_number=?`, append(args, season)
		}
		eps, err := collect(`SELECT id FROM episodes WHERE media_item_id=? AND offloaded_at!=0`+cond, args...)
		if err != nil {
			return out, err
		}
		out.Episodes = eps
		scond := ``
		if scope == "season" {
			scond = ` AND number=?`
		}
		rows, err := tx.QueryContext(ctx, `SELECT number FROM seasons WHERE media_item_id=? AND offloaded_at!=0`+scond, args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var n int
			if err := rows.Scan(&n); err != nil {
				_ = rows.Close()
				return out, err
			}
			out.Seasons = append(out.Seasons, n)
		}
		if err := rows.Close(); err != nil {
			return out, err
		}
		// Only what was offloaded comes back, and comes back monitored; a
		// special (season 0) stays as the person had it.
		if _, err := tx.ExecContext(ctx, `UPDATE episodes SET offloaded_at=0,monitored=CASE WHEN season_number=0 THEN monitored ELSE 1 END WHERE media_item_id=? AND offloaded_at!=0`+cond, args...); err != nil {
			return out, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE seasons SET offloaded_at=0 WHERE media_item_id=? AND offloaded_at!=0`+scond, args...); err != nil {
			return out, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE seasons SET monitored=1 WHERE media_item_id=? AND number!=0`+scond+` AND (number IN (SELECT season_number FROM episodes WHERE media_item_id=seasons.media_item_id AND id IN (`+idList(out.Episodes)+`)) OR number IN (`+intList(out.Seasons)+`))`, args...); err != nil {
			return out, err
		}
		if len(out.Episodes) > 0 || len(out.Seasons) > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE media_items SET monitored=1 WHERE id=?`, itemID); err != nil {
				return out, err
			}
		}
	case "episode":
		if _, err := tx.ExecContext(ctx, `UPDATE media_items SET offloaded_at=0 WHERE id=? AND offloaded_at!=0`, itemID); err != nil {
			return out, err
		}
		var sn int
		if err := tx.QueryRowContext(ctx, `SELECT season_number FROM episodes WHERE id=? AND media_item_id=?`, episodeID, itemID).Scan(&sn); err != nil {
			return out, wrapNotFound(err)
		}
		res, err := tx.ExecContext(ctx, `UPDATE episodes SET offloaded_at=0,monitored=1 WHERE id=?`, episodeID)
		if err != nil {
			return out, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			out.Episodes = []int64{episodeID}
		}
		// The season keeps its own flag until no episode of it is offloaded.
		if _, err := tx.ExecContext(ctx, `UPDATE seasons SET offloaded_at=0 WHERE media_item_id=? AND number=? AND offloaded_at!=0
			AND NOT EXISTS (SELECT 1 FROM episodes e WHERE e.media_item_id=seasons.media_item_id AND e.season_number=seasons.number AND e.offloaded_at!=0)`, itemID, sn); err != nil {
			return out, err
		}
		if sn != 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE seasons SET monitored=1 WHERE media_item_id=? AND number=?`, itemID, sn); err != nil {
				return out, err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE media_items SET monitored=1 WHERE id=?`, itemID); err != nil {
			return out, err
		}
	default:
		return out, fmt.Errorf("unknown offload scope %q", scope)
	}
	return out, tx.Commit()
}

// OffloadedItems lists the item ids that have any offloaded state: the movie
// row, a season or an episode (the library filter and pills read this).
func (d *DB) OffloadedItems(ctx context.Context) (map[int64]bool, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT id FROM media_items WHERE offloaded_at!=0
		UNION SELECT media_item_id FROM seasons WHERE offloaded_at!=0
		UNION SELECT media_item_id FROM episodes WHERE offloaded_at!=0`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// PendingOffloadOperationsForItem lists the operations on an item that still
// have an unconfirmed Cinema sub-delivery, with their plans (Re-acquire cancels
// the ones that overlap its scope).
func (d *DB) PendingOffloadOperationsForItem(ctx context.Context, itemID int64) ([]OffloadOperation, error) {
	rows, err := d.R.QueryContext(ctx, offloadSelect+` WHERE media_item_id=? AND operation_id IN (SELECT operation_id FROM notifier_deliveries WHERE operation_id!='' AND status='pending' AND event IN ('offload','moved'))`, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []OffloadOperation
	for rows.Next() {
		op, err := scanOffload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// RewriteOffloadOutbox narrows a finished operation's unconfirmed
// sub-deliveries (Re-acquire of part of its scope): every pending row of the
// operation is cancelled with why, and the rows in keep (same keys: a new
// attempt with the shorter path list) take their place. An empty keep
// cancels them all.
func (d *DB) RewriteOffloadOutbox(ctx context.Context, operationID, why string, keep []OutboxWrite) error {
	return d.RewriteOffloadOutboxExcluding(ctx, operationID, why, keep, nil)
}
func (d *DB) RewriteOffloadOutboxExcluding(ctx context.Context, operationID, why string, keep []OutboxWrite, excluded []string) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, path := range excluded {
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO household_offload_exclusions(operation_id,path) VALUES(?,?)`, operationID, path); err != nil {
			return err
		}
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE notifier_deliveries SET status='failed',last_error=?,next_at=0,updated_at=? WHERE operation_id=? AND status='pending' AND event IN ('offload','moved')`, why, now, operationID); err != nil {
		return err
	}
	for i := range keep {
		keep[i].Hold = false
	}
	if err := insertOutboxTx(ctx, tx, keep, now); err != nil {
		return err
	}
	return tx.Commit()
}

func idList(ids []int64) string {
	if len(ids) == 0 {
		return "-1"
	}
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprint(id)
	}
	return strings.Join(parts, ",")
}

func intList(ns []int) string {
	if len(ns) == 0 {
		return "-1"
	}
	parts := make([]string, len(ns))
	for i, n := range ns {
		parts[i] = fmt.Sprint(n)
	}
	return strings.Join(parts, ",")
}

func (d *DB) HouseholdOffloadExclusions(ctx context.Context, id string) (map[string]bool, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT path FROM household_offload_exclusions WHERE operation_id=?`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var path string
		if err = rows.Scan(&path); err != nil {
			return nil, err
		}
		out[path] = true
	}
	return out, rows.Err()
}

// OffloadOperationsForItem lists open and recent undismissed operations.
func (d *DB) OffloadOperationsForItem(ctx context.Context, itemID, since int64) ([]OffloadOperation, error) {
	return d.listOffloadOperations(ctx, `WHERE media_item_id=? AND dismissed_at=0
		AND (state IN ('queued','deleting','waiting','retrying','stopping') OR updated_at>=?) ORDER BY rowid`, itemID, since)
}

// ActiveOffloadsForItem lists confirmed intents and active writers.
func (d *DB) ActiveOffloadsForItem(ctx context.Context, itemID int64) ([]OffloadOperation, error) {
	return d.listOffloadOperations(ctx, `WHERE media_item_id=? AND state IN ('queued','deleting','waiting','retrying','stopping') ORDER BY rowid`, itemID)
}

func (d *DB) listOffloadOperations(ctx context.Context, filter string, args ...any) ([]OffloadOperation, error) {
	rows, err := d.R.QueryContext(ctx, offloadSelect+" "+filter, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ops []OffloadOperation
	for rows.Next() {
		op, err := scanOffload(rows)
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	return ops, rows.Err()
}

// HeadOffloadForItem returns the active writer or first confirmed intent.
func (d *DB) HeadOffloadForItem(ctx context.Context, itemID int64) (string, error) {
	var id string
	err := d.R.QueryRowContext(ctx, `SELECT operation_id FROM offload_operations WHERE media_item_id=?
		AND state IN ('queued','deleting','waiting','retrying','stopping') ORDER BY state='queued', rowid LIMIT 1`, itemID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}
