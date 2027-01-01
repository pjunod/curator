// Command monarr wires everything together and runs the HTTP server and
// scheduler: config → logging → SQLite (migrate) → event bus → health
// registry → scheduler → API/UI. One process, one SQLite file, one port.
package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	// The calendar composes air times in the network's own timezone (ADR
	// 0016) via time.LoadLocation, which reads /usr/share/zoneinfo — absent
	// from the minimal deploy image. Embedding the database makes every
	// install able to load a zone; without it, times would silently vanish
	// in containers and be right on a developer's laptop.
	_ "time/tzdata"

	"github.com/pjunod/monarr/internal/adapters/dekkoo"
	"github.com/pjunod/monarr/internal/adapters/deluge"
	"github.com/pjunod/monarr/internal/adapters/embedding"
	"github.com/pjunod/monarr/internal/adapters/notify"
	"github.com/pjunod/monarr/internal/adapters/nzbd"
	"github.com/pjunod/monarr/internal/adapters/nzbget"
	"github.com/pjunod/monarr/internal/adapters/omdb"
	"github.com/pjunod/monarr/internal/adapters/openlibrary"
	"github.com/pjunod/monarr/internal/adapters/qbittorrent"
	"github.com/pjunod/monarr/internal/adapters/sabnzbd"
	"github.com/pjunod/monarr/internal/adapters/tmdb"
	"github.com/pjunod/monarr/internal/adapters/torznab"
	"github.com/pjunod/monarr/internal/adapters/trakt"
	"github.com/pjunod/monarr/internal/adapters/transmission"
	"github.com/pjunod/monarr/internal/adapters/tvmaze"
	"github.com/pjunod/monarr/internal/api"
	"github.com/pjunod/monarr/internal/app/acquisition"
	"github.com/pjunod/monarr/internal/app/binge"
	"github.com/pjunod/monarr/internal/app/discover"
	"github.com/pjunod/monarr/internal/app/diskio"
	"github.com/pjunod/monarr/internal/app/health"
	"github.com/pjunod/monarr/internal/app/household"
	"github.com/pjunod/monarr/internal/app/importlist"
	"github.com/pjunod/monarr/internal/app/library"
	"github.com/pjunod/monarr/internal/app/maintenance"
	appnotify "github.com/pjunod/monarr/internal/app/notify"
	"github.com/pjunod/monarr/internal/app/pipeline"
	"github.com/pjunod/monarr/internal/app/recommendation"
	"github.com/pjunod/monarr/internal/app/transfers"
	"github.com/pjunod/monarr/internal/buildinfo"
	"github.com/pjunod/monarr/internal/compat"
	"github.com/pjunod/monarr/internal/infra/bus"
	"github.com/pjunod/monarr/internal/infra/config"
	"github.com/pjunod/monarr/internal/infra/discovery"
	"github.com/pjunod/monarr/internal/infra/jobs"
	"github.com/pjunod/monarr/internal/infra/logging"
	"github.com/pjunod/monarr/internal/infra/scheduler"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(os.Args) > 1 && os.Args[1] == "accounts" {
		if err := runAccounts(ctx, os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "maintenance" {
		if err := runMaintenance(ctx, os.Args[2:], os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "advertise" {
		log := slog.New(slog.NewTextHandler(os.Stderr, nil))
		if err := runAdvertise(ctx, os.Args[2:], os.Stdout, log, discovery.Publish); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return
			}
			log.Error("discovery companion exited with error", "err", err)
			os.Exit(1)
		}
		return
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	log := logging.New(os.Stderr, cfg)
	slog.SetDefault(log)

	if err := run(ctx, cfg, log); err != nil {
		log.Error("monarr exited with error", "err", err)
		// A misconfigured data dir is an operator problem with a one-line
		// fix, and the fix is multi-line prose that slog would escape into
		// unreadable \n literals. Repeat it plainly on stderr.
		var dde *sqlite.DataDirError
		if errors.As(err, &dde) {
			fmt.Fprintf(os.Stderr, "\n%v\n\n", dde)
		}
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	return serve(ctx, cfg, log, nil)
}

// serve is run on a listener the caller already bound (nil: bind cfg.Addr()
// when serving starts). A test hands it a listener bound to port 0, so it
// never picks a free port, releases it, and races another process for it.
func serve(ctx context.Context, cfg config.Config, log *slog.Logger, listener net.Listener) error {
	if listener != nil {
		if addr, ok := listener.Addr().(*net.TCPAddr); ok {
			cfg.Port = addr.Port
		}
	}
	ctx, cancelRun := context.WithCancel(ctx)
	defer log.Info("goodbye") // registered first: registered cleanup precedes it.
	defer cancelRun()
	startedAt := time.Now()
	admission := maintenance.New()
	defer admission.Close()
	log.Info("monarr starting",
		"version", buildinfo.Version, "commit", buildinfo.Commit,
		"addr", cfg.Addr(), "dataDir", cfg.DataDir, "uiEmbedded", api.UIBuilt())

	// Storage.
	db, err := sqlite.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := db.Close(); cerr != nil {
			log.Warn("closing database", "err", cerr)
		}
	}()
	if err := db.Migrate(ctx); err != nil {
		return err
	}
	schemaVersion, err := db.SchemaVersion(ctx)
	if err != nil {
		return err
	}
	log.Info("database ready", "path", db.Path, "schemaVersion", schemaVersion)
	if err := db.SetMeta(ctx, "last_started_at", startedAt.UTC().Format(time.RFC3339)); err != nil {
		log.Warn("could not record startup in app_meta", "err", err)
	}

	// Event bus.
	b := bus.New(log)
	defer b.Close()

	// Metadata provider: TMDB, key read live from settings so it can be
	// set in the UI without a restart. MONARR_TMDB_BASE_URL is an
	// internal override for tests.
	tmdbKey := func(ctx context.Context) (string, error) {
		v, err := db.GetMeta(ctx, api.TMDBKeySetting)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return v, err
	}
	meta := tmdb.New(os.Getenv("MONARR_TMDB_BASE_URL"), tmdbKey)
	// Books (ADR 0006): Open Library needs no key; the env override serves
	// tests, like the TMDB one.
	books := openlibrary.New(os.Getenv("MONARR_OPENLIBRARY_BASE_URL"))
	// Extra ratings (Rotten Tomatoes / IMDb / Metacritic) via OMDb —
	// optional, activated by setting the key in the UI.
	omdbKey := func(ctx context.Context) (string, error) {
		v, err := db.GetMeta(ctx, api.OMDBKeySetting)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return v, err
	}
	extraRatings := omdb.New(os.Getenv("MONARR_OMDB_BASE_URL"), omdbKey)
	// The series chain (ADR 0011). TVmaze needs no key and no account, so it
	// is always on; it is consulted only for series TMDB cannot place, and
	// it supplies TheTVDB ids, which is what keys them for a TVDB adapter
	// later.
	seriesChain := tvmaze.New(os.Getenv("MONARR_TVMAZE_BASE_URL"))

	// Library service.
	lib := library.New(db, meta, b, log).
		WithBooks(books).
		WithRatings(extraRatings).
		WithSeriesProviders(seriesChain).
		// The same client, deliberately: one cache, one rate limiter, and a
		// series refresh that just hydrated through the chain gets its
		// schedule out of the response cache for free (ADR 0016).
		WithAiring(seriesChain)

	// Discovery (ADR 0015): browse rows, read-only, nothing stored. TMDB is
	// always on because its key is already required; Trakt joins it when a
	// client id is set, and drops out of the catalogue when it is not.
	traktDiscover := trakt.New(os.Getenv("MONARR_TRAKT_BASE_URL"), func(ctx context.Context) (string, error) {
		v, err := db.GetMeta(ctx, api.TraktClientIDSetting)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return v, err
	})
	// meta.Summary, not meta.GetSeries: hydrating artwork for a row of shows
	// through GetSeries would fetch every season of every one of them.
	browse := discover.New(log, meta.Summary, meta, traktDiscover, dekkoo.New(os.Getenv("MONARR_DEKKOO_FEED_URL"), meta))
	encoder := embedding.New(cfg.DataDir, os.Getenv("MONARR_EMBED_BINARY"))
	enabled, _ := db.GetMeta(context.Background(), "discovery_semantic_enabled")
	encoder.Enable(enabled == "true")
	defer func() { _ = encoder.Close() }()
	recommendations := recommendation.New(meta, db, encoder)

	// Acquisition: real adapters injected as factories.
	indexerFactory := func(cfg ports.IndexerConfig) ports.Indexer { return torznab.New(cfg) }
	clientFactory := downloadClientForConfig
	acq := acquisition.New(db, b, log, indexerFactory, clientFactory)
	acq.SetAdmission(admission)
	acq.SetItemRescan(lib.ReconcileItemFiles)
	// Pipeline seam timings and the overdue check (pipeline contract v2, M0).
	pipe := pipeline.New(db)
	acq.SetTimings(pipe)
	// The data plane gets its own registry and its own workers. Cancel ctx to
	// stop them; WaitImporters drains, in the same shape the jobs queue uses.
	inflight := transfers.New()
	acq.SetRegistry(inflight)
	// Shared disk I/O view (ADR 0032): advisory claims per device, NFS
	// latency per store and the store map that admission and offloads read.
	// Nothing here is on the playback or download path.
	ioClaims := diskio.NewRegistry()
	ioLatency := diskio.NewMonitor()
	acq.SetDiskIO(ioClaims, ioLatency)
	lib.SetScanClaim(acq.HoldScanClaims)
	// Pipeline v2 cutover, once: every completed directory no publication
	// claims is frozen as the historical cohort before anything can import
	// or clean (contract section 3.4). A later start does nothing.
	if n, err := acq.MarkHistoricalCohort(ctx); err != nil {
		log.Warn("pipeline v2: historical cohort could not be marked; retried at next start", "err", err)
	} else if n > 0 {
		log.Info("pipeline v2: historical cohort marked", "directories", n)
	}
	acq.StartImporters(ctx)
	defer func() { cancelRun(); acq.WaitImporters() }()

	// These application loops own bus/DB calls beyond cancellation. Join
	// their actual return before dependency teardown, including startup errors.
	var loops sync.WaitGroup
	defer func() { cancelRun(); loops.Wait() }()

	// Notifications (Phase 3): bus events fan out to configured targets.
	notifierFactory := func(cfg ports.NotifierConfig) ports.Notifier { return notify.New(cfg) }
	dispatcher := appnotify.New(db, b, log, notifierFactory).WithRegistry(inflight)
	loops.Go(func() { dispatcher.Run(ctx) })
	// The delivery worker runs beside it: a retry scheduled two minutes out
	// has no bus event to wake it, and a dead server must not stall the
	// event loop while it times out.
	loops.Go(func() { dispatcher.RunDeliveries(ctx) })
	loops.Go(func() { ioLatency.RunSampler(ctx, nil, diskio.SampleEvery) })
	loops.Go(func() { acq.RunStoreMap(ctx) })
	loops.Go(func() {
		ioClaims.PollPeers(ctx, func(ctx context.Context) []diskio.PeerSource {
			configs, err := db.ListNotifiers(ctx)
			if err != nil {
				return nil
			}
			var peers []diskio.PeerSource
			for _, cfg := range configs {
				if cfg.Type != "plurx" || !cfg.Enabled {
					continue
				}
				if src, ok := notifierFactory(cfg).(ports.SystemIOSource); ok {
					peers = append(peers, diskio.PeerSource{Name: cfg.Name, Fetch: src.SystemIO})
				}
			}
			return peers
		}, diskio.PeerEvery)
	})

	// API key (Phase 4 compat auth; Phase 5 hardens the native API with it).
	apiKey, err := db.GetMeta(ctx, api.APIKeySetting)
	if errors.Is(err, sql.ErrNoRows) || apiKey == "" {
		buf := make([]byte, 16)
		if _, err := rand.Read(buf); err != nil {
			return fmt.Errorf("generating api key: %w", err)
		}
		apiKey = hex.EncodeToString(buf)
		if err := db.SetMeta(ctx, api.APIKeySetting, apiKey); err != nil {
			return fmt.Errorf("storing api key: %w", err)
		}
		log.Info("generated API key (Settings shows it; consumers use X-Api-Key)")
	} else if err != nil {
		return err
	}
	keyFn := func(ctx context.Context) string {
		v, err := db.GetMeta(ctx, api.APIKeySetting)
		if err != nil {
			return ""
		}
		return v
	}

	// Import lists (Phase 5): external lists auto-add into the library.
	lists := importlist.New(db, lib, importlist.Sources{
		TMDBDiscover: meta.DiscoverMovies,
		TraktList: func(ctx context.Context, clientID, user, slug string) ([]ports.SearchResult, error) {
			// NewStatic, not New: an import list carries its own client id in
			// its config and predates the settings-level one, so a list that
			// works today must keep working with the global field empty.
			return trakt.NewStatic(os.Getenv("MONARR_TRAKT_BASE_URL"), clientID).ListItems(ctx, user, slug)
		},
	}, log)

	// Compat personalities (ADR 0003): Sonarr/Radarr v3 translation surfaces.
	var compatScheduler *scheduler.Scheduler
	compatDeps := compat.Deps{
		Admission: admission,
		TriggerSearch: func(ctx context.Context) error {
			if compatScheduler == nil {
				return fmt.Errorf("scheduler is not running")
			}
			return compatScheduler.TriggerContext(ctx, "backlog.search")
		},
		Log: log, Library: lib, Store: db, APIKey: keyFn,
		ResolveTVDB: meta.FindSeriesByTVDB,
	}
	sonarrShim := compat.NewSonarr(compatDeps)
	radarrShim := compat.NewRadarr(compatDeps)

	// Health checks.
	reg := health.NewRegistry(b)
	reg.Register("database", func(ctx context.Context) health.Result {
		if err := db.Ping(ctx); err != nil {
			return health.Errorf("database unreachable: %v", err)
		}
		return health.OK()
	})
	reg.Register("data-directory", func(ctx context.Context) health.Result {
		// The same probe Open ran at startup, so a mount that goes
		// read-only or gets re-chowned underneath us is reported with the
		// same ownership detail and the same one-line fix.
		if err := sqlite.CheckDataDir(cfg.DataDir); err != nil {
			return health.Errorf("%v", err)
		}
		return health.OK()
	})
	reg.Register("web-ui", func(ctx context.Context) health.Result {
		if !api.UIBuilt() {
			return health.Warn("binary built without web UI (run `make build`); serving fallback page")
		}
		return health.OK()
	})
	reg.Register("library-folders", func(ctx context.Context) health.Result {
		// Two items pointing at one folder: whichever scan runs last decides
		// which of them the files attach to, and the other is a card that
		// looks real and holds nothing. Item folders cannot collide any more
		// (ADR 0020, migration 0032); this still reports a copy folder that
		// another item also claims.
		shared, err := lib.SharedFolders(ctx)
		if err != nil {
			return health.Errorf("cannot read the library: %v", err)
		}
		if len(shared) == 0 {
			return health.OK()
		}
		// Named example, chosen in sorted order so the same library reports
		// the same folder every time rather than a different one per poll.
		paths := make([]string, 0, len(shared))
		for path := range shared {
			paths = append(paths, path)
		}
		sort.Strings(paths)
		first := paths[0]
		return health.Warn(
			"%d folder(s) are claimed by more than one item — e.g. %s is held by %s. "+
				"Delete the extra copy from its item page, or move one item to another folder (files on disk are untouched)",
			len(shared), first, strings.Join(shared[first], " and "))
	})
	// The seams: the other applications in the pipeline, probed through the
	// same adapters that do the real work — so a check passing means the
	// thing that matters would work, not merely that a URL resolves.
	connections := health.NewConnectionMonitor(health.ConnectionDeps{
		Clients:     db.ListDownloadClients,
		Notifiers:   db.ListNotifiers,
		NewClient:   clientFactory,
		NewNotifier: notifierFactory,
		Contacts:    acq.Contacts,
	})
	reg.RegisterGroup(connections.Check)
	// The data plane, checked separately from the control plane. This asks
	// "is work moving", never "can we reach anyone" — the two used to be the
	// same question, and a 20 GB import answered it as a degraded download
	// client. An import that has been running for hours is a real problem
	// and a different one from a client that stopped answering; each now has
	// its own line, and neither can mask the other.
	reg.Register("completed-folders", acq.CompletedHealth)
	reg.Register("pipeline:overdue", pipe.OverdueCheck)
	reg.Register("imports", func(ctx context.Context) health.Result {
		age, running := acq.StalledImports()
		switch {
		case !running:
			return health.Result{Status: health.StatusOK}
		case age > 6*time.Hour:
			return health.Result{Status: health.StatusWarning, Message: fmt.Sprintf(
				"an import has been running for %s — that is long enough to be stuck rather than slow",
				age.Truncate(time.Minute))}
		default:
			return health.Result{Status: health.StatusOK, Message: fmt.Sprintf(
				"importing for %s", age.Truncate(time.Second))}
		}
	})
	reg.Register("metadata-provider", func(ctx context.Context) health.Result {
		key, err := tmdbKey(ctx)
		if err != nil {
			return health.Errorf("cannot read settings: %v", err)
		}
		if key == "" {
			return health.Warn("TMDB API key not set — add it under Settings to search and add media")
		}
		return health.OK()
	})

	// Scheduler.
	sched := scheduler.New(sqlite.NewTaskStore(db), b, log)
	sched.SetAdmission(admission)
	compatScheduler = sched
	if err := sched.Register(scheduler.Task{
		Name:       "health.check",
		Interval:   time.Minute,
		RunOnStart: true,
		Fn: func(ctx context.Context) error {
			reg.Run(ctx)
			return nil
		},
	}); err != nil {
		return err
	}
	if err := sched.Register(scheduler.Task{
		Name:     "db.wal-checkpoint",
		Interval: time.Hour,
		Fn:       db.Checkpoint,
	}); err != nil {
		return err
	}
	// Binge plans (ADR 0033): every minute, recompute pause clocks,
	// dormancy, caught_up and complete, and end plans that ran out of
	// members or stayed dormant 90 days.
	plans := binge.New(db, lib, log)
	// Plan acquisition (ADR 0033 §8): the reconcile pass admits targets, and
	// the target worker searches them through acquisition, every 30 s and
	// whenever new targets are admitted.
	plans.SetAcquisition(acq)
	// A queued plan offload asks its plan again before deleting anything
	// (ADR 0033 §5).
	acq.SetBingeOffloadGate(plans)
	// Only a fresh read of Cinema's features may end a complete plan whose
	// offloads are unavailable (ADR 0033 §7).
	plans.SetCinemaFeatures(dispatcher)
	plans.SetAdmission(admission)
	loops.Go(func() { plans.Run(ctx) })
	// Runner priority of plan grabs (ADR 0033 §9), off every plan lock;
	// tracked so shutdown waits for a pass before the database closes.
	loops.Go(func() { plans.RunPriorities(ctx) })
	if err := sched.Register(scheduler.Task{
		Name:     "binge.reconcile",
		Interval: time.Minute,
		Fn:       plans.Reconcile,
	}); err != nil {
		return err
	}
	if err := sched.Register(scheduler.Task{
		Name:     api.ScanTaskName,
		Interval: 12 * time.Hour,
		Fn: func(ctx context.Context) error {
			// The scheduler stops running periodic work and starts
			// enqueuing it (ADR 0008 §1). The dedupe key means a slow
			// scan never stacks up behind itself.
			return lib.EnqueueScan(ctx)
		},
	}); err != nil {
		return err
	}
	if err := sched.Register(scheduler.Task{
		Name:       "queue.refresh",
		Interval:   30 * time.Second,
		RunOnStart: true,
		Fn:         acq.RefreshQueue,
	}); err != nil {
		return err
	}
	// Push subscriptions run beside the poll, never instead of it: a
	// client in push mode is still swept every 30 s above, which is what
	// notices a stream that died quietly. The supervisor re-reads the
	// client list itself, so switching a client to push in the settings
	// UI takes effect without a restart.
	loops.Go(func() { acq.RunSubscribers(ctx) })
	// Phase 3 automation: the RSS loop grabs wanted releases as they appear;
	// backlog search actively hunts for what RSS already scrolled past.
	if err := sched.Register(scheduler.Task{
		Name:     "rss.sync",
		Interval: 15 * time.Minute,
		Fn:       acq.SyncRSS,
	}); err != nil {
		return err
	}
	if err := sched.Register(scheduler.Task{
		Name:     "backlog.search",
		Interval: 12 * time.Hour,
		Fn:       acq.BacklogSearch,
	}); err != nil {
		return err
	}
	if err := sched.Register(scheduler.Task{
		Name:       acquisition.JobCompletedScan,
		Interval:   acquisition.CompletedScanInterval,
		RunOnStart: true,
		Fn:         acq.ScanStorageObservations,
	}); err != nil {
		return err
	}
	// Cleanup: the sweep that collects payloads the inline path did not.
	// It is what drains a backlog when somebody turns the setting on after a
	// year of grabs — enabling it means "monarr should not be leaving these
	// around", not "monarr should stop leaving NEW ones around".
	if err := sched.Register(scheduler.Task{
		Name:     acquisition.JobCleanup,
		Interval: acquisition.CleanupInterval,
		Fn:       acq.CleanupPayloads,
	}); err != nil {
		return err
	}
	// Import retry: an import that stopped because the destination was full
	// finishes itself once there is room. Without this the payload sits in
	// `failed` while the item shows as missing, and automation grabs the
	// same release again — the loop, with monarr's name on it.
	// Retention: Activity is a working record, not an archive. Terminal
	// rows and old events age out daily, on a window the user sets
	// (0 = keep everything). Nothing still moving is ever swept.
	if err := sched.Register(scheduler.Task{
		Name:     acquisition.JobRetention,
		Interval: acquisition.RetentionInterval,
		Fn:       acq.PruneActivity,
	}); err != nil {
		return err
	}
	// Files nobody ever asked Cinema about (older imports, adopted folders)
	// get their scan request here, so "In cinema" fills in without a click.
	if err := sched.Register(scheduler.Task{
		Name:     acquisition.JobCinemaConfirm,
		Interval: acquisition.CinemaConfirmInterval,
		Fn:       acq.CinemaConfirmSweep,
	}); err != nil {
		return err
	}
	if err := sched.Register(scheduler.Task{
		Name:     acquisition.JobImportRetry,
		Interval: acquisition.ImportRetryInterval,
		Fn:       acq.RetryBlockedImports,
	}); err != nil {
		return err
	}
	if err := sched.Register(scheduler.Task{
		Name:     "importlists.sync",
		Interval: 12 * time.Hour,
		Fn:       lists.Sync,
	}); err != nil {
		return err
	}
	// Metadata refresh: continuing series learn about newly announced
	// episodes, and cached fields (status, poster, ratings) stay current.
	if err := sched.Register(scheduler.Task{
		Name:     "metadata.refresh",
		Interval: 12 * time.Hour,
		Fn: func(ctx context.Context) error {
			err := lib.RefreshAll(ctx)
			acq.InvalidateWanted()
			return err
		},
	}); err != nil {
		return err
	}
	if err := sched.Register(scheduler.Task{
		Name:       "identity.refresh",
		Interval:   time.Hour,
		RunOnStart: true,
		Fn:         lib.SweepIdentity,
	}); err != nil {
		return err
	}
	if err := sched.Register(scheduler.Task{
		Name:     acquisition.JobAfterWatching,
		Interval: acquisition.AfterWatchingInterval,
		Fn:       acq.RunAfterWatching,
	}); err != nil {
		return err
	}
	if err := sched.Register(scheduler.Task{
		Name:     "backup.run",
		Interval: 24 * time.Hour,
		Fn: func(ctx context.Context) error {
			path, err := db.Backup(ctx)
			if err == nil {
				log.Info("backup written", "path", path)
			}
			return err
		},
	}); err != nil {
		return err
	}
	if err := sched.Start(ctx); err != nil {
		return err
	}
	defer func() { cancelRun(); sched.Wait() }()

	// Job queue (ADR 0008 step 1). Started after the scheduler so periodic
	// work can enqueue jobs, and worth running on a single instance for the
	// retries and failure visibility the timer scheduler cannot give.
	queue := jobs.New(db, b, log, jobs.Options{Admission: admission, PruneHook: func(ctx context.Context, before time.Time) error {
		_, err := db.PruneWantedSearches(ctx, before)
		return err
	}})
	if err := library.RegisterJobHandlers(lib, queue.Register); err != nil {
		return err
	}
	if err := acquisition.RegisterActivityActionJobs(acq, queue.Register); err != nil {
		return err
	}
	if err := acquisition.RegisterWantedSearchJobs(acq, queue.Register); err != nil {
		return err
	}
	if err := acquisition.RegisterSeasonSearchJobs(acq, queue.Register); err != nil {
		return err
	}
	if err := acquisition.RegisterBacklogSearchJobs(acq, queue.Register); err != nil {
		return err
	}
	lib.WithQueue(queue)
	acq.WithWantedSearchQueue(queue)
	if err := acq.RecoverSeasonSubmissions(ctx); err != nil {
		return err
	}
	queue.Start(ctx)
	defer func() { cancelRun(); queue.Wait() }()
	loops.Go(func() { acq.RunWantedSearchCoordinator(ctx) })
	loops.Go(func() { acq.RunSeasonCoordinator(ctx) })
	loops.Go(func() { acq.RunRSSPacing(ctx) })
	loops.Go(func() {
		finished, cancel := bus.Subscribe[jobs.JobFinished](b, 32)
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case event := <-finished:
				if event.Kind == acquisition.WantedSearchJobKind {
					if err := acq.ReconcileWantedSearches(ctx); err != nil && ctx.Err() == nil {
						log.Warn("wanted search: completion reconcile failed", "err", err)
					}
				}
			}
		}
	})

	// Library changes invalidate the wanted index (imports do it in-service).
	loops.Go(func() {
		added, cancelAdded := bus.Subscribe[library.MediaAdded](b, 16)
		defer cancelAdded()
		scans, cancelScans := bus.Subscribe[library.ScanCompleted](b, 16)
		defer cancelScans()
		// A probe can flip an item from "missing" to "already have it"
		// (ADR 0013), so a measurement landing invalidates the index just as
		// a scan does. The buffer is larger because the post-upgrade backfill
		// publishes one of these per file in the library.
		probed, cancelProbed := bus.Subscribe[library.FileProbed](b, 256)
		defer cancelProbed()
		for {
			select {
			case <-ctx.Done():
				return
			case <-added:
				acq.InvalidateWanted()
			case <-scans:
				acq.InvalidateWanted()
			case <-probed:
				acq.InvalidateWanted()
			}
		}
	})

	acq.SetHouseholdVerifier(lib.VerifyPrimaryPresence)
	house := household.New(db, lib, acq)
	house.SetAdmission(admission)
	loops.Go(func() { house.Run(ctx) })

	// HTTP.
	srv := api.New(api.Deps{
		TrustedProxies:      cfg.TrustedProxies,
		Maintenance:         admission,
		Context:             ctx,
		Log:                 log,
		Bus:                 b,
		Health:              reg,
		Connections:         connections,
		Callers:             api.NewCallerRegistry(),
		Scheduler:           sched,
		DB:                  db,
		Library:             lib,
		Acquisition:         acq,
		Household:           house,
		Binge:               plans,
		Pipeline:            pipe,
		Discover:            browse,
		LibraryDiscovery:    discover.NewLibrary(db, meta),
		Recommendations:     recommendations,
		RecommendationModel: encoder,
		Store:               db,
		IndexerFactory:      indexerFactory,
		ClientFactory:       clientFactory,
		NotifierFactory:     notifierFactory,
		CompatSonarr:        sonarrShim.Handler(),
		CompatRadarr:        radarrShim.Handler(),
		Settings:            db,
		Version:             buildinfo.Version,
		Commit:              buildinfo.Commit,
		DataDir:             cfg.DataDir,
		StartedAt:           startedAt,
	})
	loops.Go(func() { srv.RunCinemaRevocations(ctx) })
	httpServer := &http.Server{
		Addr:              cfg.Addr(),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	// Register cleanup before serving: listener failure must cancel producers
	// before any worker wait, just like the signal-driven path.
	httpServer.RegisterOnShutdown(srv.StopStreams)
	defer func() {
		cancelRun()
		admission.Close()
		srv.BeginShutdown()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutCtx); err != nil {
			log.Warn("http shutdown", "err", err)
			srv.CancelRequests()
			_ = httpServer.Close()
		}
		srv.Wait()
	}()
	stopDiscovery := discovery.Start(cfg.Port, buildinfo.Version, log)
	defer stopDiscovery()

	errCh := make(chan error, 1)
	go func() {
		ln := listener
		if ln == nil {
			var err error
			if ln, err = net.Listen("tcp", cfg.Addr()); err != nil {
				errCh <- err
				return
			}
		}
		log.Info("http listening", "addr", ln.Addr().String())
		if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-errCh:
		return err
	}

	return nil
}

func downloadClientForConfig(cfg ports.ClientConfig) ports.DownloadClient {
	switch cfg.Type {
	case "sabnzbd":
		return sabnzbd.New(cfg)
	case "nzbget":
		return nzbget.New(cfg)
	case "nzbd":
		return nzbd.New(cfg)
	case "runner-torrent":
		return nzbd.NewTorrent(cfg)
	case "transmission":
		return transmission.New(cfg)
	case "deluge":
		return deluge.New(cfg)
	default:
		return qbittorrent.New(cfg)
	}
}
