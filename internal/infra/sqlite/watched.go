package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	sqlitegen "github.com/pjunod/monarr/internal/infra/sqlite/gen"
)

// PlurxWatch is one thing somebody finished, as Cinema reported it.
//
// Thin on purpose. These rows are other people's viewing history held by an
// application whose job is downloading: who, what, when, and nothing else.
//
// A person is (Issuer, UserID) when Cinema sent them (ADR 0033 phase 1).
// Rows from before that, or from an old Cinema, have both empty and are a
// person by Username alone: they count for after-watching and never for a
// plan. Username is otherwise only the display name.
type PlurxWatch struct {
	MediaItemID int64     `json:"mediaItemId"`
	Issuer      string    `json:"issuer,omitempty"`
	UserID      string    `json:"userId,omitempty"`
	Username    string    `json:"username,omitempty"`
	Season      int64     `json:"season,omitempty"`
	Episode     int64     `json:"episode,omitempty"`
	WatchedAt   time.Time `json:"watchedAt"`
	// Source is how the watch happened: playback, mark, or "" when unknown.
	Source string `json:"source,omitempty"`
	// UpdatedAt is when the row last changed; the newest row carries the
	// person's current display name.
	UpdatedAt time.Time `json:"-"`
}

// Identified reports whether the watch names a Cinema identity rather than
// only a username.
func (w PlurxWatch) Identified() bool { return w.Issuer != "" && w.UserID != "" }

// Watch event kinds Cinema sends (contract §4.8).
const (
	WatchStarted   = "started"
	WatchWatched   = "watched"
	WatchUnwatched = "unwatched"
	WatchSkipped   = "skipped"
)

// PlurxWatchEvent is one watch signal to apply.
type PlurxWatchEvent struct {
	Kind        string // started | watched | unwatched | skipped
	MediaItemID int64
	Issuer      string // empty with UserID for an unidentified (legacy) sender
	UserID      string
	Username    string
	Season      int64
	Episode     int64
	At          time.Time
	Seq         int64 // 0 = unsequenced (old Cinema)
	Source      string
	// SkipUndone, on an unwatched: the person took back *Skip this episode*.
	// An ordinary mark-unwatched leaves the skip, as Cinema does.
	SkipUndone bool
}

// ErrUnknownWatchEvent is returned for an event kind ApplyPlurxWatchEvent does
// not store.
var ErrUnknownWatchEvent = errors.New("sqlite: unknown watch event")

