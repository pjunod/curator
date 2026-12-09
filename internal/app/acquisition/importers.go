package acquisition

import (
	"context"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pjunod/monarr/internal/app/transfers"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// The data plane runs here, off the control loop.
//
// It used to run inside `queue.refresh`: the sweep called the download
// client, then imported whatever had finished, on the same goroutine. A 20 GB
// import across a network mount held the poll open for seventeen minutes, and
// every control-plane signal that reads that loop reported a file copy
// instead of a connection. The Connections panel degraded the client it was
// importing FROM, because the contact clock could not advance while the poll
// could not tick — a status page describing its own scheduler.
//
// So the poll's job is now only to notice. Deciding still happens inline
// (it is cheap and must stay ordered), but the moment a decision means moving
// bytes, that work is handed to these workers and the sweep returns. The poll
// now takes milliseconds whatever the library is doing.
const (
	// defaultImportWorkers bounds concurrent imports
	// (MONARR_IMPORT_WORKERS overrides it; see importWorkerCount).
	//
	// Four: an import is one streaming read of the payload and one write of
	// the library file (hash once, no verification passes), and imports of
	// different titles hold different locks, so a few in flight keep a
	// network mount busy without the seek storm eight would cause. It was
	// two while each import also re-read every file three to four times
	// behind a shared read budget (field data 2026-11-11: ~8 imports in 55
	// minutes, 12 bytes read per byte written).
	defaultImportWorkers = 4
	// importQueue is how many imports may be waiting.
	//
	// Bounded on purpose. If it fills, the enqueue is dropped and the next
	// 30-second sweep will see the same completed download and offer it
	// again — the poll is idempotent, so a full queue costs latency rather
	// than correctness. An unbounded channel would trade that for unbounded
	// memory, which is a worse deal.
	importQueue = 64

	// cleanupWorkers runs payload cleanup apart from imports.
	//
	// Cleanup decides from recorded identities (size, inode generation, the
	// placement journal) and reads a file only when that record is missing.
	// It used to re-verify both copies and share the import workers, so one
	// 31 GB cleanup held an import slot for over twenty minutes (field data
	// 2026-11-01). Its own pool keeps it from ever taking an import slot.
	cleanupWorkers = 2
)

// importWorkerCount reads MONARR_IMPORT_WORKERS: a positive count, else the
// default (an invalid value is logged, never silently taken as zero).
func importWorkerCount(raw string) int {
	v := strings.TrimSpace(raw)
	if v == "" {
		return defaultImportWorkers
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		slog.Warn("ignoring invalid MONARR_IMPORT_WORKERS; using the default", "value", raw, "default", defaultImportWorkers)
		return defaultImportWorkers
	}
	return n
}

// importJob is one download ready to be moved into the library.
type importJob struct {
	executionCancel   context.CancelFunc
	dl                sqlite.Download
	cfg               ports.ClientConfig
	ctx               context.Context
	ticket            *importTicket
	deliveryReceiptID int64
	// reserved is the device whose slot was taken for this job before it
	// was handed to a worker (a promoted parked job, ADR 0032).
	reserved string
	// cleanupPublicationID runs the per-file cleanup of one publication on
	// the cleanup lane instead of importing (contract section 3.4).
	cleanupPublicationID int64
	// publicationID imports one publication (pipeline v2); approved says a
	// person approved it (ManualApproval, Resolve).
	publicationID int64
	approved      bool
	cleanupCancel context.CancelFunc
	lockHeld      bool
}

// importTicket is the durable row's in-memory place in the worker queue.
// Identity matters: a cancelled queued job can remain in the channel until a
// worker reaches it, while the same download is restarted with a new ticket.
// The stale job must not delete or cancel the newer one when it is drained.
// newImportExecution transfers cancellation ownership to a queued job. Every
// dequeue/error/inline path releases it; context creation never escapes ownerless.
func newImportExecution(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(parent)
}

type importTicket struct {
	cancel  context.CancelFunc
	queued  bool
	attempt sqlite.ImportAttemptKey
	// Store admission (import_admission.go): where the job writes, how much,
	// whether it passed the store's floor, and why it is still waiting.
	rootID   int64
	bytes    int64
	store    string
	itemID   int64
	release  string
	admitted bool
	wait     string
}

// floorDone is an import that finished writing to a store, counted against
// the store's floor until a free-space reading taken after it shows it.
type floorDone struct {
	rootID int64
	bytes  int64
	at     time.Time
}

// StartImporters launches the import workers. Cancel ctx to stop them, then
// WaitImporters to drain — the same lifecycle the jobs queue uses, so there
// is one shutdown idiom in this process rather than two.
func (s *Service) StartImporters(ctx context.Context) {
	s.importOnce.Do(func() {
		s.importCh = make(chan importJob, importQueue)
		s.cleanupCh = make(chan importJob, importQueue)
		s.importCtx = ctx
		s.importJobs = map[int64]*importTicket{}
		// Attempts left "running" by an earlier process never finished; say so
		// instead of showing them as in progress forever.
		if n, err := s.db.InterruptUnfinishedDeliveryAttempts(ctx, time.Now()); err != nil {
			s.log.Warn("could not mark interrupted delivery attempts", "err", err)
		} else if n > 0 {
			s.log.Info("marked delivery attempts interrupted by the previous process", "attempts", n)
		}
		// Imports the previous process left importing (it was killed, crashed
		// or timed out stopping) were interrupted by Curator, not stalled:
		// they wait for a fresh start, before any deadline sweep can end them.
		if n, err := s.db.ReturnPublicationsLeftImporting(ctx); err != nil {
			s.log.Warn("could not return imports the previous process left running", "err", err)
		} else if n > 0 {
			s.log.Info("returned imports interrupted by the previous process", "publications", n)
		}
		// A Remove original journaled by the previous process is finished.
		s.importWG.Add(1)
		go func() {
			defer s.importWG.Done()
			s.resumeOriginalRemovals(ctx)
		}()
	})
	workers := importWorkerCount(os.Getenv("MONARR_IMPORT_WORKERS"))
	for i := 0; i < workers; i++ {
		s.importWG.Add(1)
		go func() {
			defer s.importWG.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case job, ok := <-s.importCh:
					if !ok {
						return
					}
					s.runAdmitted(job)
				}
			}
		}()
	}
	for i := 0; i < cleanupWorkers; i++ {
		s.importWG.Add(1)
		go func() {
			defer s.importWG.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case job, ok := <-s.cleanupCh:
					if !ok {
						return
					}
					s.runImportTracked(job.ctx, job)
				}
			}
		}()
	}
	s.log.Info("import workers started", "workers", workers, "cleanup_workers", cleanupWorkers)
	s.importRecoverOnce.Do(func() {
		s.reconcileImportCancellations(ctx)
		s.startImportCancellationWorker(ctx)
		// In the background: a restart must not hold every import behind
		// the journal of the last one (it used to take the whole library for
		// 10-14 minutes). Each row waits only for its own title.
		s.importWG.Add(1)
		go func() {
			defer s.importWG.Done()
			s.reconcilePlacements(ctx)
		}()
		s.startRematchWorker(ctx)
		s.startRecoveryWorker(ctx)
		s.recoverManualImports(ctx)
		s.startManualAdmissionWorker(ctx)
		s.startAutomaticAdmissionWorker(ctx)
		s.startReplacementWorker(ctx)
		s.startReplacementGrabWorker(ctx)
	})
}

