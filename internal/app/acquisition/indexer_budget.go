package acquisition

import (
	"context"
	"errors"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/ports"
)

var indexerRequestLocks keyedLocks

func (s *Service) budgetIndexer(cfg ports.IndexerConfig, bucket string, automatic bool) ports.Indexer {
	return s.budgetIndexerStrict(cfg, bucket, automatic, automatic)
}

// budgetIndexerStrict separates the two things "automatic" used to mean: which
// allowance a request is charged to, and whether the indexer must meet the
// strict capabilities required when no person reviews the grab. A manual Auto
// Search is charged as interactive work but still grabs unreviewed.
func (s *Service) budgetIndexerStrict(cfg ports.IndexerConfig, bucket string, automatic, strictCaps bool) ports.Indexer {
	raw := s.newIndexer(cfg)
	if observer, ok := raw.(ports.RequestResultInstaller); ok {
		observer.SetRequestResult(func(ctx context.Context, err error) { s.rememberIndexerDelay(ctx, cfg.ID, err) })
	}
	gate := func(ctx context.Context) (func(), error) {
		release, err := indexerRequestLocks.lock(ctx, cfg.ID)
		if err != nil {
			return nil, err
		}
		if err := s.db.ReserveIndexerRequest(ctx, cfg.ID, bucket, automatic, time.Now()); err != nil {
			release()
			return nil, err
		}
		return release, nil
	}
	if installer, ok := raw.(ports.RequestGateInstaller); ok {
		installer.SetRequestGate(gate)
		if strict, ok := raw.(ports.AcquisitionCapabilities); strictCaps && ok {
			return &strictAcquisitionIndexer{Indexer: raw, strict: strict}
		}
		return raw
	}
	return &budgetedIndexer{Indexer: raw, gate: gate}
}

// SearchTestIndexer runs the Settings search test against a saved indexer
// (cfg.ID names it): one generic search with the given categories. It is a
// real search, so it is charged to the interactive allowance, refused while
// a provider retry delay is running, and records any new delay — exactly as
// a manual search — so a test is never the way round the owner's cap.
func (s *Service) SearchTestIndexer(ctx context.Context, cfg ports.IndexerConfig, query string) (ports.IndexerPage, error) {
	return SearchTestPage(ctx, s.budgetIndexer(cfg, "interactive", false), query)
}

// SearchTestPage is the search test's one request: the first page of a
// generic search, with the page metadata when the indexer pages, so the test
// can report how many releases matched rather than how many fit on a page.
func SearchTestPage(ctx context.Context, ix ports.Indexer, query string) (ports.IndexerPage, error) {
	q := domain.SearchQuery{Q: query, Mode: "generic"}
	if paged, ok := ix.(ports.PagedIndexer); ok {
		return paged.SearchPage(ctx, q, 0)
	}
	releases, err := ix.Search(ctx, q)
	return ports.IndexerPage{Releases: releases, Complete: true}, err
}

type budgetedIndexer struct {
	ports.Indexer
	gate func(context.Context) (func(), error)
}

func (b *budgetedIndexer) Search(ctx context.Context, q domain.SearchQuery) ([]ports.Release, error) {
	release, e := b.gate(ctx)
	if e != nil {
		return nil, e
	}
	defer release()
	return b.Indexer.Search(ctx, q)
}
func (b *budgetedIndexer) FetchRSS(ctx context.Context) ([]ports.Release, error) {
	release, e := b.gate(ctx)
	if e != nil {
		return nil, e
	}
	defer release()
	return b.Indexer.FetchRSS(ctx)
}
func (b *budgetedIndexer) Capabilities(ctx context.Context) (ports.IndexerCapabilities, error) {
	if p, ok := b.Indexer.(ports.IndexerCapabilitiesProvider); ok {
		release, e := b.gate(ctx)
		if e != nil {
			return ports.IndexerCapabilities{}, e
		}
		defer release()
		return p.Capabilities(ctx)
	}
	return ports.IndexerCapabilities{}, nil
}
func (s *Service) rememberIndexerDelay(ctx context.Context, id int64, err error) {
	var remote *ports.RemoteError
	if errors.As(err, &remote) && !remote.RetryAt.IsZero() {
		_ = s.db.SetIndexerRetryAt(ctx, id, remote.RetryAt)
	}
}

// RunRSSPacing supplements the scheduler's maximum-idle sweep with persisted
// due times. The sweep mutex coalesces simultaneous scheduler/timer wakeups.
func (s *Service) RunRSSPacing(ctx context.Context) {
	var lastAttemptedDue int64
	for {
		var due int64
		err := s.db.R.QueryRowContext(ctx, `SELECT COALESCE(min(max(next_rss_at,retry_at)),0) FROM indexers WHERE enabled=1`).Scan(&due)
		wait := rssPacingDelay(due, err, lastAttemptedDue, time.Now())
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if err = s.SyncRSS(ctx); err != nil {
			s.log.Warn("rss due sweep failed", "err", err)
		}
		// Remember the exact deadline that woke this sweep. If SyncRSS found
		// no eligible work, hit a budget cap, or could not persist a dispatch,
		// the due time may remain unchanged. The first overdue deadline gets a
		// prompt attempt; an unchanged one falls back to the normal idle sweep
		// instead of spinning.
		lastAttemptedDue = due
	}
}

func rssPacingDelay(due int64, queryErr error, lastAttemptedDue int64, now time.Time) time.Duration {
	const idleSweep = 15 * time.Minute
	const overdueFirstAttempt = 100 * time.Millisecond
	if queryErr != nil || due <= 0 {
		return idleSweep
	}
	until := time.UnixMilli(due).Sub(now)
	if until > 0 {
		if until < idleSweep {
			return until
		}
		return idleSweep
	}
	if due != lastAttemptedDue {
		return overdueFirstAttempt
	}
	return idleSweep
}

type strictAcquisitionIndexer struct {
	ports.Indexer
	strict ports.AcquisitionCapabilities
}

func (b *strictAcquisitionIndexer) Capabilities(ctx context.Context) (ports.IndexerCapabilities, error) {
	return b.strict.AcquisitionCapabilities(ctx)
}
func (b *strictAcquisitionIndexer) SearchPage(ctx context.Context, q domain.SearchQuery, offset int) (ports.IndexerPage, error) {
	if p, ok := b.Indexer.(ports.PagedIndexer); ok {
		return p.SearchPage(ctx, q, offset)
	}
	rows, err := b.Search(ctx, q)
	return ports.IndexerPage{Releases: rows, Complete: true}, err
}
