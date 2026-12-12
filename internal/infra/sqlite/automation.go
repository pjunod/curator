package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/domain/format"
	sqlitegen "github.com/pjunod/monarr/internal/infra/sqlite/gen"
	"github.com/pjunod/monarr/internal/ports"
)

// ---- blocklist (Phase 3) ----

// BlocklistEntry is one blocked release.
type BlocklistEntry struct {
	ID           int64     `json:"id"`
	MediaItemID  int64     `json:"mediaItemId"`
	ReleaseTitle string    `json:"releaseTitle"`
	Indexer      string    `json:"indexer"`
	Reason       string    `json:"reason"`
	CreatedAt    time.Time `json:"createdAt"`
}

// AddBlocklist records a failed release so automation never re-grabs it.
func (d *DB) AddBlocklist(ctx context.Context, mediaItemID int64, title, indexer, reason string) error {
	_, err := d.Write.InsertBlocklist(ctx, sqlitegen.InsertBlocklistParams{
		MediaItemID: mediaItemID, ReleaseTitle: title, Indexer: indexer,
		Reason: reason, CreatedAt: time.Now().UnixMilli(),
	})
	return err
}

// AddReleaseIdentityBlocklist persists an exact indexer-scoped release
// identity. It never broadens to title matching, because similarly named
// packs can carry different episodes.
func (d *DB) AddReleaseIdentityBlocklist(ctx context.Context, mediaItemID, indexerID int64, guid, reason string) error {
	if mediaItemID <= 0 || indexerID <= 0 || strings.TrimSpace(guid) == "" {
		return fmt.Errorf("stable release GUID and indexer ID are required")
	}
	_, err := d.W.ExecContext(ctx, `INSERT INTO release_blacklist_identity(media_item_id,guid,indexer_id,reason,added_at) VALUES(?,?,?,?,?) ON CONFLICT(media_item_id,indexer_id,guid) DO UPDATE SET reason=excluded.reason`, mediaItemID, guid, indexerID, reason, time.Now().UnixMilli())
	return err
}

func (d *DB) ReleaseIdentityBlocklistReason(ctx context.Context, mediaItemID, indexerID int64, guid string) (string, bool, error) {
	var reason string
	err := d.R.QueryRowContext(ctx, `SELECT reason FROM release_blacklist_identity WHERE media_item_id=? AND indexer_id=? AND guid=?`, mediaItemID, indexerID, guid).Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return reason, err == nil, err
}

// IsBlocklisted reports whether (title, indexer) is blocked.
func (d *DB) IsBlocklisted(ctx context.Context, title, indexer string) (bool, error) {
	n, err := d.Read.CountBlocklisted(ctx, sqlitegen.CountBlocklistedParams{
		ReleaseTitle: title, Indexer: indexer,
	})
	return n > 0, err
}

// BlocklistReason returns the current reason for an exact release/indexer
// match. Manual search uses it to request a visible, one-request confirmation.
func (d *DB) BlocklistReason(ctx context.Context, title, indexer string) (string, bool, error) {
	var reason string
	err := d.R.QueryRowContext(ctx,
		`SELECT reason FROM blocklist WHERE release_title=? AND indexer=?`, title, indexer,
	).Scan(&reason)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return reason, true, nil
}

// ListBlocklist returns recent blocklist entries.
func (d *DB) ListBlocklist(ctx context.Context) ([]BlocklistEntry, error) {
	rows, err := d.Read.ListBlocklist(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]BlocklistEntry, 0, len(rows))
	for _, r := range rows {
		out = append(out, BlocklistEntry{
			ID: r.ID, MediaItemID: r.MediaItemID, ReleaseTitle: r.ReleaseTitle,
			Indexer: r.Indexer, Reason: r.Reason, CreatedAt: time.UnixMilli(r.CreatedAt),
		})
	}
	return out, nil
}

