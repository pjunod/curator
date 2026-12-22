package library

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

const (
	identityFreshFor   = 7 * 24 * time.Hour
	identityRetryDelay = time.Hour
	identitySweepLimit = 100
)

// IdentityChanged is the immediate in-process invalidation signal. The
// durable revision remains authoritative across service instances.
type IdentityChanged struct {
	ItemID   int64 `json:"itemId"`
	Revision int64 `json:"revision"`
}

func (IdentityChanged) EventType() string { return "library.identity.changed" }

type namedIdentityProvider struct {
	name     string
	provider ports.IdentityMetadataProvider
}

func (s *Service) identityProviders(item domain.MediaItem) []namedIdentityProvider {
	var all []namedIdentityProvider
	if provider, ok := s.meta.(ports.IdentityMetadataProvider); ok && item.IDs.TMDB != 0 {
		all = append(all, namedIdentityProvider{name: "tmdb", provider: provider})
	}
	// The chain knows series only. A movie has an IMDb ID too, and asking
	// would record a failure that no retry can clear.
	if item.Kind == domain.KindSeries && (item.IDs.TVDB != 0 || item.IDs.IMDB != "") {
		for _, candidate := range s.series {
			if provider, ok := candidate.(ports.IdentityMetadataProvider); ok {
				all = append(all, namedIdentityProvider{name: candidate.Name(), provider: provider})
			}
		}
	}
	// Selected hydration source first. Aliases may enrich across later
	// providers only because all calls use the stored verified IDs.
	for i := range all {
		if all[i].name == item.Source {
			all[0], all[i] = all[i], all[0]
			break
		}
	}
	return all
}

// identitySourceDue reports whether a provider should be asked again: its
// retry time has passed, and its last snapshot failed, is missing or is old.
func identitySourceDue(status domain.IdentitySourceStatus, now time.Time) bool {
	if now.Before(status.RetryAfter) {
		return false
	}
	return status.LastError != "" || status.FetchedAt.IsZero() || now.Sub(status.FetchedAt) >= identityFreshFor
}

func identityStatuses(item domain.MediaItem) map[string]domain.IdentitySourceStatus {
	status := make(map[string]domain.IdentitySourceStatus, len(item.IdentitySources))
	for _, source := range item.IdentitySources {
		status[source.Source] = source
	}
	return status
}

// RefreshIdentity refreshes complete provider snapshots. Ordinary provider
// failure is durably recorded and returned as success so the generic queue
// completes this attempt; the sweep owns retry timing.
func (s *Service) RefreshIdentity(ctx context.Context, itemID int64, force bool) error {
	select {
	case s.identitySem <- struct{}{}:
		defer func() { <-s.identitySem }()
	case <-ctx.Done():
		return ctx.Err()
	}
	item, err := s.db.GetMediaItemFull(ctx, itemID)
	if err != nil {
		return err
	}
	if item.Kind == domain.KindBook || item.IsManual() {
		return nil
	}
	now := time.Now()
	status := identityStatuses(item)
	for _, entry := range s.identityProviders(item) {
		current := status[entry.name]
		if now.Before(current.RetryAfter) || (!force && !identitySourceDue(current, now)) {
			continue
		}
		metadata, fetchErr := entry.provider.IdentityMetadata(ctx, item.Kind, item.IDs)
		if fetchErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			retry := now.Add(identityRetryDelay)
			var remote *ports.RemoteError
			if errors.As(fetchErr, &remote) && !remote.RetryAt.IsZero() {
				retry = remote.RetryAt
			}
			if persistErr := s.db.RecordIdentityFailure(ctx, itemID, entry.name, now, retry, fetchErr.Error(), item.IDs.TMDB); persistErr != nil {
				return fmt.Errorf("persisting identity failure: %w", persistErr)
			}
			s.log.Warn("library: identity provider failed", "item", itemID, "source", entry.name, "retryAfter", retry, "err", fetchErr)
			continue
		}
		if err := s.db.ReplaceIdentitySnapshot(ctx, itemID, entry.name, metadata.Aliases, metadata.Countries, now, item.IDs.TMDB); err != nil {
			return err
		}
		s.log.Info("library: identity refreshed", "item", itemID, "source", entry.name, "aliases", len(metadata.Aliases))
	}
	revision, err := s.db.IdentityRevision(ctx)
	if err == nil {
		s.publish(IdentityChanged{ItemID: itemID, Revision: revision})
	}
	return err
}

