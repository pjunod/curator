package acquisition

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// seasonTriggerBacklog marks a season comparison queued by the backlog pass.
const seasonTriggerBacklog = "backlog"

// backlogUnit is one search the backlog pass makes: a movie or a book, or a
// season standing for all of its wanted episodes.
type backlogUnit struct {
	w        domain.Wantable
	season   *domain.EpisodeWantable // set when the unit is a season
	missing  bool                    // something in it has no file yet
	watching bool
	last     sqlite.LastSearch
}

// BacklogSearchJobKind works through one pass's movies and books.
const BacklogSearchJobKind = "acquisition.backlog"

const backlogJobKey = "backlog"

// backlogPass is the job payload: every movie and book wanted and not searched
// since Started is still to do. Progress is the search records themselves, so
// a restart or a wait for request allowance loses nothing.
type backlogPass struct {
	Started int64 `json:"started"` // unix ms
	// Closing is set as the last step ends, so a pass started in that instant
	// queues a job of its own instead of joining one about to be done.
	Closing bool `json:"closing,omitempty"`
}

const (
	// backlogTurn is how long one step searches before other background work
	// may have the worker.
	backlogTurn = time.Minute
	// backlogRationedTurn is how many titles one step searches when an indexer
	// has a request limit, so season comparisons get at it too.
	backlogRationedTurn = 5
	// backlogRecheck bounds a wait for request allowance: a limit may be
	// raised or an indexer added meanwhile.
	backlogRecheck = time.Hour
)

// The pass asks for everything wanted at once, and what it finds all lands in
// the download client's queue. Missing titles are worth that. Better copies of
// what is already on disk are not: a first pass after a policy change queued
// more than two hundred, and the disk and memory holding them slowed every
// download and import behind them (field report 2027-01-01). So the pass looks
// for upgrades only while the client is keeping up, and waits otherwise. Only
// the pass waits: a person's search, the feeds and failed-grab replacements
// concern one title and go ahead.
const (
	defaultUpgradeQueueLimit = 10
	// upgradeRecheck is how long the pass's upgrades wait before looking at
	// the download queue again.
	upgradeRecheck = 5 * time.Minute
)

// waitingForDownloads is the deferral reason of a season of upgrades waiting
// for the download queue. The open-searches projection maps it.
const waitingForDownloads = "waiting for the download queue before looking for upgrades"

// upgradeQueueLimit parses MONARR_UPGRADE_QUEUE_LIMIT; 0 means no limit.
func upgradeQueueLimit(raw string) int {
	v := strings.TrimSpace(raw)
	if v == "" {
		return defaultUpgradeQueueLimit
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		slog.Warn("ignoring invalid MONARR_UPGRADE_QUEUE_LIMIT; using the default", "value", raw, "default", defaultUpgradeQueueLimit)
		return defaultUpgradeQueueLimit
	}
	return n
}

// upgradesMustWait reports whether the download clients already have as much
// as the pass may add upgrades to.
func (s *Service) upgradesMustWait(ctx context.Context) (bool, error) {
	if s.upgradeQueueLimit == 0 {
		return false, nil
	}
	n, err := s.db.CountDownloading(ctx)
	return n >= s.upgradeQueueLimit, err
}

// RegisterBacklogSearchJobs registers the backlog pass's movie and book worker.
func RegisterBacklogSearchJobs[H ~func(context.Context, domain.Job) error](s *Service, register func(string, H) error) error {
	return register(BacklogSearchJobKind, H(s.handleBacklogSearch))
}