// DeleteBlocklist removes one entry (the release becomes grabbable again).
func (d *DB) DeleteBlocklist(ctx context.Context, id int64) error {
	n, err := d.Write.DeleteBlocklist(ctx, id)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- notifiers (Phase 3) ----

// AddNotifier stores a notifier configuration.
func (d *DB) AddNotifier(ctx context.Context, n ports.NotifierConfig) (int64, error) {
	settings, _ := json.Marshal(n.Settings)
	if n.Settings == nil {
		settings = []byte("{}")
	}
	return d.Write.InsertNotifier(ctx, sqlitegen.InsertNotifierParams{
		Type: n.Type, Name: n.Name, Settings: string(settings),
		OnGrab: boolInt(n.OnGrab), OnImport: boolInt(n.OnImport),
		OnFailed: boolInt(n.OnFailed), OnHealth: boolInt(n.OnHealth),
		Enabled: boolInt(n.Enabled),
	})
}

func notifierToPort(r sqlitegen.Notifier) ports.NotifierConfig {
	var settings map[string]string
	_ = json.Unmarshal([]byte(r.Settings), &settings)
	var features []string
	_ = json.Unmarshal([]byte(r.Features), &features)
	return ports.NotifierConfig{
		ID: r.ID, Type: r.Type, Name: r.Name, Settings: settings,
		OnGrab: r.OnGrab != 0, OnImport: r.OnImport != 0,
		OnFailed: r.OnFailed != 0, OnHealth: r.OnHealth != 0,
		Enabled: r.Enabled != 0, Features: features, FeaturesAt: r.FeaturesAt,
	}
}

// SetDeliveryRemovedSent records whether a moved request's POST carried
// removed_paths, so a later read of the request is judged by what was sent.
func (d *DB) SetDeliveryRemovedSent(ctx context.Context, id int64, sent bool) error {
	_, err := d.W.ExecContext(ctx, `UPDATE notifier_deliveries SET removed_sent=? WHERE id=?`, boolInt(sent), id)
	return err
}

// SetNotifierFeatures stores what the notifier's far side said it supports
// (contract amendment 5.3).
func (d *DB) SetNotifierFeatures(ctx context.Context, id int64, features []string) error {
	if features == nil {
		features = []string{}
	}
	raw, err := json.Marshal(features)
	if err != nil {
		return err
	}
	_, err = d.W.ExecContext(ctx, `UPDATE notifiers SET features=?, features_at=? WHERE id=?`, string(raw), time.Now().UnixMilli(), id)
	return err
}

// ListNotifiers returns every stored notifier.
func (d *DB) ListNotifiers(ctx context.Context) ([]ports.NotifierConfig, error) {
	rows, err := d.Read.ListNotifiers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ports.NotifierConfig, 0, len(rows))
	for _, r := range rows {
		out = append(out, notifierToPort(r))
	}
	return out, nil
}

// GetNotifier returns one notifier or ErrNotFound.
func (d *DB) GetNotifier(ctx context.Context, id int64) (ports.NotifierConfig, error) {
	r, err := d.Read.GetNotifier(ctx, id)
	if err != nil {
		return ports.NotifierConfig{}, wrapNotFound(err)
	}
	return notifierToPort(r), nil
}

// UpdateNotifier replaces a notifier in place.
//
// Editing used to mean delete-and-recreate, which changed the id — and the
// id is what the delivery log hangs off. Changing a URL should not throw
// away the record of every delivery that came before it.
func (d *DB) UpdateNotifier(ctx context.Context, n ports.NotifierConfig) error {
	settings, _ := json.Marshal(n.Settings)
	if n.Settings == nil {
		settings = []byte("{}")
	}
	return d.Write.UpdateNotifier(ctx, sqlitegen.UpdateNotifierParams{
		Type: n.Type, Name: n.Name, Settings: string(settings),
		OnGrab: boolInt(n.OnGrab), OnImport: boolInt(n.OnImport),
		OnFailed: boolInt(n.OnFailed), OnHealth: boolInt(n.OnHealth),
		Enabled: boolInt(n.Enabled), ID: n.ID,
	})
}