// recoverManualImports restores standalone manual jobs after a process
// restart. Client-backed imports are rediscovered by the next completed
// client observation; a manual row has no client to report it, so startup is
// its recovery signal.
func (s *Service) recoverManualImports(ctx context.Context) {
	rows, err := s.db.ListActiveDownloads(ctx)
	if err != nil {
		s.log.Warn("manual import recovery: could not list activity", "err", err)
		return
	}
	for _, dl := range rows {
		if dl.Protocol != "manual" || dl.ClientID != 0 ||
			(dl.State != "downloaded" && dl.State != "importing") {
			continue
		}
		unlock := s.lockDownload(dl.ID)
		control, e := s.db.EnsureImportAttempt(ctx, dl.ID, dl.GenerationKey)
		if e != nil || control.Outcome != "" {
			unlock()
			continue
		}
		if dl.State == "importing" {
			s.advance(ctx, &dl, "downloaded", dl.Progress, "", stepImportRecovered,
				"manual import was interrupted by restart; queued again")
		}
		if !s.enqueueImport(ctx, dl, ports.ClientConfig{}) {
			s.log.Warn("manual import recovery: queue full", "download", dl.ID)
		}
		unlock()
	}
}

// WaitImporters blocks until every worker has stopped.
func (s *Service) WaitImporters() { s.importWG.Wait() }

// Transfers is the in-flight data-plane view, for the API and the metrics.
func (s *Service) Transfers() []transfers.Transfer {
	return s.registry.Snapshot()
}

// LiveStage is what is happening to one download right now, for its queue
// row. Not in flight — no stage, and the row shows its persisted state alone.
func (s *Service) LiveStage(download int64) (transfers.Transfer, bool) {
	return s.registry.Stage(download)
}