// BacklogSearch starts a pass over everything wanted, missing and upgradable
// alike: the catch-up for what RSS already scrolled past (blueprint §5.1). It
// only queues the work, with no cap of its own. Both queues wait for request
// allowance and survive a restart, and backlogOrder decides who goes first.
func (s *Service) BacklogSearch(ctx context.Context) error {
	// "Run now" starts the same unattended pass. Queued as interactive, a whole
	// library would fill the worker kept free for people.
	ctx = domain.WithoutInteractiveJob(ctx)
	enabled, err := s.enabledIndexers(ctx)
	if err != nil || len(enabled) == 0 {
		return err
	}
	units, err := s.backlogUnits(ctx)
	if err != nil {
		return err
	}
	direct, seasons := 0, 0
	for _, u := range units {
		if u.season == nil {
			direct++
		}
	}
	if direct > 0 {
		if err := s.startBacklogPass(ctx); err != nil {
			return err
		}
	}
	var failed []error
	for _, u := range units {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if u.season == nil {
			continue
		}
		ep := u.season
		status, err := s.enqueueSeasonStatus(ctx, ep.Item, ep.Copy, ep.Season, seasonTriggerBacklog, u.missing)
		if err != nil {
			// One unreadable season must not keep the rest from their turn.
			s.log.Warn("backlog: season not queued", "wantable", ep.ID(), "err", err)
			failed = append(failed, fmt.Errorf("season %d of item %d: %w", ep.Season, ep.Item, err))
			continue
		}
		if status == seasonQueued {
			seasons++
		}
	}
	s.log.Info("backlog: pass queued", "titles", direct, "seasons", seasons)
	return errors.Join(failed...)
}

// backlogUnits is everything wanted and not in flight, in the pass's order.
func (s *Service) backlogUnits(ctx context.Context) ([]backlogUnit, error) {
	wanted, err := s.Wanted(ctx)
	if err != nil {
		return nil, err
	}
	last, err := s.db.LastSearches(ctx)
	if err != nil {
		return nil, err
	}
	return backlogOrder(s.notInFlight(ctx, wanted), s.activelyWatched(ctx), last), nil
}

// startBacklogPass queues the movie and book worker. A pass still waiting for
// request allowance becomes the new one: all titles are due again, and the
// ones it had not reached go first.
func (s *Service) startBacklogPass(ctx context.Context) error {
	started := time.Now().UnixMilli()
	raw, err := json.Marshal(backlogPass{Started: started})
	if err != nil {
		return err
	}
	job := domain.Job{Kind: BacklogSearchJobKind, Payload: string(raw), DedupeKey: backlogJobKey, Priority: 110, MaxAttempts: 3}
	for range 50 {
		if _, err = s.db.EnqueueJob(ctx, job); !errors.Is(err, sqlite.ErrDuplicateJob) {
			return err
		}
		res, err := s.db.W.ExecContext(ctx, `UPDATE jobs SET payload=json_remove(json_set(payload,'$.started',?),'$.closing'), updated_at=?
			WHERE kind=? AND dedupe_key=? AND (state='queued' OR state='leased' AND json_extract(payload,'$.closing') IS NULL)`,
			started, started, BacklogSearchJobKind, backlogJobKey)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return err
		}
		// The previous pass is finishing this instant. Queue the new one once
		// its job is stored as done.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return errors.New("backlog: the previous pass did not finish")
}