// DeleteNotifier removes a notifier and the deliveries that belonged to it.
func (d *DB) DeleteNotifier(ctx context.Context, id int64) error {
	// No foreign key on notifier_deliveries — deliveries outlive nothing,
	// but they must not outlive their notifier and become rows nobody can
	// name. Cleared first so a failure leaves orphans rather than a
	// notifier that cannot be removed.
	if err := d.Write.DeleteDeliveriesForNotifier(ctx, id); err != nil {
		return err
	}
	return d.Write.DeleteNotifier(ctx, id)
}

// ---- notification deliveries (plan §5.5) ----

// Delivery is one attempt-tracked notification. A row with an
// IdempotencyKey is a sub-delivery: one directory of one publication for one
// notifier (contract section 4.1).
type Delivery struct {
	ID         int64  `json:"id"`
	NotifierID int64  `json:"notifierId"`
	DownloadID int64  `json:"downloadId,omitempty"`
	Event      string `json:"event"`
	Payload    string `json:"-"`
	Attempts   int64  `json:"attempts"`
	LastError  string `json:"lastError,omitempty"`
	Result     string `json:"result,omitempty"`
	Status     string `json:"status"` // pending | ok | failed
	NextAt     int64  `json:"nextAt,omitempty"`
	CreatedAt  int64  `json:"createdAt"`
	UpdatedAt  int64  `json:"updatedAt"`

	PublicationID   int64                `json:"publicationId,omitempty"`
	Directory       string               `json:"directory,omitempty"`
	IdempotencyKey  string               `json:"idempotencyKey,omitempty"`
	Attempt         int64                `json:"attempt"`
	ExpectedFiles   []ports.ExpectedFile `json:"expectedFiles,omitempty"`
	RemoteRequestID string               `json:"remoteRequestId,omitempty"`
	RemoteState     string               `json:"remoteState,omitempty"`
	WaitingOn       string               `json:"waitingOn,omitempty"`
	VisibleAt       int64                `json:"visibleAt,omitempty"`
	ItemIDs         []int64              `json:"itemIds,omitempty"`
	OperationID     string               `json:"operationId,omitempty"`
	// RemovedSent: the last POST of this moved request carried removed_paths.
	RemovedSent bool  `json:"removedSent,omitempty"`
	MediaItemID int64 `json:"mediaItemId,omitempty"`
	// FileResults is Cinema's answer for each expected file at the last
	// read-back, so an episode of a season pack has its own in-cinema state.
	FileResults []DeliveryFileResult `json:"fileResults,omitempty"`
}

