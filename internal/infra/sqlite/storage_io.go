package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Disk-aware storage work (ADR 0032): per-store device and limits, the
// after-watching rules and their runs.

// StoreSettings is what a library store (root folder) declares about its
// device and limits. Nil limits mean "auto" (see migration 0096).
type StoreSettings struct {
	RootID            int64  `json:"rootId"`
	DeviceID          string `json:"deviceId"`
	DeviceKind        string `json:"deviceKind"`
	FreeFloorBytes    *int64 `json:"freeFloorBytes"`
	ImportConcurrency *int   `json:"importConcurrency"`
}

// ListStoreSettings returns every root's settings, keyed by root id.
func (d *DB) ListStoreSettings(ctx context.Context) (map[int64]StoreSettings, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT id, device_id, device_kind, free_floor_bytes, import_concurrency FROM root_folders`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]StoreSettings{}
	for rows.Next() {
		var s StoreSettings
		var floor, conc sql.NullInt64
		if err := rows.Scan(&s.RootID, &s.DeviceID, &s.DeviceKind, &floor, &conc); err != nil {
			return nil, err
		}
		if floor.Valid {
			v := floor.Int64
			s.FreeFloorBytes = &v
		}
		if conc.Valid {
			v := int(conc.Int64)
			s.ImportConcurrency = &v
		}
		out[s.RootID] = s
	}
	return out, rows.Err()
}

// SetStoreSettings replaces one root's settings; ErrNotFound if no such root.
func (d *DB) SetStoreSettings(ctx context.Context, s StoreSettings) error {
	var floor, conc any
	if s.FreeFloorBytes != nil {
		floor = *s.FreeFloorBytes
	}
	if s.ImportConcurrency != nil {
		conc = *s.ImportConcurrency
	}
	res, err := d.W.ExecContext(ctx, `UPDATE root_folders SET device_id=?, device_kind=?, free_floor_bytes=?, import_concurrency=? WHERE id=?`,
		s.DeviceID, s.DeviceKind, floor, conc, s.RootID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// AfterWatchingRule is one show's "Keep the last N watched episodes|seasons".
type AfterWatchingRule struct {
	ItemID         int64    `json:"itemId"`
	Mode           string   `json:"mode"` // episodes | seasons
	Keep           int      `json:"keep"`
	Watchers       string   `json:"watchers"` // anyone | everyone | chosen
	ChosenUsers    []string `json:"chosenUsers"`
	WaitDays       int      `json:"waitDays"`
	AcknowledgedAt int64    `json:"acknowledgedAt"`
	CreatedAt      int64    `json:"createdAt"`
	UpdatedAt      int64    `json:"updatedAt"`
}

const ruleSelect = `SELECT media_item_id, mode, keep, watchers, chosen_users, wait_days, acknowledged_at, created_at, updated_at FROM after_watching_rules`

func scanRule(row rowScanner) (AfterWatchingRule, error) {
	var r AfterWatchingRule
	var chosen string
	err := row.Scan(&r.ItemID, &r.Mode, &r.Keep, &r.Watchers, &chosen, &r.WaitDays, &r.AcknowledgedAt, &r.CreatedAt, &r.UpdatedAt)
	if err == nil {
		_ = json.Unmarshal([]byte(chosen), &r.ChosenUsers)
	}
	if r.ChosenUsers == nil {
		r.ChosenUsers = []string{}
	}
	return r, err
}

// GetAfterWatchingRule returns a show's rule or ErrNotFound ("keep every
// episode").
func (d *DB) GetAfterWatchingRule(ctx context.Context, itemID int64) (AfterWatchingRule, error) {
	r, err := scanRule(d.R.QueryRowContext(ctx, ruleSelect+` WHERE media_item_id=?`, itemID))
	return r, wrapNotFound(err)
}

// ListAfterWatchingRules returns every rule.
func (d *DB) ListAfterWatchingRules(ctx context.Context) ([]AfterWatchingRule, error) {
	rows, err := d.R.QueryContext(ctx, ruleSelect+` ORDER BY media_item_id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []AfterWatchingRule
	for rows.Next() {
		r, err := scanRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PutAfterWatchingRule creates or replaces a show's rule.
func (d *DB) PutAfterWatchingRule(ctx context.Context, r AfterWatchingRule) error {
	if r.ChosenUsers == nil {
		r.ChosenUsers = []string{}
	}
	chosen, _ := json.Marshal(r.ChosenUsers)
	now := time.Now().UnixMilli()
	_, err := d.W.ExecContext(ctx, `INSERT INTO after_watching_rules(media_item_id, mode, keep, watchers, chosen_users, wait_days, acknowledged_at, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT(media_item_id) DO UPDATE SET mode=excluded.mode, keep=excluded.keep, watchers=excluded.watchers,
			chosen_users=excluded.chosen_users, wait_days=excluded.wait_days, acknowledged_at=excluded.acknowledged_at, updated_at=excluded.updated_at`,
		r.ItemID, r.Mode, r.Keep, r.Watchers, string(chosen), r.WaitDays, r.AcknowledgedAt, now, now)
	// Only a missing show is "not found"; a CHECK failure is an invalid
	// rule and stays the error it is.
	if err != nil && strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
		return ErrNotFound
	}
	return err
}

// DeleteAfterWatchingRule returns the show to "keep every episode".
func (d *DB) DeleteAfterWatchingRule(ctx context.Context, itemID int64) error {
	_, err := d.W.ExecContext(ctx, `DELETE FROM after_watching_rules WHERE media_item_id=?`, itemID)
	return err
}

// AfterWatchingRun is one pass of a rule over a show that found work.
type AfterWatchingRun struct {
	ID          int64  `json:"id"`
	ItemID      int64  `json:"itemId"`
	State       string `json:"state"` // started | waiting | needs_review
	Mode        string `json:"mode"`
	WaitDays    int    `json:"waitDays"`
	Targets     int    `json:"targets"`
	Detail      string `json:"detail,omitempty"`
	StartedAt   int64  `json:"startedAt"`
	UpdatedAt   int64  `json:"updatedAt"`
	DismissedAt int64  `json:"-"`
}

const runSelect = `SELECT id, media_item_id, state, mode, wait_days, targets, detail, started_at, updated_at, dismissed_at FROM after_watching_runs`

func scanRun(row rowScanner) (AfterWatchingRun, error) {
	var r AfterWatchingRun
	err := row.Scan(&r.ID, &r.ItemID, &r.State, &r.Mode, &r.WaitDays, &r.Targets, &r.Detail, &r.StartedAt, &r.UpdatedAt, &r.DismissedAt)
	return r, err
}

// OpenAfterWatchingRun returns the show's undismissed run that has not
// started its offloads (waiting or needs_review), or ErrNotFound.
func (d *DB) OpenAfterWatchingRun(ctx context.Context, itemID int64) (AfterWatchingRun, error) {
	r, err := scanRun(d.R.QueryRowContext(ctx, runSelect+` WHERE media_item_id=? AND state IN ('waiting','needs_review') AND dismissed_at=0 ORDER BY id DESC LIMIT 1`, itemID))
	return r, wrapNotFound(err)
}

// SaveAfterWatchingRun inserts (ID 0) or updates a run and returns its id.
func (d *DB) SaveAfterWatchingRun(ctx context.Context, r AfterWatchingRun) (int64, error) {
	now := time.Now().UnixMilli()
	if r.ID == 0 {
		res, err := d.W.ExecContext(ctx, `INSERT INTO after_watching_runs(media_item_id, state, mode, wait_days, targets, detail, started_at, updated_at) VALUES(?,?,?,?,?,?,?,?)`,
			r.ItemID, r.State, r.Mode, r.WaitDays, r.Targets, r.Detail, now, now)
		if err != nil {
			return 0, err
		}
		return res.LastInsertId()
	}
	_, err := d.W.ExecContext(ctx, `UPDATE after_watching_runs SET state=?, targets=?, detail=?, updated_at=? WHERE id=?`,
		r.State, r.Targets, r.Detail, now, r.ID)
	return r.ID, err
}

// ListAfterWatchingRuns returns undismissed runs updated since since (unix
// ms), newest first; itemID 0 means every show.
func (d *DB) ListAfterWatchingRuns(ctx context.Context, itemID, since int64) ([]AfterWatchingRun, error) {
	q, args := runSelect+` WHERE dismissed_at=0 AND updated_at>=?`, []any{since}
	if itemID != 0 {
		q += ` AND media_item_id=?`
		args = append(args, itemID)
	}
	rows, err := d.R.QueryContext(ctx, q+` ORDER BY id DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []AfterWatchingRun
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// DismissAfterWatchingRun hides a run from Activity; ErrNotFound if absent.
func (d *DB) DismissAfterWatchingRun(ctx context.Context, id int64) error {
	res, err := d.W.ExecContext(ctx, `UPDATE after_watching_runs SET dismissed_at=? WHERE id=? AND dismissed_at=0`, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// OffloadsForRun lists the offloads an after-watching run started.
func (d *DB) OffloadsForRun(ctx context.Context, runID int64) ([]OffloadOperation, error) {
	return d.listOffloadOperations(ctx, `WHERE after_watching_run_id=? ORDER BY rowid`, runID)
}

// StorageOffloads lists open offloads and undismissed ones updated since
// since (unix ms), newest first, across every title. Offloads an
// after-watching run started are listed under their run instead.
func (d *DB) StorageOffloads(ctx context.Context, since int64) ([]OffloadOperation, error) {
	return d.listOffloadOperations(ctx, `WHERE after_watching_run_id=0 AND dismissed_at=0
		AND (state IN ('queued','deleting','waiting','retrying','stopping') OR updated_at>=?) ORDER BY updated_at DESC`, since)
}

// ErrRuleNotAcknowledged is a rule saved without the deletes-are-deletes tick.
var ErrRuleNotAcknowledged = errors.New("after-watching rule needs the deletes-are-deletes acknowledgement")

// ImportDestination is the folder an import of itemID (copyID 0 = the
// primary copy) is placed in: the copy's own folder when it has one, else the
// title's. "" when the title has no folder yet.
func (d *DB) ImportDestination(ctx context.Context, itemID, copyID int64) (string, error) {
	var path string
	if copyID != 0 {
		err := d.R.QueryRowContext(ctx, `SELECT path FROM media_copies WHERE id=? AND media_item_id=?`, copyID, itemID).Scan(&path)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if path != "" {
			return path, nil
		}
	}
	err := d.R.QueryRowContext(ctx, `SELECT path FROM media_items WHERE id=?`, itemID).Scan(&path)
	return path, wrapNotFound(err)
}

// PlurxUsernames is every Cinema username that has a counting watch (not
// only started, not unwatched), in name
// order (the "Chosen people" list). The anonymous ” is left out.
func (d *DB) PlurxUsernames(ctx context.Context) ([]string, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT DISTINCT username FROM plurx_watched WHERE username != '' AND watched_at > 0 AND unwatched_at < watched_at ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []string{}
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
