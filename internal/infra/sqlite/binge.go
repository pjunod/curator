package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/pjunod/monarr/internal/domain"
)

// Binge plan storage (ADR 0033, migration 0099). The rules live in
// internal/app/binge; this file only reads and writes rows.

const bingePlanColumns = `p.id, COALESCE(p.media_item_id, 0), p.tmdb_id, COALESCE(m.title, ''), p.state, p.waiting,
 p.waiting_for, p.issuer, p.connection_generation, p.requester_user_id, p.requester_name, p.invitations,
 p.invitations_used, p.root_folder_id, p.profile_id, p.lookahead, p.keep_after, p.wait_playback_secs,
 p.wait_mark_secs, p.pause_days, p.skip_days, p.budget_bytes, p.approved_by, p.approved_at, p.dormant_since,
 p.dormant_prompt, p.synced_at, p.ended_at, p.end_reason, p.declined_reason, p.created_at, p.updated_at`

const bingePlanFrom = ` FROM binge_plans p LEFT JOIN media_items m ON m.id = p.media_item_id`

func timeMs(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func scanBingePlan(r accountScanner) (domain.BingePlan, error) {
	var p domain.BingePlan
	var approved, dormant, synced, ended, created, updated int64
	err := r.Scan(&p.ID, &p.MediaItemID, &p.TmdbID, &p.Title, &p.State, &p.Waiting, &p.WaitingFor, &p.Issuer,
		&p.ConnectionGeneration, &p.RequesterUserID, &p.RequesterName, &p.Invitations, &p.InvitationsUsed,
		&p.RootFolderID, &p.ProfileID, &p.Lookahead, &p.KeepAfter, &p.WaitPlaybackSecs, &p.WaitMarkSecs,
		&p.PauseDays, &p.SkipDays, &p.BudgetBytes, &p.ApprovedBy, &approved, &dormant, &p.DormantPrompt,
		&synced, &ended, &p.EndReason, &p.DeclinedReason, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	p.ApprovedAt, p.DormantSince, p.SyncedAt = msTime(approved), msTime(dormant), msTime(synced)
	p.EndedAt, p.CreatedAt, p.UpdatedAt = msTime(ended), msTime(created), msTime(updated)
	return p, err
}

func (d *DB) queryBingePlans(ctx context.Context, where string, args ...any) ([]domain.BingePlan, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT `+bingePlanColumns+bingePlanFrom+` `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.BingePlan{}
	for rows.Next() {
		p, err := scanBingePlan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

const openBingePlan = `p.state NOT IN ('ended','declined')`

// openPlanForShow finds the open plan for a show inside tx: by media item
// when the show is in the library, otherwise by tmdb id among plans that
// have no item yet.
func openPlanIDForShow(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, itemID, tmdbID int64) (int64, error) {
	var id int64
	err := q.QueryRowContext(ctx, `SELECT p.id FROM binge_plans p WHERE `+openBingePlan+`
 AND ((?1 > 0 AND p.media_item_id = ?1) OR (?2 > 0 AND p.tmdb_id = ?2)) ORDER BY p.id LIMIT 1`, itemID, tmdbID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return id, err
}

// CreateBingePlan inserts a plan with its requester as the first member. A
// show that already has an open plan keeps it (contract §4.8 binge_start):
// the existing plan is returned with created=false.
func (d *DB) CreateBingePlan(ctx context.Context, p domain.BingePlan, requester domain.BingeMember) (domain.BingePlan, bool, error) {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return p, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if id, err := openPlanIDForShow(ctx, tx, p.MediaItemID, p.TmdbID); err == nil {
		if err := tx.Commit(); err != nil {
			return p, false, err
		}
		existing, err := d.GetBingePlan(ctx, id)
		return existing, false, err
	} else if !errors.Is(err, ErrNotFound) {
		return p, false, err
	}
	now := time.Now().UnixMilli()
	var item any
	if p.MediaItemID > 0 {
		item = p.MediaItemID
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO binge_plans
 (media_item_id, tmdb_id, state, waiting, issuer, connection_generation, requester_user_id, requester_name,
  invitations, root_folder_id, profile_id, lookahead, keep_after, wait_playback_secs, wait_mark_secs,
  pause_days, skip_days, budget_bytes, approved_by, approved_at, created_at, updated_at)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		item, p.TmdbID, p.State, p.Waiting, p.Issuer, p.ConnectionGeneration, p.RequesterUserID, p.RequesterName,
		p.Invitations, p.RootFolderID, p.ProfileID, p.Lookahead, p.KeepAfter, p.WaitPlaybackSecs, p.WaitMarkSecs,
		p.PauseDays, p.SkipDays, p.BudgetBytes, p.ApprovedBy, timeMs(p.ApprovedAt), now, now)
	if err != nil {
		return p, false, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return p, false, err
	}
	requester.PlanID = id
	if err := saveBingeMember(ctx, tx, requester); err != nil {
		return p, false, err
	}
	if err := tx.Commit(); err != nil {
		return p, false, err
	}
	created, err := d.GetBingePlan(ctx, id)
	return created, true, err
}

// GetBingePlan reads one plan.
func (d *DB) GetBingePlan(ctx context.Context, id int64) (domain.BingePlan, error) {
	return scanBingePlan(d.R.QueryRowContext(ctx, `SELECT `+bingePlanColumns+bingePlanFrom+` WHERE p.id = ?`, id))
}

// OpenBingePlanForShow reads the open plan for a show, by item or tmdb id.
func (d *DB) OpenBingePlanForShow(ctx context.Context, itemID, tmdbID int64) (domain.BingePlan, error) {
	id, err := openPlanIDForShow(ctx, d.R, itemID, tmdbID)
	if err != nil {
		return domain.BingePlan{}, err
	}
	return d.GetBingePlan(ctx, id)
}

// ListBingePlans returns every plan, open ones first, newest first.
func (d *DB) ListBingePlans(ctx context.Context) ([]domain.BingePlan, error) {
	return d.queryBingePlans(ctx, `ORDER BY p.state IN ('ended','declined'), p.id DESC LIMIT 500`)
}

// OpenBingePlans returns every open plan.
func (d *DB) OpenBingePlans(ctx context.Context) ([]domain.BingePlan, error) {
	return d.queryBingePlans(ctx, `WHERE `+openBingePlan+` ORDER BY p.id`)
}

// BingePlansForPerson returns the open plans a Cinema person requested or
// belongs to (pending, active or paused).
func (d *DB) BingePlansForPerson(ctx context.Context, issuer, userID string) ([]domain.BingePlan, error) {
	return d.queryBingePlans(ctx, `WHERE `+openBingePlan+` AND p.issuer = ?1 AND (p.requester_user_id = ?2 OR EXISTS
 (SELECT 1 FROM binge_members b WHERE b.plan_id = p.id AND b.issuer = ?1 AND b.user_id = ?2
   AND b.state IN ('pending','active','paused'))) ORDER BY p.id`, issuer, userID)
}

// SaveBingePlan writes a plan's mutable columns.
func (d *DB) SaveBingePlan(ctx context.Context, p domain.BingePlan) error {
	var item any
	if p.MediaItemID > 0 {
		item = p.MediaItemID
	}
	res, err := d.W.ExecContext(ctx, `UPDATE binge_plans SET media_item_id = ?, state = ?, waiting = ?,
 waiting_for = ?, root_folder_id = ?, profile_id = ?, lookahead = ?, keep_after = ?, wait_playback_secs = ?,
 wait_mark_secs = ?, pause_days = ?, skip_days = ?, budget_bytes = ?, approved_by = ?, approved_at = ?,
 dormant_since = ?, dormant_prompt = ?, ended_at = ?, end_reason = ?, declined_reason = ?, updated_at = ?
 WHERE id = ?`,
		item, p.State, p.Waiting, p.WaitingFor, p.RootFolderID, p.ProfileID, p.Lookahead, p.KeepAfter,
		p.WaitPlaybackSecs, p.WaitMarkSecs, p.PauseDays, p.SkipDays, p.BudgetBytes, p.ApprovedBy,
		timeMs(p.ApprovedAt), timeMs(p.DormantSince), p.DormantPrompt, timeMs(p.EndedAt), p.EndReason,
		p.DeclinedReason, time.Now().UnixMilli(), p.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

const bingeMemberColumns = `id, plan_id, issuer, user_id, display_name, from_season, from_episode, state, joined_by,
 invitation, last_activity_at, clock_ms, clock_since, joined_at, paused_at, left_at`

func scanBingeMember(r accountScanner) (domain.BingeMember, error) {
	var m domain.BingeMember
	var activity, clock, since, joined, paused, left int64
	err := r.Scan(&m.ID, &m.PlanID, &m.Issuer, &m.UserID, &m.Name, &m.FromSeason, &m.FromEpisode, &m.State,
		&m.JoinedBy, &m.Invitation, &activity, &clock, &since, &joined, &paused, &left)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	m.LastActivity, m.ClockRunningSince = msTime(activity), msTime(since)
	m.ClockAccumulated = time.Duration(clock) * time.Millisecond
	m.JoinedAt, m.PausedAt, m.LeftAt = msTime(joined), msTime(paused), msTime(left)
	return m, err
}

// BingeMembers returns a plan's members in join order.
func (d *DB) BingeMembers(ctx context.Context, planID int64) ([]domain.BingeMember, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT `+bingeMemberColumns+` FROM binge_members WHERE plan_id = ? ORDER BY id`, planID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.BingeMember{}
	for rows.Next() {
		m, err := scanBingeMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SaveBingeMember inserts or updates a member by (plan, issuer, user_id).
func (d *DB) SaveBingeMember(ctx context.Context, m domain.BingeMember) error {
	return saveBingeMember(ctx, d.W, m)
}

func saveBingeMember(ctx context.Context, x execer, m domain.BingeMember) error {
	now := time.Now().UnixMilli()
	joined := timeMs(m.JoinedAt)
	if joined == 0 {
		joined = now
	}
	_, err := x.ExecContext(ctx, `INSERT INTO binge_members
 (plan_id, issuer, user_id, display_name, from_season, from_episode, state, joined_by, invitation,
  last_activity_at, clock_ms, clock_since, joined_at, paused_at, left_at, updated_at)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
 ON CONFLICT (plan_id, issuer, user_id) DO UPDATE SET
  display_name = CASE WHEN excluded.display_name <> '' THEN excluded.display_name ELSE display_name END,
  from_season = excluded.from_season, from_episode = excluded.from_episode, state = excluded.state,
  joined_by = excluded.joined_by, invitation = excluded.invitation, last_activity_at = excluded.last_activity_at,
  clock_ms = excluded.clock_ms, clock_since = excluded.clock_since, joined_at = excluded.joined_at,
  paused_at = excluded.paused_at, left_at = excluded.left_at, updated_at = excluded.updated_at`,
		m.PlanID, m.Issuer, m.UserID, m.Name, max(m.FromSeason, 1), max(m.FromEpisode, 1), m.State, m.JoinedBy,
		m.Invitation, timeMs(m.LastActivity), m.ClockAccumulated.Milliseconds(), timeMs(m.ClockRunningSince),
		joined, timeMs(m.PausedAt), timeMs(m.LeftAt), now)
	return err
}

// AcceptBingeInvitation makes m an active member by invitation, if the
// approval allows one more and the invitation id has not been used by
// someone else. It reports whether it was accepted; a refusal leaves the
// plan unchanged so the caller can file an ordinary join instead.
func (d *DB) AcceptBingeInvitation(ctx context.Context, m domain.BingeMember) (bool, error) {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var used bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM binge_members WHERE plan_id = ? AND invitation = ?
 AND NOT (issuer = ? AND user_id = ?))`, m.PlanID, m.Invitation, m.Issuer, m.UserID).Scan(&used); err != nil {
		return false, err
	}
	if used {
		return false, nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE binge_plans SET invitations_used = invitations_used + 1, updated_at = ?
 WHERE id = ? AND invitations_used < invitations`, time.Now().UnixMilli(), m.PlanID)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	m.State, m.JoinedBy = "active", "invitation"
	if err := saveBingeMember(ctx, tx, m); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// SaveBingeHold records a non-member's hold; progress moves last_at on.
func (d *DB) SaveBingeHold(ctx context.Context, h domain.BingeHold) error {
	_, err := d.W.ExecContext(ctx, `INSERT INTO binge_holds (plan_id, holder_ref, season, episode, finished, last_at)
 VALUES (?, ?, ?, ?, ?, ?)
 ON CONFLICT (plan_id, holder_ref, season, episode) DO UPDATE SET finished = excluded.finished,
  last_at = MAX(last_at, excluded.last_at)`, h.PlanID, h.Ref, h.Season, h.Episode, h.Finished, timeMs(h.LastAt))
	return err
}

// BingeHolds returns a plan's holds.
func (d *DB) BingeHolds(ctx context.Context, planID int64) ([]domain.BingeHold, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT plan_id, holder_ref, season, episode, finished, last_at
 FROM binge_holds WHERE plan_id = ? ORDER BY season, episode, holder_ref`, planID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.BingeHold{}
	for rows.Next() {
		var h domain.BingeHold
		var last int64
		if err := rows.Scan(&h.PlanID, &h.Ref, &h.Season, &h.Episode, &h.Finished, &last); err != nil {
			return nil, err
		}
		h.LastAt = msTime(last)
		out = append(out, h)
	}
	return out, rows.Err()
}

// ApplyBingeSync stores a snapshot's member entries and marks the plan
// synced. An entry is ignored when its seq is older than the highest seq
// Curator has seen for that person and show (plurx_watch_seq) or than the
// entry already stored, so a snapshot built before an `unwatched` cannot undo
// it (contract §4.8). It returns how many entries were applied.
func (d *DB) ApplyBingeSync(ctx context.Context, planID, itemID int64, issuer string, entries []domain.BingeSyncEntry, snapshotAt time.Time) (int, error) {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	applied := 0
	for _, e := range entries {
		var seen int64
		err := tx.QueryRowContext(ctx, `SELECT seq FROM plurx_watch_seq WHERE issuer = ? AND user_id = ? AND media_item_id = ?`,
			issuer, e.UserID, itemID).Scan(&seen)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		if e.Seq < seen {
			continue
		}
		lists := make([]string, 3)
		for i, l := range [][][2]int{e.Watched, e.Skipped, e.InProgress} {
			if l == nil {
				l = [][2]int{}
			}
			raw, err := json.Marshal(l)
			if err != nil {
				return 0, err
			}
			lists[i] = string(raw)
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO binge_sync
 (plan_id, user_id, seq, from_season, from_episode, watched, skipped, in_progress, snapshot_at, received_at)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
 ON CONFLICT (plan_id, user_id) DO UPDATE SET seq = excluded.seq, from_season = excluded.from_season,
  from_episode = excluded.from_episode, watched = excluded.watched, skipped = excluded.skipped,
  in_progress = excluded.in_progress, snapshot_at = excluded.snapshot_at, received_at = excluded.received_at
 WHERE excluded.seq >= binge_sync.seq`,
			planID, e.UserID, e.Seq, max(e.FromSeason, 1), max(e.FromEpisode, 1), lists[0], lists[1], lists[2],
			timeMs(snapshotAt), now)
		if err != nil {
			return 0, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return 0, err
		} else if n > 0 {
			applied++
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE binge_plans SET synced_at = ? WHERE id = ?`, now, planID); err != nil {
		return 0, err
	}
	return applied, tx.Commit()
}

// BingeSync returns a plan's stored snapshot entries, by user id.
func (d *DB) BingeSync(ctx context.Context, planID int64) ([]domain.BingeSyncEntry, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT user_id, seq, from_season, from_episode, watched, skipped, in_progress
 FROM binge_sync WHERE plan_id = ? ORDER BY user_id`, planID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.BingeSyncEntry{}
	for rows.Next() {
		var e domain.BingeSyncEntry
		var w, s, ip string
		if err := rows.Scan(&e.UserID, &e.Seq, &e.FromSeason, &e.FromEpisode, &w, &s, &ip); err != nil {
			return nil, err
		}
		for _, l := range []struct {
			raw string
			dst *[][2]int
		}{{w, &e.Watched}, {s, &e.Skipped}, {ip, &e.InProgress}} {
			if err := json.Unmarshal([]byte(l.raw), l.dst); err != nil {
				return nil, err
			}
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// BingeWatch is one identified person's facts about one episode of a show.
type BingeWatch struct {
	UserID                               string
	Season, Episode                      int
	Started, Watched, Unwatched, Skipped time.Time
	Source                               string
}

// BingeWatches returns the identified watch rows of a show for one Cinema
// issuer. Legacy username rows never count for a plan (ADR 0033 phase 1), so
// they are not read.
func (d *DB) BingeWatches(ctx context.Context, itemID int64, issuer string) ([]BingeWatch, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT user_id, season, episode, started_at, watched_at, unwatched_at,
 skipped_at, watch_source FROM plurx_watched
 WHERE media_item_id = ? AND issuer = ? AND user_id <> '' AND season > 0`, itemID, issuer)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []BingeWatch{}
	for rows.Next() {
		var w BingeWatch
		var st, wa, un, sk int64
		if err := rows.Scan(&w.UserID, &w.Season, &w.Episode, &st, &wa, &un, &sk, &w.Source); err != nil {
			return nil, err
		}
		w.Started, w.Watched, w.Unwatched, w.Skipped = msTime(st), msTime(wa), msTime(un), msTime(sk)
		out = append(out, w)
	}
	return out, rows.Err()
}

// MedianEpisodeBytes is the median size of one episode among a show's
// files on disk, a multi-episode file counting as its size split evenly.
// 0 when the show has no sized files.
func (d *DB) MedianEpisodeBytes(ctx context.Context, itemID int64) (int64, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT f.size / MAX(COUNT(fe.episode_id), 1) FROM media_files f
 LEFT JOIN media_file_episodes fe ON fe.media_file_id = f.id
 WHERE f.media_item_id = ? AND f.size > 0 GROUP BY f.id`, itemID)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var sizes []int64
	for rows.Next() {
		var s int64
		if err := rows.Scan(&s); err != nil {
			return 0, err
		}
		sizes = append(sizes, s)
	}
	if err := rows.Err(); err != nil || len(sizes) == 0 {
		return 0, err
	}
	slices.Sort(sizes)
	return sizes[len(sizes)/2], nil
}