// handleBacklogSearch searches the next few movies and books of the pass, then
// defers itself until the pass is through.
func (s *Service) handleBacklogSearch(ctx context.Context, j domain.Job) error {
	var p backlogPass
	if err := json.Unmarshal([]byte(j.Payload), &p); err != nil {
		return err
	}
	enabled, err := s.enabledIndexers(ctx)
	if err != nil || len(enabled) == 0 {
		return err
	}
	units, err := s.backlogUnits(ctx)
	if err != nil {
		return err
	}
	units = slices.DeleteFunc(units, func(u backlogUnit) bool {
		return u.season != nil || u.last.Any.UnixMilli() >= p.Started
	})
	// Titles with nothing on disk never wait for the queue, nor behind an
	// upgrade that does.
	wait, err := s.upgradesMustWait(ctx)
	if err != nil {
		return err
	}
	if wait {
		due := len(units)
		units = slices.DeleteFunc(units, func(u backlogUnit) bool { return !u.missing })
		if len(units) == 0 && due > 0 {
			return &sqlite.BudgetDeferred{At: time.Now().Add(upgradeRecheck), Reason: "backlog: " + waitingForDownloads}
		}
	}
	limit := len(units)
	if slices.ContainsFunc(enabled, func(cfg ports.IndexerConfig) bool { return cfg.DailyRequestCap > 0 }) {
		limit = min(limit, backlogRationedTurn)
	}
	end, searched := time.Now().Add(backlogTurn), 0
	defer func() {
		if searched > 0 {
			s.InvalidateWanted()
		}
	}()
	for _, u := range units[:limit] {
		if ctx.Err() != nil || s.draining() {
			return &sqlite.BudgetDeferred{At: time.Now(), Reason: "backlog: stopped for a restart"}
		}
		if !u.missing {
			// The grabs of this very step may have filled the queue.
			if full, err := s.upgradesMustWait(ctx); err != nil {
				return err
			} else if full {
				return &sqlite.BudgetDeferred{At: time.Now().Add(slotHandover), Reason: "backlog: " + waitingForDownloads}
			}
		}
		if ok, at := s.anyIndexerAskable(ctx, enabled); !ok {
			if latest := time.Now().Add(backlogRecheck); at.After(latest) {
				at = latest
			}
			return &sqlite.BudgetDeferred{At: at, Reason: "backlog: waiting for an indexer that can be asked"}
		}
		tally, err := s.searchAndGrabBest(ctx, u.w, enabled)
		if err != nil {
			s.log.Warn("backlog: search failed", "wantable", u.w.ID(), "err", err)
		}
		if ctx.Err() != nil {
			return &sqlite.BudgetDeferred{At: time.Now(), Reason: "backlog: stopped for a restart"}
		}
		if tally.Answered == 0 && tally.Deferred {
			// The indexers that could be asked all failed, and one that may
			// well answer has its allowance spent. Wait for that one.
			return &sqlite.BudgetDeferred{At: s.allowanceReturns(ctx, enabled), Reason: "backlog: waiting for an indexer that can be asked"}
		}
		searched++
		if time.Now().After(end) {
			break
		}
	}
	if searched < len(units) {
		// The records are the progress. If they cannot be written, stop
		// instead of searching the same titles forever.
		last, err := s.db.LastSearches(ctx)
		if err != nil {
			return err
		}
		if last[string(units[0].w.ID())].Any.UnixMilli() < p.Started {
			return errors.New("backlog: a search left no record")
		}
		// A pass may take days. Failures along the way must not add up to the
		// job's last attempt while it is getting somewhere.
		if _, err := s.db.W.ExecContext(ctx, `UPDATE jobs SET attempts=1 WHERE id=? AND state='leased'`, j.ID); err != nil {
			return err
		}
		return &sqlite.BudgetDeferred{At: time.Now().Add(slotHandover), Reason: "backlog: more titles to search"}
	}
	if wait {
		// Everything missing is searched; the upgrades are still to come.
		return &sqlite.BudgetDeferred{At: time.Now().Add(slotHandover), Reason: "backlog: more titles to search"}
	}
	// A pass started while this step ran makes every title due again.
	res, err := s.db.W.ExecContext(ctx, `UPDATE jobs SET payload=json_set(payload,'$.closing',json('true')) WHERE id=? AND json_extract(payload,'$.started')=?`, j.ID, p.Started)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return &sqlite.BudgetDeferred{At: time.Now(), Reason: "backlog: a new pass started"}
	}
	return nil
}

// allowanceReturns is when the first indexer that cannot be asked now can be,
// at least a minute and at most backlogRecheck away.
func (s *Service) allowanceReturns(ctx context.Context, enabled []ports.IndexerConfig) time.Time {
	now := time.Now()
	at := now.Add(backlogRecheck)
	for _, cfg := range enabled {
		var deferred *sqlite.BudgetDeferred
		if errors.As(s.db.CheckIndexerRequest(ctx, cfg.ID, "search", true, now), &deferred) && deferred.At.Before(at) {
			at = deferred.At
		}
	}
	if soonest := now.Add(time.Minute); at.Before(soonest) {
		at = soonest
	}
	return at
}

// anyIndexerAskable reports whether at least one indexer would take an
// automatic search now, and if not when the first one will. With none, a
// search would only record that nobody was asked.
func (s *Service) anyIndexerAskable(ctx context.Context, enabled []ports.IndexerConfig) (bool, time.Time) {
	var first time.Time
	for _, cfg := range enabled {
		err := s.db.CheckIndexerRequest(ctx, cfg.ID, "search", true, time.Now())
		var deferred *sqlite.BudgetDeferred
		if !errors.As(err, &deferred) {
			return true, time.Time{} // askable, or unreadable: the search itself reports that
		}
		if first.IsZero() || deferred.At.Before(first) {
			first = deferred.At
		}
	}
	return false, first
}

