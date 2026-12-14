package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/pjunod/monarr/internal/domain/downloadpriority"
)

// Binge plan acquisition storage (ADR 0033 §6, §8; migration 0100): the
// plan's targets, the origin its grabs carry and the plan id on the files it
// imports. The rules live in internal/app/binge.

// Runner priorities a plan sets on its grabs (ADR 0033 §9; migration 0101):
// an active member's next episode runs first, the rest of the window and
// backfill after it. Never 900: force ignores Runner's pause and quota, and
// a person's pause must win.
const (
	BingePriorityNext   = downloadpriority.VeryHigh
	BingePriorityWindow = downloadpriority.High
)

// BingePriority normalises a stored or requested plan priority to one of the
// two bands, so a plan grab can never be admitted at anything else.
func BingePriority(p int) int {
	if p == BingePriorityNext {
		return BingePriorityNext
	}
	return BingePriorityWindow
}

// Target states (migration 0100).
const (
	BingeTargetWanted      = "wanted"
	BingeTargetSearching   = "searching"
	BingeTargetDownloading = "downloading"
	BingeTargetImporting   = "importing"
	BingeTargetReady       = "ready"
	BingeTargetRetrying    = "failed_retrying"
	BingeTargetRetired     = "retired"
)

// ErrBingeTargetChanged refuses a plan grab whose target is no longer
// waiting for one: retired, already covered, or its plan no longer admits.
var ErrBingeTargetChanged = errors.New("binge target no longer admits a grab")