// SweepIdentity enqueues at most identitySweepLimit missing/stale provider
// refreshes, longest-waiting first. The order matters: a refresh that keeps
// failing comes due again every hour, and in title order enough of them
// would take every place and the rest of the library would never refresh.
// The database state is the cursor, so process restart resumes naturally.
func (s *Service) SweepIdentity(ctx context.Context) error {
	items, err := s.db.ListMediaItems(ctx, "")
	if err != nil {
		return err
	}
	now := time.Now()
	type dueItem struct {
		id        int64
		attempted time.Time // oldest attempt among the due sources
	}
	var due []dueItem
	for _, item := range items {
		if item.Kind == domain.KindBook || item.IsManual() {
			continue
		}
		status := identityStatuses(item)
		candidate, found := dueItem{id: item.ID}, false
		for _, entry := range s.identityProviders(item) {
			current := status[entry.name]
			if !identitySourceDue(current, now) {
				continue
			}
			if !found || current.AttemptedAt.Before(candidate.attempted) {
				candidate.attempted = current.AttemptedAt
			}
			found = true
		}
		if found {
			due = append(due, candidate)
		}
	}
	sort.SliceStable(due, func(i, j int) bool { return due[i].attempted.Before(due[j].attempted) })
	inserted := 0
	for _, item := range due {
		if inserted >= identitySweepLimit || ctx.Err() != nil {
			break
		}
		queued, err := s.enqueueIdentity(ctx, item.id, 80)
		if err != nil {
			return err
		}
		if queued {
			inserted++
		}
	}
	return ctx.Err()
}

func (s *Service) EnqueueIdentityRefresh(ctx context.Context, itemID int64, explicit bool) error {
	if s.queue == nil {
		return s.RefreshIdentity(ctx, itemID, explicit)
	}
	priority := int64(80)
	if explicit {
		priority = 40
	}
	_, err := s.enqueueIdentity(ctx, itemID, priority)
	return err
}

func (s *Service) enqueueIdentity(ctx context.Context, itemID int64, priority int64) (bool, error) {
	payload := fmt.Sprintf(`{"itemId":%d}`, itemID)
	return s.queue.EnqueueUnique(ctx, domain.Job{Kind: JobIdentityRefresh, Payload: payload, DedupeKey: fmt.Sprintf("%s:%d", JobIdentityRefresh, itemID), Priority: priority})
}

func (s *Service) AddManualAlias(ctx context.Context, itemID int64, title string, searchable bool) (domain.TitleAlias, error) {
	if _, err := s.db.GetMediaItemFull(ctx, itemID); err != nil {
		return domain.TitleAlias{}, err
	}
	// The store validates too, but it answers with a plain error and the API
	// maps that to 500. A blank or oversized title is the caller's mistake.
	if trimmed := strings.TrimSpace(title); trimmed == "" || len(trimmed) > 256 {
		return domain.TitleAlias{}, fmt.Errorf("%w: alias title must be 1-256 characters", ErrInvalidInput)
	}
	alias, err := s.db.AddManualAlias(ctx, itemID, title, searchable)
	if errors.Is(err, sqlite.ErrDuplicate) {
		return domain.TitleAlias{}, ErrAlreadyExists
	}
	if err == nil {
		revision, _ := s.db.IdentityRevision(ctx)
		s.publish(IdentityChanged{ItemID: itemID, Revision: revision})
	}
	return alias, err
}

func (s *Service) DeleteManualAlias(ctx context.Context, itemID, aliasID int64) error {
	err := s.db.DeleteManualAlias(ctx, itemID, aliasID)
	if err == nil {
		revision, _ := s.db.IdentityRevision(ctx)
		s.publish(IdentityChanged{ItemID: itemID, Revision: revision})
	}
	return err
}