// draining reports whether new work is paused for maintenance. The probe is
// deliberately not a child of the running task: a child is always admitted.
func (s *Service) draining() bool {
	_, release, err := ports.TryWork(context.Background(), s.admission, "backlog drain check")
	if err != nil {
		return errors.Is(err, ports.ErrMaintenance)
	}
	release()
	return false
}

// activeWindow is how recently something must have been watched to count as
// "being watched". A month covers the gap between seasons of a show somebody
// is following without letting a series they finished last spring outrank
// one they started on Tuesday.
const activeWindow = 30 * 24 * time.Hour

// activelyWatched is the items somebody watched within activeWindow, empty
// without Cinema paired. Order is an optimization: failing to read it must
// not stop the backlog from running.
func (s *Service) activelyWatched(ctx context.Context) map[int64]time.Time {
	active, err := s.db.ActivelyWatched(ctx, time.Now().Add(-activeWindow))
	if err != nil {
		s.log.Debug("backlog: cannot read watch signals", "err", err)
		return nil
	}
	return active
}

// watchedFirst puts what somebody is watching at the front, for the RSS pass:
// it matches one feed against the whole wanted list, so order only decides who
// is offered a release first.
func (s *Service) watchedFirst(ctx context.Context, wanted []domain.Wantable) []domain.Wantable {
	active := s.activelyWatched(ctx)
	if len(active) == 0 {
		return wanted
	}
	out := make([]domain.Wantable, 0, len(wanted))
	var rest []domain.Wantable
	for _, w := range wanted {
		if _, ok := active[w.MediaItemID()]; ok {
			out = append(out, w)
		} else {
			rest = append(rest, w)
		}
	}
	return append(out, rest...)
}

// backlogOrder turns the wanted list into the pass's searches, in order.
//
// Three groups take turns: what somebody is watching, what is missing, and
// what could be better. Within each the longest-unsearched goes first. When an
// indexer's request allowance ends a pass early, each group has had its share
// and what was left out leads the next pass. A fixed order starved everything
// past the first few titles, and upgrades entirely (field report 2026-12-31).
func backlogOrder(wanted []domain.Wantable, active map[int64]time.Time, last map[string]sqlite.LastSearch) []backlogUnit {
	var units []backlogUnit
	seasons := map[string]int{}
	for _, w := range wanted {
		_, watching := active[w.MediaItemID()]
		ep, ok := w.(domain.EpisodeWantable)
		if !ok {
			units = append(units, backlogUnit{w: w, missing: !w.OnDisk(), watching: watching, last: last[string(w.ID())]})
			continue
		}
		id := string(domain.SeasonWantable{Item: ep.Item, Season: ep.Season, Copy: ep.Copy}.ID())
		if i, seen := seasons[id]; seen {
			units[i].missing = units[i].missing || !ep.OnDisk()
			continue
		}
		seasons[id] = len(units)
		units = append(units, backlogUnit{w: w, season: &ep, missing: !ep.OnDisk(), watching: watching, last: last[id]})
	}
	var lanes [3][]backlogUnit
	for _, u := range units {
		switch {
		case u.watching:
			lanes[0] = append(lanes[0], u)
		case u.missing:
			lanes[1] = append(lanes[1], u)
		default:
			lanes[2] = append(lanes[2], u)
		}
	}
	for _, lane := range lanes {
		slices.SortStableFunc(lane, func(a, b backlogUnit) int {
			if c := a.last.Complete.Compare(b.last.Complete); c != 0 {
				return c
			}
			return a.last.Any.Compare(b.last.Any)
		})
	}
	out := make([]backlogUnit, 0, len(units))
	for i := 0; len(out) < len(units); i++ {
		for _, lane := range lanes {
			if i < len(lane) {
				out = append(out, lane[i])
			}
		}
	}
	return out
}