// DeliveryFileResult is Cinema's read-back for one expected file:
// placed{item_id, bytes, mtime_ns}, skipped{reason} or missing. Matched is
// set when a placed file has the bytes and mtime_ns the import left it with.
type DeliveryFileResult struct {
	Path    string `json:"path"`
	State   string `json:"state"` // placed | skipped | missing
	ItemID  int64  `json:"itemId,omitempty"`
	Bytes   int64  `json:"bytes,omitempty"`
	MtimeNs int64  `json:"mtimeNs,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Matched bool   `json:"matched"`
	// Code and Warning are set on the entry of a removed path (State
	// present or retained) that cinema answered with a lasting warning: the
	// panel and the delivery log read the verdict from here, not from text.
	Code    string `json:"code,omitempty"`
	Warning string `json:"warning,omitempty"`
}

// RequestKey is the key Cinema sees for this attempt: "<key>/<attempt>".
func (d Delivery) RequestKey() string {
	if d.IdempotencyKey == "" {
		return ""
	}
	return fmt.Sprintf("%s/%d", d.IdempotencyKey, d.Attempt)
}

func deliveryFrom(r sqlitegen.NotifierDelivery) Delivery {
	d := Delivery{
		ID: r.ID, NotifierID: r.NotifierID, DownloadID: r.DownloadID,
		Event: r.Event, Payload: r.Payload, Attempts: r.Attempts,
		LastError: r.LastError, Result: r.Result, Status: r.Status,
		NextAt: r.NextAt, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		PublicationID: r.PublicationID, Directory: r.Directory, IdempotencyKey: r.IdempotencyKey,
		Attempt: r.Attempt, RemoteRequestID: r.RemoteRequestID, RemoteState: r.RemoteState,
		WaitingOn: r.WaitingOn, VisibleAt: r.VisibleAt, OperationID: r.OperationID, RemovedSent: r.RemovedSent != 0, MediaItemID: r.MediaItemID,
	}
	_ = json.Unmarshal([]byte(r.ExpectedFilesJson), &d.ExpectedFiles)
	_ = json.Unmarshal([]byte(r.ItemIdsJson), &d.ItemIDs)
	_ = json.Unmarshal([]byte(r.FileResultsJson), &d.FileResults)
	return d
}

// OutboxWrite is one notifier_deliveries row written with the import that
// implies it. A row with an IdempotencyKey is a sub-delivery; writing the
// same (notifier, key) again — the same directory of the same publication
// imported again — refreshes it with the new expected files and advances its
// attempt, so Cinema scans afresh.
type OutboxWrite struct {
	NotifierID     int64
	DownloadID     int64
	MediaItemID    int64
	PublicationID  int64
	Directory      string
	IdempotencyKey string
	ExpectedFiles  []ports.ExpectedFile
	Event          string
	Payload        string
	// OperationID keys a Re-match's sub-delivery (op/<id>/<dir-hash>).
	OperationID string
	// Hold writes the row not due: it is released when the operation that
	// wrote it says so (an Offload's request waits until the files are gone).
	Hold bool
	// NotBefore allows an absence-probing delivery to survive interruption
	// while giving its filesystem operation time to finish.
	NotBefore time.Time
}

// holdUntil is next_at of a held sub-delivery: far enough that the dispatcher
// never finds it due until ReleaseOffloadDeliveries sets a real time.
const holdUntil = int64(1) << 60

// insertOutboxTx writes outbox rows inside the caller's transaction.
func insertOutboxTx(ctx context.Context, tx *sql.Tx, rows []OutboxWrite, now int64) error {
	for _, o := range rows {
		expected := "[]"
		if len(o.ExpectedFiles) > 0 {
			raw, err := json.Marshal(o.ExpectedFiles)
			if err != nil {
				return err
			}
			expected = string(raw)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO notifier_deliveries
			(notifier_id, download_id, media_item_id, publication_id, directory, idempotency_key, expected_files_json, event, payload, next_at, created_at, updated_at, operation_id)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT (notifier_id, idempotency_key) WHERE idempotency_key != '' DO UPDATE SET
				expected_files_json=excluded.expected_files_json, payload=excluded.payload, status='pending', attempts=0,
				attempt=attempt+1, last_error='', result='', remote_request_id='', remote_state='', waiting_on='',
				visible_at=0, item_ids_json='[]', file_results_json='[]', next_at=excluded.next_at, created_at=excluded.created_at, updated_at=excluded.updated_at`,
			o.NotifierID, o.DownloadID, o.MediaItemID, o.PublicationID, o.Directory, o.IdempotencyKey, expected, o.Event, o.Payload, nextAt(o, now), now, now, o.OperationID); err != nil {
			return err
		}
	}
	return nil
}