// SetRegistry wires the in-flight registry. Optional: without one, every
// report is a no-op and the pipeline behaves exactly as it did.
func (s *Service) SetRegistry(r *transfers.Registry) { s.registry = r }

// enqueueImport hands an import to the workers, or runs it inline when the
// workers are not running.
//
// The inline path is not a fallback for production — it is what keeps every
// existing test, and ManualImport, working unchanged. A test that calls
// RefreshQueue and then asserts the row is `imported` is asserting something
// true and should not have to learn about workers to keep doing so.
func (s *Service) enqueueImport(ctx context.Context, dl sqlite.Download, cfg ports.ClientConfig) bool {
	return s.enqueueImportJob(ctx, dl, cfg, 0, true)
}

// queuePublicationCleanup offers one publication's per-file cleanup to the
// cleanup lane, so hashing a placed file never holds an import worker and the
// work is visible (queued, then running) and can be paused. With no workers
// running (tests, ManualImport) it reports false and the caller runs the
// cleanup inline.
func (s *Service) queuePublicationCleanup(publicationID int64, reason string) bool {
	s.importMu.Lock()
	if s.cleanupCh == nil || s.importCtx == nil {
		s.importMu.Unlock()
		return false
	}
	if s.publicationCleanups == nil {
		s.publicationCleanups = map[int64]*publicationCleanupRun{}
	}
	if s.publicationCleanups[publicationID] != nil {
		s.importMu.Unlock()
		return true
	}
	jobCtx, cancel := newImportExecution(withCleanupReason(s.importCtx, reason))
	run := &publicationCleanupRun{state: "queued", reason: reason, cancel: cancel}
	s.publicationCleanups[publicationID] = run
	job := importJob{ctx: jobCtx, cleanupPublicationID: publicationID, cleanupCancel: cancel}
	select {
	case s.cleanupCh <- job:
		s.importMu.Unlock()
		return true
	default:
		// The lane is full: the hourly sweep reaches this publication.
		delete(s.publicationCleanups, publicationID)
		s.importMu.Unlock()
		cancel()
		return true
	}
}

func (s *Service) enqueueImportJob(ctx context.Context, dl sqlite.Download, cfg ports.ClientConfig, receiptID int64, inline bool) bool {
	return s.enqueueImportJobFor(ctx, dl, cfg, importJob{deliveryReceiptID: receiptID}, inline)
}

// enqueueImportJobFor queues one import job; spec carries its kind.
func (s *Service) enqueueImportJobFor(ctx context.Context, dl sqlite.Download, cfg ports.ClientConfig, spec importJob, inline bool) bool {
	if dl.ID != 0 {
		if deleted, e := s.db.DownloadDeletionRequested(ctx, dl.ID, dl.GenerationKey); e != nil || deleted {
			return false
		}
	}

	receiptID := spec.deliveryReceiptID
	inlineRun := s.importCh == nil
	if inlineRun && !inline {
		return false
	}
	var key sqlite.ImportAttemptKey
	if dl.ID != 0 {
		a, err := s.db.EnsureImportAttempt(ctx, dl.ID, dl.GenerationKey)
		if err != nil || a.Outcome != "" {
			return false
		}
		key = a.ImportAttemptKey
	}
	s.importMu.Lock()
	if dl.ID != 0 {
		current, e := s.db.GetImportAttempt(ctx, dl.ID, dl.GenerationKey)
		if e != nil || current.ImportAttemptKey != key || current.Outcome != "" {
			s.importMu.Unlock()
			return false
		}
	}
	if s.importJobs == nil {
		s.importJobs = map[int64]*importTicket{}
	}
	if _, exists := s.importJobs[dl.ID]; exists && dl.ID != 0 {
		s.importMu.Unlock()
		return false
	}
	parent := ctx
	if !inlineRun {
		if s.importCtx != nil {
			parent = s.importCtx
		}
		parent = context.WithValue(parent, storageDecisionKey{}, nil)
	}
	jobCtx, cancel := newImportExecution(parent)
	var ticket *importTicket
	if dl.ID != 0 {
		jobCtx = withImportAttempt(jobCtx, key)
		ticket = &importTicket{cancel: cancel, queued: !inlineRun, attempt: key}
		s.importJobs[dl.ID] = ticket
	}
	job := importJob{dl: dl, cfg: cfg, ctx: jobCtx, executionCancel: cancel, ticket: ticket, deliveryReceiptID: receiptID, lockHeld: inlineRun,
		publicationID: spec.publicationID, approved: spec.approved}
	if inlineRun {
		s.importMu.Unlock()
		defer cancel()
		s.runImportTracked(jobCtx, job)
		return true
	}
	select {
	case s.importCh <- job:
		s.importMu.Unlock()
		return true
	default:
		if s.importJobs[dl.ID] == ticket {
			delete(s.importJobs, dl.ID)
		}
		s.importMu.Unlock()
		cancel()
		s.log.Warn("import queue full; durable work will be offered again", "download", dl.ID)
		return false
	}
}