// BingeTarget is one admitted episode of a plan.
type BingeTarget struct {
	ID                 int64
	PlanID             int64
	MediaItemID        int64
	Season, Episode    int
	State              string
	Attempts           int
	NextAt             time.Time
	DownloadID         int64
	DownloadGeneration string
	// EpisodeSearched: a full exact-episode pass found no episode release,
	// so a season pack that fits the budget may be admitted.
	EpisodeSearched bool
	// Waiting is "", pack_over_budget, floor or library_blocked.
	Waiting string
	// MaxBytes caps an exact-episode release for it; -1: no cap.
	MaxBytes int64
	// Acquired: the episode's file was imported from this plan's grab.
	Acquired      bool
	LastError     string
	ExpectedBytes int64
	// Priority is the Runner priority the plan wants for the episode (ADR
	// 0033 §9): BingePriorityNext or BingePriorityWindow. A grab for the
	// target is admitted at it.
	Priority  int
	Revision  int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Live reports whether the target still wants its episode: admitted and not
// yet on disk or retired.
func (t BingeTarget) Live() bool {
	return t.State != BingeTargetReady && t.State != BingeTargetRetired
}

// Acquiring reports the states in which the show wants the episode (the
// binge term of the Mon computation): admitted, not yet on disk.
func BingeAcquiringState(state string) bool {
	switch state {
	case BingeTargetWanted, BingeTargetSearching, BingeTargetDownloading, BingeTargetImporting, BingeTargetRetrying:
		return true
	}
	return false
}

const bingeTargetColumns = `id, plan_id, media_item_id, season, episode, state, attempts, next_at,
 COALESCE(download_id, 0), download_generation, episode_searched, waiting, max_bytes, acquired, last_error, expected_bytes,
 priority, revision, created_at, updated_at`

func scanBingeTarget(r accountScanner) (BingeTarget, error) {
	var t BingeTarget
	var next, created, updated int64
	err := r.Scan(&t.ID, &t.PlanID, &t.MediaItemID, &t.Season, &t.Episode, &t.State, &t.Attempts, &next,
		&t.DownloadID, &t.DownloadGeneration, &t.EpisodeSearched, &t.Waiting, &t.MaxBytes, &t.Acquired, &t.LastError,
		&t.ExpectedBytes, &t.Priority, &t.Revision, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	t.NextAt, t.CreatedAt, t.UpdatedAt = msTime(next), msTime(created), msTime(updated)
	return t, err
}

func (d *DB) queryBingeTargets(ctx context.Context, where string, args ...any) ([]BingeTarget, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT `+bingeTargetColumns+` FROM binge_targets `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []BingeTarget{}
	for rows.Next() {
		t, err := scanBingeTarget(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// BingeTargets returns a plan's targets in air order.
func (d *DB) BingeTargets(ctx context.Context, planID int64) ([]BingeTarget, error) {
	return d.queryBingeTargets(ctx, `WHERE plan_id = ? ORDER BY season, episode`, planID)
}

// BingeTarget reads one target.
func (d *DB) BingeTarget(ctx context.Context, id int64) (BingeTarget, error) {
	return scanBingeTarget(d.R.QueryRowContext(ctx, `SELECT `+bingeTargetColumns+` FROM binge_targets WHERE id = ?`, id))
}

// AddBingeTarget admits an episode: a new row, or a retired one brought
// back (its attempts start over, its history of a past acquisition stays).
// It reports false when the plan already has a live target for it.
func (d *DB) AddBingeTarget(ctx context.Context, t BingeTarget) (bool, error) {
	now := time.Now().UnixMilli()
	res, err := d.W.ExecContext(ctx, `INSERT INTO binge_targets
 (plan_id, media_item_id, season, episode, state, attempts, next_at, expected_bytes, max_bytes, priority, created_at, updated_at)
 VALUES (?, ?, ?, ?, 'wanted', 0, ?, ?, ?, ?, ?, ?)
 ON CONFLICT (plan_id, season, episode) DO UPDATE SET state = 'wanted', attempts = 0, next_at = excluded.next_at,
  expected_bytes = excluded.expected_bytes, max_bytes = excluded.max_bytes, priority = excluded.priority,
  episode_searched = 0, waiting = '', last_error = '',
  download_id = CASE WHEN binge_targets.state = 'retired' AND binge_targets.download_id IS NOT NULL THEN binge_targets.download_id END,
  download_generation = CASE WHEN binge_targets.state = 'retired' AND binge_targets.download_id IS NOT NULL THEN binge_targets.download_generation ELSE '' END,
  revision = binge_targets.revision + 1, updated_at = excluded.updated_at
 WHERE binge_targets.state IN ('retired','ready')`,
		t.PlanID, t.MediaItemID, t.Season, t.Episode, timeMs(t.NextAt), t.ExpectedBytes, maxBytes(t.MaxBytes), BingePriority(t.Priority), now, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// UpdateBingeTarget writes a target's mutable columns if it is still the
// revision the caller read, and reports whether it did. The target worker
// and the reconcile pass both write targets; neither ever overwrites a
// change it did not see.
func (d *DB) UpdateBingeTarget(ctx context.Context, t BingeTarget) (bool, error) {
	var download any
	if t.DownloadID != 0 {
		download = t.DownloadID
	}
	res, err := d.W.ExecContext(ctx, `UPDATE binge_targets SET state = ?, attempts = ?, next_at = ?, download_id = ?,
 download_generation = ?, episode_searched = ?, waiting = ?, max_bytes = ?, acquired = ?, last_error = ?, expected_bytes = ?,
 revision = revision + 1, updated_at = ? WHERE id = ? AND revision = ?`,
		t.State, t.Attempts, timeMs(t.NextAt), download, t.DownloadGeneration, t.EpisodeSearched, t.Waiting, maxBytes(t.MaxBytes),
		t.Acquired, truncate(t.LastError, 500), t.ExpectedBytes, time.Now().UnixMilli(), t.ID, t.Revision)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// maxBytes stores a zero cap as "no cap" only when the caller never set one:
// callers pass -1 for no cap, so a literal 0 here is a struct left unset.
func maxBytes(n int64) int64 {
	if n == 0 {
		return -1
	}
	return n
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// DueBingeTargets returns targets the worker should search now: waiting for
// a grab (wanted, failed and backed off, or a search a crash interrupted),
// due, in a plan that admits (active or caught_up), soonest first.
func (d *DB) DueBingeTargets(ctx context.Context, now time.Time, limit int) ([]BingeTarget, error) {
	return d.queryBingeTargets(ctx, `WHERE state IN ('wanted','searching','failed_retrying') AND download_id IS NULL
 AND next_at <= ? AND plan_id IN (SELECT id FROM binge_plans WHERE state IN `+bingeAdmitting+`)
 ORDER BY next_at, id LIMIT ?`, now.UnixMilli(), limit)
}

// ClaimBingeTarget marks a due target searching until `until` (when a
// crash would let it be searched again) and returns it as claimed.
func (d *DB) ClaimBingeTarget(ctx context.Context, t BingeTarget, until time.Time) (BingeTarget, bool, error) {
	res, err := d.W.ExecContext(ctx, `UPDATE binge_targets SET state = 'searching', next_at = ?, revision = revision + 1,
 updated_at = ? WHERE id = ? AND revision = ? AND state IN ('wanted','searching','failed_retrying') AND download_id IS NULL`,
		until.UnixMilli(), time.Now().UnixMilli(), t.ID, t.Revision)
	if err != nil {
		return t, false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return t, false, err
	}
	claimed, err := d.BingeTarget(ctx, t.ID)
	return claimed, err == nil, err
}

// InsertBingeDownload records a plan grab: the download row, its frozen
// origin and the target's move to downloading, in one transaction, and only
// while the plan admits and the target is still waiting for a grab. The
// origin is what later sets media_files.binge_plan_id at import; priority is
// the Runner priority the grab is admitted at, recorded as the one Curator
// last set on its job (ADR 0033 §9).
func (d *DB) InsertBingeDownload(ctx context.Context, dl Download, planID, targetID int64, season, episode, priority int) (Download, error) {
	params, err := downloadInsertParams(dl)
	if err != nil {
		return Download{}, err
	}
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return Download{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var ok bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM binge_targets t JOIN binge_plans p ON p.id = t.plan_id
 WHERE t.id = ? AND t.plan_id = ? AND t.media_item_id = ? AND p.media_item_id = t.media_item_id
   AND p.state IN `+bingeAdmitting+` AND t.state IN ('wanted','searching','failed_retrying') AND t.download_id IS NULL)`,
		targetID, planID, dl.MediaItemID).Scan(&ok); err != nil {
		return Download{}, err
	}
	if !ok || dl.CopyID != 0 {
		return Download{}, ErrBingeTargetChanged
	}
	id, err := d.Write.WithTx(tx).InsertDownload(ctx, params)
	if err != nil {
		return Download{}, err
	}
	now := time.Now().UnixMilli()
	if _, err = tx.ExecContext(ctx, `INSERT INTO binge_download_origins (download_id, generation, plan_id, target_id, season, episode, runner_priority, created_at)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, params.GenerationKey, planID, targetID, season, episode, priority, now); err != nil {
		return Download{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE binge_targets SET state = 'downloading', download_id = ?, download_generation = ?,
 waiting = '', last_error = '', revision = revision + 1, updated_at = ? WHERE id = ?`, id, params.GenerationKey, now, targetID); err != nil {
		return Download{}, err
	}
	row, err := d.Write.WithTx(tx).GetDownload(ctx, id)
	if err != nil {
		return Download{}, err
	}
	if err = tx.Commit(); err != nil {
		return Download{}, err
	}
	return downloadFromRow(row), nil
}

// IsBingeDownload reports whether a download generation is a plan grab.
func (d *DB) IsBingeDownload(ctx context.Context, id int64, generation string) (bool, error) {
	var yes bool
	err := d.R.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM binge_download_origins WHERE download_id = ? AND generation = ?)`,
		id, generation).Scan(&yes)
	return yes, err
}

// BingeGrab is the plan target an automatic grab of an episode belongs to.
type BingeGrab struct {
	PlanID, TargetID int64
	// MaxBytes caps the release's size; -1: no cap.
	MaxBytes int64
	// RootFolderID is the library root the plan's files go to.
	RootFolderID int64
	// Priority is the Runner priority the target's grab is admitted at.
	Priority int
}

// bingeAdmitting is the plan states that admit grabs: the same filter for
// the Mon term (BingeEpisodes), the origin (BingeGrabTarget), the grab
// insert and the worker, so a wanted pass never searches an episode the
// origin would refuse.
const bingeAdmitting = `('active','caught_up')`

// BingeGrabTarget finds the open plan's target an automatic grab of an
// episode belongs to: live and still waiting for a grab. found is false
// when the plan has not admitted the episode or it is already covered.
func (d *DB) BingeGrabTarget(ctx context.Context, itemID int64, season, episode int) (BingeGrab, bool, error) {
	var g BingeGrab
	err := d.R.QueryRowContext(ctx, `SELECT t.plan_id, t.id, t.max_bytes, COALESCE(NULLIF(p.root_folder_id, 0), m.root_folder_id, 0), t.priority
 FROM binge_targets t JOIN binge_plans p ON p.id = t.plan_id JOIN media_items m ON m.id = t.media_item_id
 WHERE t.media_item_id = ? AND t.season = ? AND t.episode = ? AND p.media_item_id = t.media_item_id
   AND p.state IN `+bingeAdmitting+` AND t.state IN ('wanted','searching','failed_retrying') AND t.download_id IS NULL
 ORDER BY t.id LIMIT 1`, itemID, season, episode).Scan(&g.PlanID, &g.TargetID, &g.MaxBytes, &g.RootFolderID, &g.Priority)
	if errors.Is(err, sql.ErrNoRows) {
		return g, false, nil
	}
	return g, err == nil, err
}

// BingePlanRoot is the library root a plan's files go to: the plan's own,
// else its show's.
func (d *DB) BingePlanRoot(ctx context.Context, planID int64) (int64, error) {
	var root int64
	err := d.R.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(p.root_folder_id, 0), m.root_folder_id, 0)
 FROM binge_plans p LEFT JOIN media_items m ON m.id = p.media_item_id WHERE p.id = ?`, planID).Scan(&root)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return root, err
}