// EnqueueDeliveries writes outbox rows, due now, in one transaction.
func (d *DB) EnqueueDeliveries(ctx context.Context, rows []OutboxWrite) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := insertOutboxTx(ctx, tx, rows, time.Now().UnixMilli()); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordImported records an import that did not come from a publication (a
// legacy client's payload, a manual import): its history row, its outbox rows
// and the start of its import_to_cinema_visible timing, in one transaction.
func (d *DB) RecordImported(ctx context.Context, h HistoryWrite, outbox []OutboxWrite, starts []TimingStart) error {
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	if err := insertHistoryTx(ctx, d.Write.WithTx(tx), h, now); err != nil {
		return err
	}
	if err := insertOutboxTx(ctx, tx, outbox, now); err != nil {
		return err
	}
	if err := startTimingsTx(ctx, tx, starts, now); err != nil {
		return err
	}
	return tx.Commit()
}

// startTimingsTx opens pipeline_timings rows inside the caller's transaction
// (first start wins).
func startTimingsTx(ctx context.Context, tx *sql.Tx, starts []TimingStart, now int64) error {
	for _, t := range starts {
		if _, err := tx.ExecContext(ctx, `INSERT INTO pipeline_timings (transfer, download_id, kind, started_at) VALUES (?,?,?,?) ON CONFLICT (kind, transfer) DO NOTHING`,
			t.Transfer, t.DownloadID, t.Kind, now); err != nil {
			return err
		}
	}
	return nil
}

// DueDeliveries returns pending deliveries whose time has come.
func (d *DB) DueDeliveries(ctx context.Context, nowMs, limit int64) ([]Delivery, error) {
	rows, err := d.Read.DueDeliveries(ctx, sqlitegen.DueDeliveriesParams{
		NextAt: nowMs, Limit: limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]Delivery, 0, len(rows))
	for _, r := range rows {
		out = append(out, deliveryFrom(r))
	}
	return out, nil
}

// DeliveryTiming says what settling a sub-delivery does to its transfer's
// import_to_cinema_visible timing.
type DeliveryTiming struct {
	Transfer string // the timing's key; "" touches nothing
	// Discard drops the open timing: the far side does not report results,
	// so the seam cannot be measured for this import.
	Discard bool
}

// SettleDelivery writes the outcome of one attempt. A sub-delivery that has
// just become visible closes its transfer's import_to_cinema_visible timing
// when no other sub-delivery of the same import is still pending.
func (d *DB) SettleDelivery(ctx context.Context, del Delivery, timing DeliveryTiming) error {
	return d.settleDelivery(ctx, nil, del, timing)
}

var ErrDeliveryChanged = errors.New("delivery changed while the attempt was running")

func (d *DB) SettleDeliveryAttempt(ctx context.Context, starting, settled Delivery, timing DeliveryTiming) error {
	return d.settleDelivery(ctx, &starting, settled, timing)
}

func (d *DB) settleDelivery(ctx context.Context, starting *Delivery, del Delivery, timing DeliveryTiming) error {
	items := "[]"
	if len(del.ItemIDs) > 0 {
		raw, err := json.Marshal(del.ItemIDs)
		if err != nil {
			return err
		}
		items = string(raw)
	}
	results := "[]"
	if len(del.FileResults) > 0 {
		raw, err := json.Marshal(del.FileResults)
		if err != nil {
			return err
		}
		results = string(raw)
	}
	tx, err := d.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if starting != nil {
		var pending bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notifier_deliveries
			WHERE id=? AND status='pending' AND attempt=? AND attempts=?)`,
			del.ID, starting.Attempt, starting.Attempts).Scan(&pending)
		if err != nil {
			return err
		}
		if !pending {
			return ErrDeliveryChanged
		}
	}
	now := time.Now().UnixMilli()
	if err := d.Write.WithTx(tx).SettleDelivery(ctx, sqlitegen.SettleDeliveryParams{
		Attempts: del.Attempts, LastError: del.LastError, Result: del.Result,
		Status: del.Status, NextAt: del.NextAt, Attempt: del.Attempt,
		RemoteRequestID: del.RemoteRequestID, RemoteState: del.RemoteState,
		WaitingOn: del.WaitingOn, VisibleAt: del.VisibleAt, ItemIdsJson: items,
		FileResultsJson: results, UpdatedAt: now, ID: del.ID,
	}); err != nil {
		return err
	}
	switch {
	case timing.Transfer == "":
	case timing.Discard:
		if _, err := tx.ExecContext(ctx, `DELETE FROM pipeline_timings WHERE kind=? AND transfer=? AND ended_at=0`,
			TimingImportToCinemaVisible, timing.Transfer); err != nil {
			return err
		}
	case del.VisibleAt > 0 || del.RemoteState == ports.ScanOutsideRoots:
		// An out-of-scope host does not determine visibility. It may be the
		// last to settle, so use the latest confirmation from an applicable host.
		var pending, visibleAt int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN status='pending' THEN 1 END), COALESCE(MAX(visible_at),0)
			FROM notifier_deliveries WHERE download_id=? AND publication_id=? AND idempotency_key!=''`,
			del.DownloadID, del.PublicationID).Scan(&pending, &visibleAt); err != nil {
			return err
		}
		if pending == 0 && visibleAt > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE pipeline_timings SET ended_at=MAX(?,started_at) WHERE kind=? AND transfer=? AND ended_at=0`,
				visibleAt, TimingImportToCinemaVisible, timing.Transfer); err != nil {
				return err
			}
		}
		if pending == 0 && visibleAt == 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM pipeline_timings WHERE kind=? AND transfer=? AND ended_at=0`,
				TimingImportToCinemaVisible, timing.Transfer); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// RetryDelivery puts one failed delivery back on the queue, due now, with a