// runImportTracked imports one download and reports it as in flight for the
// whole of it — which is the entire point: before this, a running import was
// visible nowhere at all.
func (s *Service) runImportTracked(ctx context.Context, job importJob) {
	workCtx, release, err := ports.EnterWork(ctx, s.admission, "import or cleanup execution")
	if err != nil {
		stopped, cancel := context.WithCancel(ctx)
		cancel()
		s.runImportOwned(stopped, job) // release ticket ownership without running I/O
		return
	}
	defer release()
	s.runImportOwned(workCtx, job)
}

func (s *Service) runImportOwned(ctx context.Context, job importJob) {
	if job.executionCancel != nil {
		defer job.executionCancel()
	}
	if job.cleanupPublicationID != 0 {
		defer func() {
			if job.cleanupCancel != nil {
				job.cleanupCancel()
			}
			s.importMu.Lock()
			if r := s.publicationCleanups[job.cleanupPublicationID]; r != nil && r.state == "queued" {
				delete(s.publicationCleanups, job.cleanupPublicationID)
			}
			s.importMu.Unlock()
		}()
		if ctx.Err() != nil {
			return
		}
		if _, err := s.cleanupPublication(ctx, job.cleanupPublicationID); err != nil {
			s.log.Warn("publication cleanup incomplete; the hourly sweep retries", "publication", job.cleanupPublicationID, "err", err)
		}
		return
	}
	if job.ticket != nil {
		defer func() {
			job.ticket.cancel()
			s.importMu.Lock()
			if s.importJobs[job.dl.ID] == job.ticket {
				delete(s.importJobs, job.dl.ID)
			}
			s.importMu.Unlock()
		}()
	}
	if ctx.Err() != nil {
		if key, ok := importAttemptFrom(ctx); ok {
			if job.lockHeld {
				s.finishCancelledImport(ctx, key)
			} else if unlock, held := s.tryLockDownload(job.dl.ID); held {
				s.finishCancelledImport(ctx, key)
				unlock()
			}
		}
		return
	}

	if job.ticket != nil {
		// Restart, cancel, poll and push can all address this row concurrently.
		// An asynchronous copy owns the same per-download lock as reconciliation
		// so there is never a second importer writing underneath it. The inline
		// test path is already called with this lock held by reconciliation.
		if !job.lockHeld {
			unlock := s.lockDownload(job.dl.ID)
			defer unlock()
		}
		defer s.finishCancelledImport(ctx, job.ticket.attempt)
		fresh, err := s.db.GetDownload(ctx, job.dl.ID)
		if err != nil {
			return
		}
		if fresh.State == "imported" && job.publicationID == 0 {
			return
		}
		bound, controlErr := s.ensureImportContext(ctx, fresh)
		if controlErr != nil {
			return
		}
		ctx = bound
		// A recorded terminal ends a hold unconditionally (contract 3.2): the
		// last control stored before it does not gate a publication import.
		if ctx.Err() != nil || (job.publicationID == 0 && persistedDownloadHeld(fresh.RunnerControl)) {
			return
		}
		// The normal path persisted these before enqueue. Keeping a non-empty
		// value carried by the job also preserves the documented inline/test
		// seam where a caller can hand off a just-observed path directly.
		if job.dl.ImportPath == "" {
			job.dl.ImportPath = fresh.ImportPath
		}
		if job.dl.SavePath == "" {
			job.dl.SavePath = fresh.SavePath
		}
		job.dl.State, job.dl.Handoff = fresh.State, fresh.Handoff
		// The download lock is held from here through the import, so the
		// row's title is authoritative; a job queued before a manual retarget
		// must import into the title the row names now.
		job.dl.MediaItemID, job.dl.CopyID = fresh.MediaItemID, fresh.CopyID
		s.importMu.Lock()
		if s.importJobs[job.dl.ID] == job.ticket {
			job.ticket.queued = false
		}
		s.importMu.Unlock()
	}
	h := s.registry.Begin(transfers.Transfer{
		DownloadID: job.dl.ID,
		Transfer:   job.dl.Transfer,
		Title:      job.dl.ReleaseTitle,
		Stage:      transfers.StageImporting,
		Total:      job.dl.Size,
		Detail:     "placing files in the library",
	})
	defer h.End()
	if job.publicationID != 0 {
		if err := s.runPublicationImport(transfers.WithHandle(ctx, h), job.dl, job.cfg, job.publicationID, job.approved); err != nil {
			s.log.Debug("publication import ended without importing", "download", job.dl.ID, "publication", job.publicationID, "err", err)
		}
		return
	}
	_ = s.runImport(transfers.WithHandle(ctx, h), job.dl)
}

