package acquisition

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

// BacklogSearch actively searches the indexers for everything wanted, missing
// and upgradable alike: the catch-up pass for what RSS already scrolled past
// (blueprint §5.1). It has no cap of its own. What bounds a pass is each
// indexer's request allowance, and backlogOrder decides who goes without when
// that runs out.
func (s *Service) BacklogSearch(ctx context.Context) error {
	wanted, err := s.Wanted(ctx)
	if err != nil {
		return err
	}
	wanted = s.notInFlight(ctx, wanted)
	if len(wanted) == 0 {
		return nil
	}
	enabled, err := s.enabledIndexers(ctx)
	if err != nil || len(enabled) == 0 {
		return err
	}
	last, err := s.db.LastSearches(ctx)
	if err != nil {
		return err
	}
	units := backlogOrder(wanted, s.activelyWatched(ctx), last)

	var failed []error
	searched, seasons, unasked := 0, 0, 0
	for _, u := range units {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.draining() {
			// A pass over a large library takes a while; a deployment
			// waiting for it to finish must not. What is left goes first
			// next time.
			s.log.Info("backlog: stopped for maintenance", "searched", searched, "seasons", seasons, "total", len(units))
			break
		}
		if ep := u.season; ep != nil {
			// The season queue waits for request allowance by itself.
			if err := s.enqueueSeason(ctx, ep.Item, ep.Copy, ep.Season, seasonTriggerBacklog, u.missing); err != nil {
				// One unreadable season must not keep the rest from their turn.
				s.log.Warn("backlog: season not queued", "wantable", ep.ID(), "err", err)
				failed = append(failed, fmt.Errorf("season %d of item %d: %w", ep.Season, ep.Item, err))
				continue
			}
			seasons++
			continue
		}
		if unasked > 0 || !s.anyIndexerAskable(ctx, enabled) {
			unasked++
			continue
		}
		searched++
		if _, err := s.searchAndGrabBest(ctx, u.w, enabled); err != nil {
			s.log.Warn("backlog: search failed", "wantable", u.w.ID(), "err", err)
		}
	}
	if unasked > 0 {
		s.log.Info("backlog: no indexer can be asked now; the rest goes first next pass", "left", unasked)
	}
	s.log.Info("backlog: pass finished", "searched", searched, "seasons", seasons, "total", len(units))
	if searched+seasons > 0 {
		s.InvalidateWanted()
	}
	return errors.Join(failed...)
}

// anyIndexerAskable reports whether at least one indexer would take an
// automatic search now. With none, a search would only record that nobody was
// asked.
func (s *Service) anyIndexerAskable(ctx context.Context, enabled []ports.IndexerConfig) bool {
	for _, cfg := range enabled {
		err := s.db.CheckIndexerRequest(ctx, cfg.ID, "search", true, time.Now())
		var deferred *sqlite.BudgetDeferred
		if !errors.As(err, &deferred) {
			return true // askable, or unreadable: the search itself reports that
		}
	}
	return false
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