// fresh attempt schedule. ErrNotFound when the row does not exist, belongs to
// another notifier, or is not failed — a delivery that is pending or ok has
// nothing to retry, and saying "not found" for it keeps the answer to one
// question: is there a failed delivery here to requeue?
//
// The last error is kept on the row until the next attempt overwrites it:
// the log should still say why it failed while it is waiting to go again.
// The result is not: a partial delivery's "2 of 3 directories" answer
// belongs to the run that failed, not to the one that has not happened.
func (d *DB) RetryDelivery(ctx context.Context, notifierID, id int64) (Delivery, error) {
	now := time.Now().UnixMilli()
	r, err := d.Write.RetryDelivery(ctx, sqlitegen.RetryDeliveryParams{
		NextAt: now, UpdatedAt: now, ID: id, NotifierID: notifierID,
	})
	if err != nil {
		return Delivery{}, wrapNotFound(err)
	}
	return deliveryFrom(r), nil
}

// RetryFailedDeliveries requeues every failed delivery of one notifier and
// returns how many it requeued. Zero is not an error.
func (d *DB) RetryFailedDeliveries(ctx context.Context, notifierID int64) (int64, error) {
	now := time.Now().UnixMilli()
	return d.Write.RetryFailedDeliveries(ctx, sqlitegen.RetryFailedDeliveriesParams{
		NextAt: now, UpdatedAt: now, NotifierID: notifierID,
	})
}

// ListDeliveries returns a notifier's most recent deliveries, newest first.
func (d *DB) ListDeliveries(ctx context.Context, notifierID, limit int64) ([]Delivery, error) {
	rows, err := d.Read.ListDeliveries(ctx, sqlitegen.ListDeliveriesParams{
		NotifierID: notifierID, Limit: limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]Delivery, 0, len(rows))
	for _, r := range rows {
		out = append(out, deliveryFrom(r))
	}
	return out, nil
}

// ListItemDeliveries returns an item's sub-deliveries, newest first.
func (d *DB) ListItemDeliveries(ctx context.Context, itemID, limit int64) ([]Delivery, error) {
	rows, err := d.Read.ListItemDeliveries(ctx, sqlitegen.ListItemDeliveriesParams{MediaItemID: itemID, Limit: limit})
	if err != nil {
		return nil, err
	}
	out := make([]Delivery, 0, len(rows))
	for _, r := range rows {
		out = append(out, deliveryFrom(r))
	}
	return out, nil
}

// ---- calendar (Phase 3) ----