// BingeEpisodes returns the episode ids of a show the admitting plan's
// targets cover, by target state: the binge term of the single Mon
// computation (ADR 0033 §8) and the compat API's monitored flag read it.
// Only an active or caught_up plan counts (bingeAdmitting).
func (d *DB) BingeEpisodes(ctx context.Context, itemID int64) (map[int64]string, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT e.id, t.state FROM binge_targets t
 JOIN binge_plans p ON p.id = t.plan_id AND p.media_item_id = t.media_item_id
 JOIN episodes e ON e.media_item_id = t.media_item_id AND e.season_number = t.season AND e.episode_number = t.episode
 WHERE t.media_item_id = ? AND p.state IN `+bingeAdmitting, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var state string
		if err := rows.Scan(&id, &state); err != nil {
			return nil, err
		}
		out[id] = state
	}
	return out, rows.Err()
}

// BingeAdmittedEpisodes is the episode ids of a show its open plan admitted
// and has not retired, on disk or not: what the compat API reports
// monitored for a binge-mode show.
func (d *DB) BingeAdmittedEpisodes(ctx context.Context, itemID int64) (map[int64]bool, error) {
	states, err := d.BingeEpisodes(ctx, itemID)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]bool, len(states))
	for id, state := range states {
		if state != BingeTargetRetired {
			out[id] = true
		}
	}
	return out, nil
}

// BingeImportAllowlist is the import scope of a plan grab (ADR 0033 §8):
// the episodes of its season (or its one episode) that have a target of
// the plan this grab covers — live and not yet grabbed by another, or
// following this grab (a retired target keeps its grab) — and no primary
// file on disk other than one this same download generation placed (so a
// resumed import does not refuse what it already placed). A season pack therefore never replaces a file the library
// holds and never brings back an owner-offloaded episode the plan did not
// admit. binge is false for a grab that is not a plan grab.
func (d *DB) BingeImportAllowlist(ctx context.Context, downloadID int64, generation string) (allowed []int64, binge bool, err error) {
	var planID int64
	var season, episode int
	err = d.R.QueryRowContext(ctx, `SELECT plan_id, season, episode FROM binge_download_origins WHERE download_id = ? AND generation = ?`,
		downloadID, generation).Scan(&planID, &season, &episode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	rows, err := d.R.QueryContext(ctx, `SELECT e.id FROM binge_targets t
 JOIN episodes e ON e.media_item_id = t.media_item_id AND e.season_number = t.season AND e.episode_number = t.episode
 WHERE t.plan_id = ? AND t.season = ? AND (? = 0 OR t.episode = ?)
   AND (t.download_id = ? OR (t.download_id IS NULL AND t.state NOT IN ('ready','retired')))
   AND NOT EXISTS (SELECT 1 FROM media_file_episodes fe JOIN media_files f ON f.id = fe.media_file_id
                   WHERE fe.episode_id = e.id AND f.copy_id IS NULL AND f.source_generation != ?)
 ORDER BY t.episode`, planID, season, episode, episode, downloadID, generation)
	if err != nil {
		return nil, true, err
	}
	defer func() { _ = rows.Close() }()
	allowed = []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, true, err
		}
		allowed = append(allowed, id)
	}
	return allowed, true, rows.Err()
}

// MediaItemMonitor reads a title's monitor mode.
func (d *DB) MediaItemMonitor(ctx context.Context, itemID int64) (string, error) {
	var mode string
	err := d.R.QueryRowContext(ctx, `SELECT monitor FROM media_items WHERE id = ?`, itemID).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return mode, err
}

// BingePlanDownload is one plan grab with what the plan reads from it.
type BingePlanDownload struct {
	ID              int64
	Generation      string
	TargetID        int64
	Season, Episode int // episode 0: a season pack
	State           string
	Error           string
	Size            int64
	Progress        float64
	InFlight        bool
	// The release's identity, for blocklisting a grab that failed.
	SourceGUID      string
	SourceIndexerID int64
	MediaItemID     int64
	Title, Indexer  string
	// BlamesRelease: the runner blamed the release for the failure.
	BlamesRelease bool
}

// bingeInFlight is a grab still moving, the same predicate the acquisition
// planner's reservation check uses (acquisition_plans.go): an active state
// including held, an uncertain or still-submitting submission, or a parked
// import. dl is the downloads row.
const bingeInFlight = `(dl.superseded = 0 AND (dl.state IN ('planned','grabbed','submitting','downloading','held','downloaded','awaiting_import','importing')
 OR dl.submission_phase IN ('submitting','uncertain') OR COALESCE(dl.parked_at, 0) > 0))`

// BingePlanDownloads returns every grab a plan made whose download row is
// still the generation it recorded, newest first.
func (d *DB) BingePlanDownloads(ctx context.Context, planID int64) ([]BingePlanDownload, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT o.download_id, o.generation, COALESCE(o.target_id, 0), o.season, o.episode,
 dl.state, dl.error, dl.size, dl.progress, `+bingeInFlight+`, COALESCE(dl.source_guid, ''), COALESCE(dl.source_indexer_id, 0), dl.media_item_id, dl.release_title, dl.indexer,
 COALESCE(dl.runner_blames_release, 0)
 FROM binge_download_origins o JOIN downloads dl ON dl.id = o.download_id AND dl.generation_key = o.generation
 WHERE o.plan_id = ? ORDER BY o.download_id DESC`, planID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []BingePlanDownload{}
	for rows.Next() {
		var p BingePlanDownload
		if err := rows.Scan(&p.ID, &p.Generation, &p.TargetID, &p.Season, &p.Episode, &p.State, &p.Error, &p.Size, &p.Progress, &p.InFlight,
			&p.SourceGUID, &p.SourceIndexerID, &p.MediaItemID, &p.Title, &p.Indexer, &p.BlamesRelease); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// BingePlanFileBytes is the size of the files on disk carrying the plan's
// id (§6 usage).
func (d *DB) BingePlanFileBytes(ctx context.Context, planID int64) (int64, error) {
	var n int64
	err := d.R.QueryRowContext(ctx, `SELECT COALESCE(SUM(size), 0) FROM media_files WHERE binge_plan_id = ?`, planID).Scan(&n)
	return n, err
}

// BingePlanEpisodeFiles returns, for a show, the episode ids whose files
// carry the plan's id.
func (d *DB) BingePlanEpisodeFiles(ctx context.Context, planID, itemID int64) (map[int64]bool, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT fe.episode_id FROM media_files f JOIN media_file_episodes fe ON fe.media_file_id = f.id
 WHERE f.binge_plan_id = ? AND f.media_item_id = ?`, planID, itemID)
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

// EndBingeAcquisition is the storage half of a plan's end (§7): every target
// not yet on disk is retired and the plan id is cleared from its files, which
// become ordinary library files. It returns how many files it cleared.
func (d *DB) EndBingeAcquisition(ctx context.Context, planID int64) (int64, error) {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	if _, err = tx.ExecContext(ctx, `UPDATE binge_targets SET state = 'retired', revision = revision + 1, updated_at = ?
 WHERE plan_id = ? AND state NOT IN ('ready','retired')`, now, planID); err != nil {
		return 0, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE media_files SET binge_plan_id = NULL WHERE binge_plan_id = ?`, planID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// MarkBingeAcquired records that the plan acquired these episodes (acquired
// = 1) before it offloads their files (ADR 0033 §5), so admission later
// re-acquires them for a member's backfill as the plan's own (§11) even if
// the reconcile pass never wrote the flag. An episode without a target gets
// a ready one. Idempotent: a target already marked is not written.
func (d *DB) MarkBingeAcquired(ctx context.Context, planID, itemID int64, eps [][2]int) error {
	if len(eps) == 0 {
		return nil
	}
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	for _, e := range eps {
		if _, err := tx.ExecContext(ctx, `INSERT INTO binge_targets
 (plan_id, media_item_id, season, episode, state, acquired, created_at, updated_at)
 VALUES (?, ?, ?, ?, 'ready', 1, ?, ?)
 ON CONFLICT (plan_id, season, episode) DO UPDATE SET acquired = 1, revision = binge_targets.revision + 1,
  updated_at = excluded.updated_at
 WHERE binge_targets.acquired = 0`, planID, itemID, e[0], e[1], now, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// BingeCancellable is a plan grab not yet downloaded.
type BingeCancellable struct {
	ID, MediaItemID int64
	Season, Episode int // episode 0: a season pack
}

// BingePlanCancellable returns the plan's grabs in flight and not yet
// downloaded (held, parked and uncertain submissions included: the
// bingeInFlight predicate), which a plan's end cancels (§7). A grab already
// downloaded is left to import, as an ordinary file.
func (d *DB) BingePlanCancellable(ctx context.Context, planID int64) ([]BingeCancellable, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT o.download_id, dl.media_item_id, o.season, o.episode FROM binge_download_origins o
 JOIN downloads dl ON dl.id = o.download_id AND dl.generation_key = o.generation
 WHERE o.plan_id = ? AND `+bingeInFlight+` AND dl.state NOT IN ('downloaded','awaiting_import','importing')
 ORDER BY o.download_id`, planID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []BingeCancellable
	for rows.Next() {
		var c BingeCancellable
		if err := rows.Scan(&c.ID, &c.MediaItemID, &c.Season, &c.Episode); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// BingeReacquire returns the owner-offloaded episodes the plan's approval
// listed for re-acquisition (§6, §11), as [season, episode] pairs.
func (d *DB) BingeReacquire(ctx context.Context, planID int64) (map[[2]int]bool, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT season, episode FROM binge_reacquire WHERE plan_id = ?`, planID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[[2]int]bool{}
	for rows.Next() {
		var e [2]int
		if err := rows.Scan(&e[0], &e[1]); err != nil {
			return nil, err
		}
		out[e] = true
	}
	return out, rows.Err()
}

// AddBingeReacquire lists owner-offloaded episodes the owner's approval
// covers. Listing is additive: an approval never withdraws an earlier one.
func (d *DB) AddBingeReacquire(ctx context.Context, planID int64, eps [][2]int) error {
	if len(eps) == 0 {
		return nil
	}
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, e := range eps {
		if e[0] < 1 || e[1] < 1 {
			return fmt.Errorf("binge reacquire: invalid episode S%dE%d", e[0], e[1])
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO binge_reacquire (plan_id, season, episode) VALUES (?, ?, ?)`,
			planID, e[0], e[1]); err != nil {
			return err
		}
	}
	return tx.Commit()
}
