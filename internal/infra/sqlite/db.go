// Package sqlite owns Monarr's storage: one SQLite file in the data dir,
// WAL mode, goose migrations embedded in the binary, sqlc-generated queries.
//
// Single-writer discipline (ADR 0004): all writes flow through W, a pool
// capped at one connection; reads use the R pool. This sidesteps SQLite's
// write-lock contention entirely at homelab scale.
package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	_ "modernc.org/sqlite"

	sqlitegen "github.com/pjunod/monarr/internal/infra/sqlite/gen"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// FileName is the database file created inside the data dir.
const FileName = "monarr.db"

// DB bundles the write handle, the read pool, and sqlc query objects bound
// to each.
type DB struct {
	W     *sql.DB // single-connection write handle
	R     *sql.DB // read pool
	Write *sqlitegen.Queries
	Read  *sqlitegen.Queries
	Path  string
}

// Open creates the data dir, proves it is writable, then opens the database
// with WAL mode and sane pragmas and verifies connectivity. Call Migrate
// before first use.
//
// The writability check runs first on purpose: a root-owned bind mount
// otherwise fails several layers down as an opaque driver error that says
// nothing about ownership (see CheckDataDir).
func Open(dataDir string) (*DB, error) {
	if err := CheckDataDir(dataDir); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, FileName)
	dsn := "file:" + path +
		"?_pragma=busy_timeout(5000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=foreign_keys(1)" +
		"&_pragma=synchronous(FULL)"

	w, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: opening write handle: %w", err)
	}
	w.SetMaxOpenConns(1)

	r, err := sql.Open("sqlite", dsn)
	if err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("sqlite: opening read pool: %w", err)
	}
	r.SetMaxOpenConns(4)

	db := &DB{
		W:     w,
		R:     r,
		Write: sqlitegen.New(w),
		Read:  sqlitegen.New(r),
		Path:  path,
	}
	if err := w.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: ping: %w", err)
	}
	return db, nil
}

// Migrate applies all embedded goose migrations through the write handle.
func (d *DB) Migrate(ctx context.Context) error {
	goose.SetBaseFS(migrationsFS)
	goose.SetLogger(goose.NopLogger())
	if err := goose.SetDialect("sqlite3"); err != nil {
		return fmt.Errorf("sqlite: setting goose dialect: %w", err)
	}
	if err := d.preflightDropV1(ctx); err != nil {
		return err
	}
	if err := goose.UpContext(ctx, d.W, "migrations"); err != nil {
		return fmt.Errorf("sqlite: migrating: %w", err)
	}
	return d.verifySchema(ctx)
}

// Columns the query layer depends on and that a migration is supposed to
// have added. Deliberately not the whole schema — this is a tripwire for one
// specific failure, not a substitute for the migrations.
var requiredColumns = []struct{ table, column string }{
	{"household_request_decisions", "account_id"}, {"cinema_connection", "client_secret"}, {"cinema_links", "generation"}, {"cinema_handoffs", "grant_secret"}, {"household_sessions", "integration_grant"}, {"household_request_targets", "approval_generation"}, {"household_download_origins", "generation"}, {"household_accounts", "credential_generation"}, {"household_sessions", "link_generation"}, {"household_invites", "consumed_by"}, {"household_security", "established"}, {"library_presence_roots", "generation"}, {"library_presence_observations", "root_generation"}, {"library_presence_observations", "presence_fingerprint"}, {"library_presence_bootstrap_files", "file_generation"}, {"library_presence_observations", "present_file_ids"}, {"library_presence_roots", "identity"},
	{"import_attempt_stages", "state"}, {"import_attempt_controls", "attempt_epoch"}, {"import_attempt_files", "outcome"}, {"import_publication_authorizations", "resolution"},
	{"acquisition_plans", "decision"},
	{"release_measurements", "tier"},
	{"release_outcomes", "standing"},
	{"release_short_deliveries", "download_key"},
	{"downloads", "plan_id"}, {"downloads", "submission_phase"}, {"downloads", "reserved_episodes"},
	{"downloads", "observation"}, {"downloads", "cleanup_pending"},
	{"downloads", "activity_dismissed"},
	{"media_items", "offloaded_at"}, {"seasons", "offloaded_at"}, {"episodes", "offloaded_at"},
	{"indexers", "daily_request_cap"}, {"indexers", "next_rss_at"},
	{"indexer_request_usage", "requested_at"},
	{"media_items", "monitor"}, {"media_items", "monitor_since"}, {"media_items", "monitor_season"},
	{"media_items", "ratings_fetched_at"},
	{"downloads", "transfer"},
	{"completed_receipts", "path"},
	{"completed_scans", "report"},
	{"download_clients", "mode"},
	{"media_items", "book_type"},
	{"media_copies", "book_type"},
	{"downloads", "match_evidence"},
	{"downloads", "generation_key"}, {"downloads", "intent"}, {"downloads", "request_id"},
	{"downloads", "request_fingerprint"}, {"downloads", "blacklist_override"}, {"downloads", "delivery_expected"}, {"downloads", "request_token_idempotent"}, {"downloads", "manual_retry_at"}, {"downloads", "manual_retry_attempts"}, {"downloads", "manual_blocked_at"},
	{"media_aliases", "normalized_title"},
	{"media_identity_sources", "countries"},
	{"media_files", "audio_languages"},
	{"pipeline_timings", "started_at"},
	{"downloads", "runner_outcome"}, {"downloads", "provisional"}, {"downloads", "deadline_at"}, {"downloads", "runner_stage"},
	{"publications", "cohort"}, {"publications", "cleanup_paused_at"}, {"publications", "import_attempts"}, {"publications", "last_stop"}, {"publications", "retry_at"}, {"publications", "hold_since"}, {"publications", "holds"}, {"publication_files", "outcome"}, {"replacement_grabs", "next_at"},
	{"wantable_attempts", "download_id"}, {"runner_history_cursors", "incarnation"},
	{"notifier_deliveries", "idempotency_key"}, {"notifier_deliveries", "attempt"}, {"notifier_deliveries", "visible_at"},
	{"media_items", "origin"}, {"notifier_deliveries", "operation_id"}, {"notifiers", "features"},
	{"downloads", "rate_bps"}, {"downloads", "remaining_bytes"}, {"downloads", "runner_stage_at"},
	{"rematch_operations", "dismissed_at"}, {"notifier_deliveries", "media_item_id"}, {"notifier_deliveries", "file_results_json"}, {"search_records", "trigger"}, {"search_records", "deferred"},
	{"runner_history_cursors", "deliveries_after"}, {"runner_history_cursors", "history_read"}, {"storage_change_review_paths", "path"},
	{"media_files", "hdr_tier"}, {"media_items", "disc_el"},
	{"root_folders", "device_id"}, {"root_folders", "free_floor_bytes"}, {"root_folders", "import_concurrency"},
	{"after_watching_rules", "acknowledged_at"}, {"after_watching_runs", "state"}, {"offload_operations", "after_watching_run_id"},
	{"plurx_watched", "user_id"}, {"plurx_watched", "unwatched_at"}, {"plurx_watch_seq", "seq"},
	{"binge_plans", "budget_bytes"}, {"binge_plans", "dormant_since"}, {"binge_plans", "accepted_at"}, {"binge_members", "clock_ms"}, {"binge_holds", "holder_ref"}, {"binge_sync", "seq"},
	{"binge_targets", "expected_bytes"}, {"binge_targets", "episode_searched"}, {"binge_download_origins", "plan_id"}, {"media_files", "binge_plan_id"}, {"binge_reacquire", "plan_id"}, {"binge_plans", "ended_by"}, {"binge_targets", "max_bytes"},
	{"binge_targets", "priority"}, {"binge_download_origins", "runner_priority"}, {"binge_download_origins", "runner_priority_next"}, {"binge_members", "gone_at"},
}