// CalendarEntry is one dated library event: an episode airing or a
// movie/book release.
type CalendarEntry struct {
	Date        string `json:"date"` // ISO date
	Kind        string `json:"kind"` // episode | movie | book
	MediaItemID int64  `json:"mediaItemId"`
	Title       string `json:"title"`
	Detail      string `json:"detail"` // "S01E03 — Pilot", "by Author", ""
	HasFile     bool   `json:"hasFile"`
	// External ids, so a consumer can resolve this entry against its OWN
	// library instead of matching on the title. For an episode these are the
	// SHOW's ids — an episode's own identity is not what names the series it
	// belongs to, and the thing a reader wants beside "S04E02" is the show.
	TmdbID int64  `json:"tmdbId,omitempty"`
	ImdbID string `json:"imdbId,omitempty"`

	// Presentation extras, added with the calendar rebuild. Every one of
	// them is additive: `detail` still carries the same string it always
	// did, because plurx parses it in production (internal/api/callers.go).
	PosterPath    string `json:"posterPath,omitempty"`
	Runtime       int    `json:"runtime,omitempty"` // minutes; 0 = unknown
	Monitored     bool   `json:"monitored"`
	SeasonNumber  int    `json:"seasonNumber,omitempty"`  // episodes
	EpisodeNumber int    `json:"episodeNumber,omitempty"` // episodes
	EpisodeTitle  string `json:"episodeTitle,omitempty"`  // episodes
	Network       string `json:"network,omitempty"`       // episodes
	// AirsTime and AirsTimezone are the show's slot as stored (ADR 0016) —
	// the API layer composes them with Date into a UTC instant. They stay
	// here rather than being composed in this package because composing is
	// presentation, and this one is the storage seam.
	AirsTime     string `json:"-"`
	AirsTimezone string `json:"-"`
}

// Calendar returns episodes airing and movies/books released in [start, end]
// (ISO dates, inclusive), merged and date-ordered.
func (d *DB) Calendar(ctx context.Context, start, end string) ([]CalendarEntry, error) {
	eps, err := d.Read.ListEpisodesAiring(ctx, sqlitegen.ListEpisodesAiringParams{
		AirDate: start, AirDate_2: end,
	})
	if err != nil {
		return nil, err
	}
	items, err := d.Read.ListItemsReleasedBetween(ctx, sqlitegen.ListItemsReleasedBetweenParams{
		ReleaseDate: start, ReleaseDate_2: end,
	})
	if err != nil {
		return nil, err
	}
	out := make([]CalendarEntry, 0, len(eps)+len(items))
	for _, e := range eps {
		detail := fmt.Sprintf("S%02dE%02d", e.SeasonNumber, e.EpisodeNumber)
		if e.EpisodeTitle != "" {
			detail += " — " + e.EpisodeTitle
		}
		out = append(out, CalendarEntry{
			Date: e.AirDate, Kind: "episode", MediaItemID: e.MediaItemID,
			Title: e.SeriesTitle, Detail: detail, HasFile: e.HasFile,
			TmdbID: e.TmdbID, ImdbID: e.ImdbID,
			PosterPath: e.PosterPath, Runtime: int(e.Runtime),
			Monitored:    e.Monitored != 0,
			SeasonNumber: int(e.SeasonNumber), EpisodeNumber: int(e.EpisodeNumber),
			EpisodeTitle: e.EpisodeTitle, Network: e.Network,
			AirsTime: e.AirsTime, AirsTimezone: e.AirsTimezone,
		})
	}
	for _, m := range items {
		detail := ""
		if m.Author != "" {
			detail = "by " + m.Author
		}
		out = append(out, CalendarEntry{
			Date: m.ReleaseDate, Kind: m.Kind, MediaItemID: m.ID,
			Title: m.Title, Detail: detail, HasFile: m.HasFile,
			TmdbID: m.TmdbID, ImdbID: m.ImdbID,
			PosterPath: m.PosterPath, Runtime: int(m.Runtime),
			Monitored: m.Monitored != 0,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date < out[j].Date
		}
		return out[i].Title < out[j].Title
	})
	return out, nil
}

// ---- custom formats (Phase 5) ----

// AddCustomFormat stores a scoring rule.
func (d *DB) AddCustomFormat(ctx context.Context, f format.CustomFormat) (int64, error) {
	id, err := d.Write.InsertCustomFormat(ctx, sqlitegen.InsertCustomFormatParams{
		Name: f.Name, Pattern: f.Pattern, Score: int64(f.Score),
	})
	if isConstraint(err) {
		return 0, ErrDuplicate
	}
	return id, err
}