// ApplyPlurxWatchEvent records one watch signal and reports whether it was
// applied. An identified event whose Seq is not newer than the last one
// applied to the same person and episode is dropped (false, nil): Cinema
// retries, and a late delivery must not undo a newer unwatched. The gate is
// per episode, so a retry for one episode is never lost behind a later event
// for another.
//
// Each kind updates its own column, so a rewatch's started never erases a
// watched, and watched_at is the most recent watch. An unwatched also takes
// back the person's skip: they want the episode after all. Cinema sends it
// for a mark-unwatched and for undoing *Skip this episode* (contract §4.8).
func (d *DB) ApplyPlurxWatchEvent(ctx context.Context, e PlurxWatchEvent) (bool, error) {
	col := ""
	switch e.Kind {
	case WatchStarted:
		col = "started_at"
	case WatchWatched:
		col = "watched_at"
	case WatchUnwatched:
		col = "unwatched_at"
	case WatchSkipped:
		col = "skipped_at"
	default:
		return false, fmt.Errorf("%w: %q", ErrUnknownWatchEvent, e.Kind)
	}
	identified := e.Issuer != "" && e.UserID != ""
	issuer, userID, legacy := e.Issuer, e.UserID, ""
	if !identified {
		issuer, userID, legacy = "", "", e.Username
	}
	at := e.At.UnixMilli()
	now := time.Now().UnixMilli()

	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	seq := int64(0)
	if identified {
		seq = e.Seq
	}
	if seq > 0 {
		var last int64
		err := tx.QueryRowContext(ctx, `SELECT last_seq FROM plurx_watched
 WHERE media_item_id = ? AND issuer = ? AND user_id = ? AND legacy_username = '' AND season = ? AND episode = ?`,
			e.MediaItemID, issuer, userID, e.Season, e.Episode).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if seq <= last {
			return false, tx.Commit()
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO plurx_watch_seq (issuer, user_id, media_item_id, seq)
VALUES (?, ?, ?, ?)
ON CONFLICT (issuer, user_id, media_item_id) DO UPDATE SET seq = MAX(seq, excluded.seq)`,
			issuer, userID, e.MediaItemID, seq); err != nil {
			return false, err
		}
	}

	source := ""
	if e.Kind == WatchWatched {
		source = e.Source
	}
	// Which event is newest is decided by seq (or arrival, unsequenced), not
	// by comparing timestamps: watched clears unwatched_at, and unwatched
	// lifts it to at least watched_at, so a same-second pair still ends in
	// the state of the later event.
	extra := ""
	switch e.Kind {
	case WatchWatched:
		extra = ", unwatched_at = 0"
	case WatchUnwatched:
		extra = ", unwatched_at = MAX(excluded.unwatched_at, plurx_watched.watched_at)"
		if e.SkipUndone {
			extra += ", skipped_at = 0"
		}
	}
	set := col + ` = excluded.` + col
	if e.Kind == WatchUnwatched {
		set = "watched_at = plurx_watched.watched_at" // unwatched_at is set below
	}
	// col and extra are chosen above from constants, never input.
	q := `INSERT INTO plurx_watched
    (media_item_id, issuer, user_id, legacy_username, username, season, episode, ` + col + `, watch_source, last_seq, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (media_item_id, issuer, user_id, legacy_username, season, episode) DO UPDATE SET
    username = CASE WHEN excluded.username != '' THEN excluded.username ELSE plurx_watched.username END,
    ` + set + extra + `,
    watch_source = CASE WHEN ? THEN excluded.watch_source ELSE plurx_watched.watch_source END,
    last_seq = MAX(plurx_watched.last_seq, excluded.last_seq),
    updated_at = excluded.updated_at`
	if _, err := tx.ExecContext(ctx, q,
		e.MediaItemID, issuer, userID, legacy, e.Username, e.Season, e.Episode, at, source, seq, now, now,
		e.Kind == WatchWatched); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// RecordPlurxWatched stores one unsequenced watched notification. An
// identified watch is applied as an identity; otherwise it is kept by
// username.
func (d *DB) RecordPlurxWatched(ctx context.Context, w PlurxWatch) error {
	_, err := d.ApplyPlurxWatchEvent(ctx, PlurxWatchEvent{
		Kind: WatchWatched, MediaItemID: w.MediaItemID, Issuer: w.Issuer, UserID: w.UserID,
		Username: w.Username, Season: w.Season, Episode: w.Episode, At: w.WatchedAt, Source: w.Source,
	})
	return err
}

// ListPlurxWatched returns an item's counting watches (watched and not
// unwatched since), newest first.
func (d *DB) ListPlurxWatched(ctx context.Context, itemID, limit int64) ([]PlurxWatch, error) {
	rows, err := d.Read.ListPlurxWatched(ctx, sqlitegen.ListPlurxWatchedParams{
		MediaItemID: itemID, Limit: limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]PlurxWatch, 0, len(rows))
	for _, r := range rows {
		out = append(out, PlurxWatch{
			MediaItemID: r.MediaItemID, Issuer: r.Issuer, UserID: r.UserID,
			Username: r.Username, Season: r.Season, Episode: r.Episode,
			WatchedAt: time.UnixMilli(r.WatchedAt), Source: r.WatchSource,
			UpdatedAt: time.UnixMilli(r.UpdatedAt),
		})
	}
	return out, nil
}

// ListPlurxUnwatched returns the episodes of an item that identified people
// marked unwatched and have not watched since; WatchedAt holds when they did
// so. After-watching uses it to take back a legacy watch of the same person,
// kept by username alone, which the identified `unwatched` cannot reach.
func (d *DB) ListPlurxUnwatched(ctx context.Context, itemID int64) ([]PlurxWatch, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT issuer, user_id, username, season, episode, unwatched_at, updated_at FROM plurx_watched
 WHERE media_item_id = ? AND issuer != '' AND user_id != '' AND unwatched_at > 0 AND unwatched_at >= watched_at`, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PlurxWatch
	for rows.Next() {
		w := PlurxWatch{MediaItemID: itemID}
		var at, updated int64
		if err := rows.Scan(&w.Issuer, &w.UserID, &w.Username, &w.Season, &w.Episode, &at, &updated); err != nil {
			return nil, err
		}
		w.WatchedAt, w.UpdatedAt = time.UnixMilli(at), time.UnixMilli(updated)
		out = append(out, w)
	}
	return out, rows.Err()
}

// PlurxIdentityNames is every name each Cinema identity has carried on any
// show, with when that name was last written: one row per identity and
// name (Season 0). After-watching uses it to merge a legacy username-only
// row into the one identity that has used that name, even before that
// person's first identified watch of the show being evaluated.
func (d *DB) PlurxIdentityNames(ctx context.Context) ([]PlurxWatch, error) {
	rows, err := d.R.QueryContext(ctx, `SELECT issuer, user_id, username, MAX(updated_at) FROM plurx_watched
 WHERE issuer != '' AND user_id != '' AND username != '' GROUP BY issuer, user_id, username`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PlurxWatch
	for rows.Next() {
		var w PlurxWatch
		var updated int64
		if err := rows.Scan(&w.Issuer, &w.UserID, &w.Username, &updated); err != nil {
			return nil, err
		}
		w.UpdatedAt = time.UnixMilli(updated)
		out = append(out, w)
	}
	return out, rows.Err()
}

// ActivelyWatched returns item ids somebody has finished something from
// since `since`, and when.
//
// This is what "prefer upgrades for what is being watched" reads. A set
// rather than a score: the decision it feeds is an ordering, and inventing a
// numeric intensity from a handful of timestamps would be precision nobody
// asked for.
func (d *DB) ActivelyWatched(ctx context.Context, since time.Time) (map[int64]time.Time, error) {
	rows, err := d.Read.RecentlyWatchedItems(ctx, since.UnixMilli())
	if err != nil {
		return nil, err
	}
	out := make(map[int64]time.Time, len(rows))
	for _, r := range rows {
		if ms, ok := r.LastWatched.(int64); ok {
			out[r.MediaItemID] = time.UnixMilli(ms)
		}
	}
	return out, nil
}

// FindItemByIDs resolves the media item a remote application is talking
// about, by external id.
//
// Ids only, never titles. An application that has to guess which item you
// meant is the failure mode this whole integration was built to remove; a
// notification for something monarr does not have is not an error, it is a
// notification for something monarr does not have.
func (d *DB) FindItemByIDs(ctx context.Context, kind domain.MediaKind, tmdbID int64, imdbID string) (int64, error) {
	if tmdbID != 0 {
		row, err := d.Read.FindItemByTmdb(ctx, sqlitegen.FindItemByTmdbParams{
			Kind: string(kind), TmdbID: tmdbID,
		})
		if err == nil {
			return row.ID, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
	if imdbID != "" {
		row, err := d.Read.FindItemByImdb(ctx, sqlitegen.FindItemByImdbParams{
			Kind: string(kind), ImdbID: imdbID,
		})
		if err == nil {
			return row.ID, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
	}
	return 0, ErrNotFound
}