// ImportRunning includes work waiting for one of the bounded workers. Live
// transfer state alone cannot see that gap, which is how a queued restart
// could otherwise be mistaken for another orphan and enqueued twice.
func (s *Service) ImportRunning(download int64) bool {
	return s.ImportStatus(download) != ""
}

// ImportStatus distinguishes work waiting behind the bounded workers from a
// copy that owns a worker. The transfer registry deliberately contains only
// data actually moving, so it cannot answer the queued half of this question.
func (s *Service) ImportStatus(download int64) string {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	ticket := s.importJobs[download]
	if ticket == nil {
		return ""
	}
	if ticket.queued {
		return "queued"
	}
	return "running"
}

// CancelImport requests durable cancellation. A nil error means accepted;
// CancelImportAttempt exposes pending versus finalized outcomes to HTTP callers.
func (s *Service) CancelImport(ctx context.Context, id int64) error {
	_, err := s.CancelImportAttempt(ctx, id, nil)
	return err
}

// importerFields is the state StartImporters needs. Kept beside the workers
// rather than in the Service literal so the two are read together.
type importerFields struct {
	importOnce        sync.Once
	importRecoverOnce sync.Once
	importCh          chan importJob
	cleanupCh         chan importJob
	importWG          sync.WaitGroup
	registry          *transfers.Registry
	importCtx         context.Context
	importMu          sync.Mutex
	importJobs        map[int64]*importTicket
	// publicationCleanups is every queued or running per-file cleanup pass.
	publicationCleanups map[int64]*publicationCleanupRun
	// deviceSlots and floorParked are the store admission's parked jobs
	// (import_admission.go), guarded by importMu.
	deviceSlots map[string]*deviceSlot
	floorParked []importJob
	floorDone   []floorDone
}

// watchDownloading keeps the in-flight view honest about the stages Monarr
// does not perform: nzbd is doing the work, and this is Monarr reporting what
// it was told rather than what it did.
//
// `ppStage` is nzbd's own post-processing stage when the observation carried
// one. Monarr used to drop it — a job_pp_stage event arrived saying
// `par_repair`, the reconciler saw StateDownloading in the status beside it,
// and the stage name went nowhere. So a release spending twenty minutes
// repairing a damaged archive was reported as "downloading" the entire time,
// which is not a summary of what was happening, it is a different claim.
func (s *Service) watchDownloading(dl sqlite.Download, st ports.DownloadStatus, ppStage string) {
	if s.registry == nil {
		return
	}
	switch st.State {
	case ports.StateQueued, ports.StateDownloading:
		stage := transfers.StageDownloading
		if ppStage != "" {
			stage = ppStage
		}
		h := s.registry.Begin(transfers.Transfer{
			DownloadID: dl.ID,
			Transfer:   dl.Transfer,
			Title:      dl.ReleaseTitle,
			Stage:      stage,
			Peer:       "nzbd",
			Total:      dl.Size,
			Detail:     st.Message,
		})
		// Only the fetch has a meaningful byte count. Post-processing reports
		// no total, and a percentage invented for it would be a guess wearing
		// a progress bar.
		if stage == transfers.StageDownloading && dl.Size > 0 && st.Progress > 0 {
			h.Bytes(int64(st.Progress*float64(dl.Size)), dl.Size)
		}
	default:
		// Completed, failed, or gone: nothing of this job is in flight at
		// nzbd any more. Ending a stage that was never begun is a no-op, so
		// this needs no guard — but it must clear every nzbd-side stage, not
		// just downloading, or a job that fails during unpack leaves an
		// "extracting" row behind forever.
		s.registry.EndClientStages(dl.ID)
	}
}

// StalledImports is how long the longest-running import has been going, for
// the health check. A data-plane question, answered by data-plane state —
// never again by watching whether a scheduler ticked.
func (s *Service) StalledImports() (time.Duration, bool) {
	return s.registry.Oldest(transfers.StageImporting)
}