// ListCustomFormats returns every scoring rule.
func (d *DB) ListCustomFormats(ctx context.Context) ([]format.CustomFormat, error) {
	rows, err := d.Read.ListCustomFormats(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]format.CustomFormat, 0, len(rows))
	for _, r := range rows {
		out = append(out, format.CustomFormat{
			ID: r.ID, Name: r.Name, Pattern: r.Pattern, Score: int(r.Score),
		})
	}
	return out, nil
}

// DeleteCustomFormat removes a scoring rule.
func (d *DB) DeleteCustomFormat(ctx context.Context, id int64) error {
	n, err := d.Write.DeleteCustomFormat(ctx, id)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- import lists (Phase 5) ----

// ImportList is one auto-add source.
type ImportList struct {
	ID               int64             `json:"id"`
	Name             string            `json:"name"`
	Type             string            `json:"type"`
	Config           map[string]string `json:"config"`
	Kind             string            `json:"kind"`
	RootFolderID     int64             `json:"rootFolderId"`
	QualityProfileID int64             `json:"qualityProfileId"`
	Monitored        bool              `json:"monitored"`
	Enabled          bool              `json:"enabled"`
}

// AddImportList stores a list source.
func (d *DB) AddImportList(ctx context.Context, l ImportList) (int64, error) {
	cfg, _ := json.Marshal(l.Config)
	if l.Config == nil {
		cfg = []byte("{}")
	}
	return d.Write.InsertImportList(ctx, sqlitegen.InsertImportListParams{
		Name: l.Name, Type: l.Type, Config: string(cfg), Kind: l.Kind,
		RootFolderID: l.RootFolderID, QualityProfileID: l.QualityProfileID,
		Monitored: boolInt(l.Monitored), Enabled: boolInt(l.Enabled),
	})
}

// ListImportLists returns every list source.
func (d *DB) ListImportLists(ctx context.Context) ([]ImportList, error) {
	rows, err := d.Read.ListImportLists(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]ImportList, 0, len(rows))
	for _, r := range rows {
		var cfg map[string]string
		_ = json.Unmarshal([]byte(r.Config), &cfg)
		out = append(out, ImportList{
			ID: r.ID, Name: r.Name, Type: r.Type, Config: cfg, Kind: r.Kind,
			RootFolderID: r.RootFolderID, QualityProfileID: r.QualityProfileID,
			Monitored: r.Monitored != 0, Enabled: r.Enabled != 0,
		})
	}
	return out, nil
}

// DeleteImportList removes a list source.
func (d *DB) DeleteImportList(ctx context.Context, id int64) error {
	n, err := d.Write.DeleteImportList(ctx, id)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- bulk edit (Phase 5) ----

// BulkUpdateItem applies the non-nil fields to one media item, and reports
// ErrNotFound when there was no such item.
//
// The row count is the whole point. `UPDATE ... WHERE id = ?` succeeds against
// nothing, so returning the bare error let the mass editor count ids that do
// not exist: POST /library/bulk with one bogus id answered
// {"updated": 1}, telling the user it had changed a row it had not.
func (d *DB) BulkUpdateItem(ctx context.Context, id int64, monitored *bool, profileID *int64) error {
	p := sqlitegen.UpdateMediaItemBulkParams{ID: id, UpdatedAt: time.Now().UnixMilli()}
	if monitored != nil {
		p.Monitored = sql.NullInt64{Int64: boolInt(*monitored), Valid: true}
	}
	if profileID != nil {
		p.QualityProfileID = sql.NullInt64{Int64: *profileID, Valid: true}
	}
	n, err := d.Write.UpdateMediaItemBulk(ctx, p)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func nextAt(o OutboxWrite, now int64) int64 {
	if o.Hold {
		return holdUntil
	}
	if !o.NotBefore.IsZero() {
		return max(o.NotBefore.UnixMilli(), now)
	}
	return now
}
