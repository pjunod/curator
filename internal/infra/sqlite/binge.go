package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/domain"
)

// Binge plan storage (ADR 0033, migration 0099). The rules live in
// internal/app/binge; this file only reads and writes rows.

const bingePlanColumns = `p.id, COALESCE(p.media_item_id, 0), p.tmdb_id, COALESCE(m.title, ''), p.state, p.waiting,
 p.waiting_for, p.issuer, p.connection_generation, p.requester_user_id, p.requester_name, p.invitations,
 p.invitations_used, p.root_folder_id, p.profile_id, p.lookahead, p.keep_after, p.wait_playback_secs,
 p.wait_mark_secs, p.pause_days, p.skip_days, p.budget_bytes, p.approved_by, p.approved_at, p.dormant_since,
 p.accepted_at, p.dormant_prompt, p.added_show, p.ended_at, p.end_reason, p.ended_by, p.declined_reason, p.created_at, p.updated_at`

const bingePlanFrom = ` FROM binge_plans p LEFT JOIN media_items m ON m.id = p.media_item_id`

func timeMs(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func scanBingePlan(r accountScanner) (domain.BingePlan, error) {
	var p domain.BingePlan
	var approved, dormant, accepted, ended, created, updated int64
	var waitingFor string
	err := r.Scan(&p.ID, &p.MediaItemID, &p.TmdbID, &p.Title, &p.State, &p.Waiting, &waitingFor, &p.Issuer,
		&p.ConnectionGeneration, &p.RequesterUserID, &p.RequesterName, &p.Invitations, &p.InvitationsUsed,
		&p.RootFolderID, &p.ProfileID, &p.Lookahead, &p.KeepAfter, &p.WaitPlaybackSecs, &p.WaitMarkSecs,
		&p.PauseDays, &p.SkipDays, &p.BudgetBytes, &p.ApprovedBy, &approved, &dormant, &accepted, &p.DormantPrompt,
		&p.AddedShow, &ended, &p.EndReason, &p.EndedBy, &p.DeclinedReason, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	p.ApprovedAt, p.DormantSince, p.AcceptedAt = msTime(approved), msTime(dormant), msTime(accepted)
	if waitingFor != "" {
		p.WaitingFor = strings.Split(waitingFor, ",")
	}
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

// CreateBingePlan inserts a plan with its requester as the first member, and
// any further members an owner named when starting it. A
// show that already has an open plan keeps it (contract §4.8 binge_start):
// the existing plan is returned with created=false.
func (d *DB) CreateBingePlan(ctx context.Context, p domain.BingePlan, requester domain.BingeMember, others []domain.BingeMember) (domain.BingePlan, bool, error) {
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
	for _, m := range append([]domain.BingeMember{requester}, others...) {
		m.PlanID = id
		if err := saveBingeMember(ctx, tx, m); err != nil {
			return p, false, err
		}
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
// belongs to (invited, pending, active or paused).
func (d *DB) BingePlansForPerson(ctx context.Context, issuer, userID string) ([]domain.BingePlan, error) {
	return d.queryBingePlans(ctx, `WHERE `+openBingePlan+` AND p.issuer = ?1 AND (p.requester_user_id = ?2 OR EXISTS
 (SELECT 1 FROM binge_members b WHERE b.plan_id = p.id AND b.issuer = ?1 AND b.user_id = ?2
   AND b.state IN ('invited','pending','active','paused'))) ORDER BY p.id`, issuer, userID)
}

// ErrBingePlanClosed is returned when a write would change a plan that has
// already ended or been declined.
var ErrBingePlanClosed = errors.New("sqlite: binge plan is ended or declined")

// SaveBingePlan writes a plan's mutable columns. A plan already ended or
// declined is never written again (ErrBingePlanClosed): the service
// serialises writers per plan, and this is the belt to those braces.
func (d *DB) SaveBingePlan(ctx context.Context, p domain.BingePlan) error {
	var item any
	if p.MediaItemID > 0 {
		item = p.MediaItemID
	}
	res, err := d.W.ExecContext(ctx, `UPDATE binge_plans SET media_item_id = ?, state = ?, waiting = ?,
 waiting_for = ?, root_folder_id = ?, profile_id = ?, lookahead = ?, keep_after = ?, wait_playback_secs = ?,
 wait_mark_secs = ?, pause_days = ?, skip_days = ?, budget_bytes = ?, approved_by = ?, approved_at = ?,
 dormant_since = ?, accepted_at = ?, dormant_prompt = ?, added_show = ?, ended_at = ?, end_reason = ?, ended_by = ?, declined_reason = ?,
 updated_at = ? WHERE id = ? AND state NOT IN ('ended','declined')`,
		item, p.State, p.Waiting, strings.Join(p.WaitingFor, ","), p.RootFolderID, p.ProfileID, p.Lookahead,
		p.KeepAfter, p.WaitPlaybackSecs, p.WaitMarkSecs, p.PauseDays, p.SkipDays, p.BudgetBytes, p.ApprovedBy,
		timeMs(p.ApprovedAt), timeMs(p.DormantSince), timeMs(p.AcceptedAt), p.DormantPrompt, p.AddedShow, timeMs(p.EndedAt),
		p.EndReason, p.EndedBy, p.DeclinedReason, time.Now().UnixMilli(), p.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		if _, err := d.GetBingePlan(ctx, p.ID); err != nil {
			return err
		}
		return ErrBingePlanClosed
	}
	return nil
}

const bingeMemberColumns = `id, plan_id, issuer, user_id, display_name, from_season, from_episode, state, joined_by,
 invitation, last_activity_at, clock_ms, clock_ticked_at, joined_at, paused_at, left_at`

func scanBingeMember(r accountScanner) (domain.BingeMember, error) {
	var m domain.BingeMember
	var activity, clock, since, joined, paused, left int64
	err := r.Scan(&m.ID, &m.PlanID, &m.Issuer, &m.UserID, &m.Name, &m.FromSeason, &m.FromEpisode, &m.State,
		&m.JoinedBy, &m.Invitation, &activity, &clock, &since, &joined, &paused, &left)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	m.LastActivity, m.ClockTicked = msTime(activity), msTime(since)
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
  last_activity_at, clock_ms, clock_ticked_at, joined_at, paused_at, left_at, updated_at)
 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
 ON CONFLICT (plan_id, issuer, user_id) DO UPDATE SET
  display_name = CASE WHEN excluded.display_name <> '' THEN excluded.display_name ELSE display_name END,
  from_season = excluded.from_season, from_episode = excluded.from_episode, state = excluded.state,
  joined_by = excluded.joined_by, invitation = excluded.invitation, last_activity_at = excluded.last_activity_at,
  clock_ms = excluded.clock_ms, clock_ticked_at = excluded.clock_ticked_at, joined_at = excluded.joined_at,
  paused_at = excluded.paused_at, left_at = excluded.left_at, updated_at = excluded.updated_at`,
		m.PlanID, m.Issuer, m.UserID, m.Name, max(m.FromSeason, 1), max(m.FromEpisode, 1), m.State, m.JoinedBy,
		m.Invitation, timeMs(m.LastActivity), m.ClockAccumulated.Milliseconds(), timeMs(m.ClockTicked),
		joined, timeMs(m.PausedAt), timeMs(m.LeftAt), now)
	return err
}

// AcceptBingeInvitation saves m (already made active by the caller) as a
// member by invitation, if the approval allows one more and the invitation
// id has not been used by someone else. The same person accepting the same
// invitation again (rejoining after leaving) takes no further slot. It
// reports whether it was accepted; a refusal leaves the plan unchanged so
// the caller can file an ordinary join instead.
func (d *DB) AcceptBingeInvitation(ctx context.Context, m domain.BingeMember) (bool, error) {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var holder struct{ issuer, userID string }
	err = tx.QueryRowContext(ctx, `SELECT issuer, user_id FROM binge_members WHERE plan_id = ? AND invitation = ?`,
		m.PlanID, m.Invitation).Scan(&holder.issuer, &holder.userID)
	switch {
	case err == nil && (holder.issuer != m.Issuer || holder.userID != m.UserID):
		return false, nil
	case err == nil:
		// their own invitation, already counted
	case errors.Is(err, sql.ErrNoRows):
		res, err := tx.ExecContext(ctx, `UPDATE binge_plans SET invitations_used = invitations_used + 1, updated_at = ?
 WHERE id = ? AND invitations_used < invitations`, time.Now().UnixMilli(), m.PlanID)
		if err != nil {
			return false, err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return false, err
		}
	default:
		return false, err
	}
	m.JoinedBy = "invitation"
	if err := saveBingeMember(ctx, tx, m); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// SaveBingeHold records a non-member's hold; progress moves last_at on. An
// older delivery never changes `finished`, so a late "still watching" cannot
// reopen a finished hold and a late "finished" cannot close a newer one.
func (d *DB) SaveBingeHold(ctx context.Context, h domain.BingeHold) error {
	_, err := d.W.ExecContext(ctx, `INSERT INTO binge_holds (plan_id, holder_ref, season, episode, finished, last_at)
 VALUES (?, ?, ?, ?, ?, ?)
 ON CONFLICT (plan_id, holder_ref, season, episode) DO UPDATE SET
  finished = CASE WHEN excluded.last_at >= binge_holds.last_at THEN excluded.finished ELSE binge_holds.finished END,
  last_at = MAX(binge_holds.last_at, excluded.last_at)`, h.PlanID, h.Ref, h.Season, h.Episode, h.Finished, timeMs(h.LastAt))
	return err
}

// PruneBingeHolds deletes a plan's finished holds and those without
// progress since before `stale`: neither holds anything any more.
func (d *DB) PruneBingeHolds(ctx context.Context, planID int64, stale time.Time) error {
	_, err := d.W.ExecContext(ctx, `DELETE FROM binge_holds WHERE plan_id = ? AND (finished = 1 OR last_at < ?)`,
		planID, stale.UnixMilli())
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

// ApplyBingeSync stores a snapshot's entries for the plan's current members
// (members names them; anyone else's entry is not kept). An entry is ignored
// when its seq is older than the highest seq Curator has seen for that
// person and show (plurx_watch_seq) or than the entry already stored, so a
// snapshot built before an `unwatched` cannot undo it (contract §4.8). It
// returns how many entries were applied.
func (d *DB) ApplyBingeSync(ctx context.Context, planID, itemID int64, issuer string, members map[string]bool, entries []domain.BingeSyncEntry, snapshotAt time.Time) (int, error) {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	applied := 0
	for _, e := range entries {
		if !members[e.UserID] {
			continue
		}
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
	return applied, tx.Commit()
}

// BingeSync returns a plan's stored snapshot entries, by user id.
func (d *DB) BingeSync(ctx context.Context, planID int64) ([]domain.BingeSyncEntry, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT user_id, seq, from_season, from_episode, watched, skipped, in_progress,
 received_at FROM binge_sync WHERE plan_id = ? ORDER BY user_id`, planID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []domain.BingeSyncEntry{}
	for rows.Next() {
		var e domain.BingeSyncEntry
		var w, s, ip string
		var received int64
		if err := rows.Scan(&e.UserID, &e.Seq, &e.FromSeason, &e.FromEpisode, &w, &s, &ip, &received); err != nil {
			return nil, err
		}
		e.ReceivedAt = msTime(received)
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

// CinemaPerson is a Cinema identity Curator has seen in identified watch
// events, with their current display name: who an owner-started plan can
// name as members (ADR 0033 phase 2).
type CinemaPerson struct {
	UserID   string    `json:"userId"`
	Name     string    `json:"name"`
	LastSeen time.Time `json:"lastSeen"`
}

// CinemaPeople lists the identified people of one Cinema issuer, most
// recently seen first, each under the name of their latest event.
func (d *DB) CinemaPeople(ctx context.Context, issuer string) ([]CinemaPerson, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT user_id, username, updated_at FROM (
 SELECT user_id, username, updated_at,
        ROW_NUMBER() OVER (PARTITION BY user_id ORDER BY updated_at DESC, id DESC) AS n
   FROM plurx_watched WHERE issuer = ? AND user_id <> '') WHERE n = 1 ORDER BY updated_at DESC`, issuer)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []CinemaPerson{}
	for rows.Next() {
		var p CinemaPerson
		var seen int64
		if err := rows.Scan(&p.UserID, &p.Name, &seen); err != nil {
			return nil, err
		}
		p.LastSeen = msTime(seen)
		out = append(out, p)
	}
	return out, rows.Err()
}