// verifySchema refuses to start on a database that goose considers migrated
// but isn't.
//
// goose identifies a migration solely by the number in its filename, so two
// branches that both add an `0020_*.sql` collide: the first to run records
// version 20 and the second is skipped permanently, without an error. The
// symptom surfaces much later and somewhere else — a "SQL logic error: table
// download_clients has no column named mode" in the settings UI, from a
// binary whose code is entirely correct. That is a miserable thing to debug
// from the far end.
//
// So the check happens here, where the cause is still visible, and it is
// fatal: a database missing a column the query layer writes to is not a
// degraded server, it is one that will fail at some unpredictable later
// moment. Migration 21 repairs the known instance of this; this exists to
// name the next one out loud.
func (d *DB) verifySchema(ctx context.Context) error {
	var missing []string
	for _, want := range requiredColumns {
		ok, err := columnExists(ctx, d.R, want.table, want.column)
		if err != nil {
			return fmt.Errorf("sqlite: verifying schema: %w", err)
		}
		if !ok {
			missing = append(missing, want.table+"."+want.column)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	version, err := goose.GetDBVersionContext(ctx, d.R)
	if err != nil {
		version = -1
	}
	return fmt.Errorf(
		"sqlite: the database reports schema version %d, but %s %s missing — a "+
			"migration was recorded as applied without running, which happens when two "+
			"branches add migrations with the same number. Check goose_db_version against "+
			"the files in internal/infra/sqlite/migrations",
		version, strings.Join(missing, ", "), plural(len(missing), "is", "are"))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// SchemaVersion reports the current goose migration version.
func (d *DB) SchemaVersion(ctx context.Context) (int64, error) {
	return goose.GetDBVersionContext(ctx, d.R)
}

// Checkpoint truncates the WAL. Run periodically by the scheduler so the
// -wal file doesn't grow without bound between backups.
func (d *DB) Checkpoint(ctx context.Context) error {
	_, err := d.W.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE);")
	return err
}

// SetMeta upserts a key in app_meta. Exposed as a method so callers outside
// this package never touch the generated query code directly.
func (d *DB) SetMeta(ctx context.Context, key, value string) error {
	return d.Write.SetMeta(ctx, sqlitegen.SetMetaParams{
		Key:       key,
		Value:     value,
		UpdatedAt: time.Now().UnixMilli(),
	})
}

// GetMeta reads a key from app_meta; sql.ErrNoRows if absent.
func (d *DB) GetMeta(ctx context.Context, key string) (string, error) {
	return d.Read.GetMeta(ctx, key)
}

// Ping verifies both handles.
func (d *DB) Ping(ctx context.Context) error {
	if err := d.W.PingContext(ctx); err != nil {
		return err
	}
	return d.R.PingContext(ctx)
}

// Close closes both handles.
func (d *DB) Close() error {
	var first error
	if d.R != nil {
		if err := d.R.Close(); err != nil {
			first = err
		}
	}
	if d.W != nil {
		if err := d.W.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
