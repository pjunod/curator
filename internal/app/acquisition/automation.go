package acquisition

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/acquisitionplan"
	"github.com/pjunod/monarr/internal/domain/decision"
	"github.com/pjunod/monarr/internal/domain/format"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/language"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/parser"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// backlogPerRun bounds how many wantables one backlog pass searches, so a
// large library doesn't hammer indexers in a single run.
const backlogPerRun = 20

func (s *Service) enabledIndexers(ctx context.Context) ([]ports.IndexerConfig, error) {
	indexers, err := s.db.ListIndexers(ctx)
	if err != nil {
		return nil, err
	}
	var enabled []ports.IndexerConfig
	for _, ic := range indexers {
		if ic.Enabled {
			enabled = append(enabled, ic)
		}
	}
	return enabled, nil
}

// sizeImplausible reports whether a release's advertised size can hold what
// its name claims, and why not.
//
// Automation gets the veto; interactive search only gets the warning. Somebody
// looking at a list can see "500 MB" next to "Remux 2160p" and decide for
// themselves — maybe the tracker's size field is wrong, maybe they know
// something monarr does not. An unattended loop at 3am cannot, and the cost of
// it guessing wrong is a fake file that marks the item satisfied and ends the
// search. That asymmetry runs through the whole decision engine already: gate
// the robot, never the person.
func sizeImplausible(claimed quality.Quality, r ports.Release, runtimeMin int) (decision.Rejection, bool) {
	bad, ok := mediainfo.SizeImplausible(claimed, r.Size, runtimeMin)
	if !ok {
		return decision.Rejection{}, false
	}
	return decision.Rejection{Code: decision.CodeSizeImplausible, Reason: bad.Reason}, true
}

// runtimeMemo caches item runtimes for one automation pass. An RSS sweep walks
// every release from every indexer against every wantable, so without this the
// same handful of items get their runtime read hundreds of times per run.
type runtimeMemo map[int64]int

func (m runtimeMemo) of(ctx context.Context, s *Service, w domain.Wantable) int {
	id := w.MediaItemID()
	if v, ok := m[id]; ok {
		return v
	}
	v := s.db.ItemRuntime(ctx, id)
	m[id] = v
	return v
}

// autoGrab sends an accepted release to a client on behalf of a wantable —
// the unattended twin of the interactive grab.
func (s *Service) autoGrab(ctx context.Context, w domain.Wantable, r ports.Release, evidence domain.MatchEvidence) (int64, error) {
	if _, book := w.(domain.BookWantable); !book {
		matches, err := s.releaseMatcher(ctx, time.Now())
		if err != nil {
			return 0, err
		}
		if work, ok := matches.index.Works[w.MediaItemID()]; ok {
			w = wantableWithIdentity(w, work.Identity)
		}
		resolved := matches.resolve(r)
		match := resolved.match(w)
		if !match.Matched {
			return 0, fmt.Errorf("identity changed before grab: %s", match.Reason)
		}
		evidence = matchEvidence(resolved.parsed, w, r, match)
	}
	season, episode := wantableGrabTarget(w)
	household, _ := ctx.Value(householdAdmissionKey{}).(householdAdmission)
	binge, err := s.bingeOrigin(ctx, w, household.ID != 0, r.Size)
	if err != nil {
		return 0, err
	}
	return s.Grab(ctx, GrabRequest{HouseholdTargetID: household.ID, HouseholdGeneration: household.Generation,
		BingePlanID: binge.PlanID, BingeTargetID: binge.TargetID, BingePriority: binge.Priority,
		MediaItemID: w.MediaItemID(), CopyID: domain.WantableCopy(w),
		Season: season, Episode: episode,
		Title: r.Title, DownloadURL: r.DownloadURL, Indexer: r.Indexer,
		SourceGUID: r.GUID, IndexerID: r.IndexerID,
		Protocol: r.Protocol, Size: r.Size,
		MatchEvidence: &evidence,
	})
}

// SyncRSS is the Phase 3 automation heart: pull each enabled indexer's
// recent releases, match them against the wanted index, and grab everything
// the decision engine accepts (blueprint §5.1 "RSS sync loop").
func (s *Service) SyncRSS(ctx context.Context) error {
	ctx, releaseWork, admissionErr := ports.EnterWork(ctx, s.admission, "SyncRSS")
	if admissionErr != nil {
		return admissionErr
	}
	defer releaseWork()
	s.rssSweepMu.Lock()
	defer s.rssSweepMu.Unlock()
	wanted, err := s.Wanted(ctx)
	if err != nil {
		return err
	}
	wanted = s.notInFlight(ctx, wanted)
	if len(wanted) == 0 {
		return nil
	}
	wanted = s.watchedFirst(ctx, wanted)
	matches, err := s.releaseMatcher(ctx, time.Now())
	if err != nil {
		return err
	}
	enabled, err := s.enabledIndexers(ctx)
	if err != nil || len(enabled) == 0 {
		return err
	}

	grabbed := map[string]bool{} // wantable id → grabbed this run
	runtimes := runtimeMemo{}
	memories := map[int64]releaseMemory{} // this sync's first look at each title
	for _, cfg := range enabled {
		due, interval, err := s.db.RSSDue(ctx, cfg.ID, time.Now())
		if err != nil || !due {
			continue
		}
		indexer := s.budgetIndexer(cfg, "rss", false)
		if provider, ok := indexer.(ports.IndexerCapabilitiesProvider); ok {
			caps, capsErr := provider.Capabilities(ctx)
			if capsErr != nil {
				s.log.Warn("rss: capabilities unavailable", "indexer", cfg.Name, "err", capsErr)
				continue
			}
			if caps.Generic.Known && !caps.Generic.Available {
				s.log.Info("rss: skipped because generic search is disabled", "indexer", cfg.Name)
				continue
			}
		}
		cctx, cancel := context.WithTimeout(ctx, s.searchTimeout)
		releases, err := indexer.FetchRSS(cctx)
		_ = s.db.MarkRSSDispatched(ctx, cfg.ID, time.Now(), interval)
		s.rememberIndexerDelay(ctx, cfg.ID, err)
		cancel()
		if err != nil {
			s.log.Warn("rss: fetch failed", "indexer", cfg.Name, "err", err)
			continue
		}
		for _, r := range releases {
			if s.skipCandidate(ctx, r.Title, r.Indexer) {
				continue
			}
			resolved := matches.resolve(r)
			p := resolved.parsed
			for _, w := range wanted {
				match := resolved.match(w)
				if !match.Matched {
					continue
				}
				// Now the title is known: refuse the exact post that already
				// failed for it, rather than grabbing what Grab will refuse.
				if s.skipCandidateFor(ctx, w.MediaItemID(), r) {
					continue
				}
				if grabbed[string(w.ID())] {
					continue
				}
				profile, err := s.db.GetProfile(ctx, w.ProfileID())
				if err != nil {
					continue
				}
				named := decision.Decide(releaseOf(p), w, profile)
				if !named.Accepted && !named.Measurable {
					continue
				}
				// The name is worth a look; what the release is known to
				// measure decides, or a sync would take it again every time.
				memory, seen := memories[w.MediaItemID()]
				if !seen {
					if memory, err = s.releaseMemory(ctx, w.MediaItemID()); err != nil {
						s.log.Warn("rss: could not read what this title's releases measured", "wantable", w.ID(), "err", err)
						continue
					}
					memories[w.MediaItemID()] = memory
				}
				if named = memory.decide(memory.judge(r, p, w), r, w, profile); !named.Accepted && !named.Measurable {
					continue
				}
				if why, bad := sizeImplausible(p.Quality, r, runtimes.of(ctx, s, w)); bad {
					s.log.Info("rss: declined on size", "release", r.Title, "why", why.Reason)
					continue
				}
				if ep, ok := w.(domain.EpisodeWantable); ok {
					checkpoint := seasonCheckpoint{ItemID: ep.Item, CopyID: ep.Copy, Season: ep.Season}
					_, _, _, targets, packEligible, e := s.seasonSnapshot(ctx, checkpoint)
					if e != nil {
						continue
					}
					if p.SeasonPack || (packEligible && len(targets) >= 2) {
						// A season search is queued only for a release its
						// name already makes worth it: the backlog's season
						// plans measure the ones it can only suggest, and a
						// sync must not re-queue a search per unsure post.
						if !named.Accepted {
							continue
						}
						if e = s.enqueueRSSSeason(ctx, ep, r, profile); e != nil {
							return e
						}
						grabbed[string(w.ID())] = true
						continue
					}
					if !exactWantedCandidate(p) {
						continue
					}
				}
				unlock, err := s.reservations.acquire(ctx, w)
				if err != nil {
					return err
				}
				fresh, err := s.wantableFromID(ctx, string(w.ID()))
				if err != nil || !fresh.Monitored() || len(s.notInFlight(ctx, []domain.Wantable{fresh})) == 0 {
					unlock()
					continue
				}
				// RSS is an automatic grab like any other; the regrab cap is
				// what stops a wantable whose every grab fails from cycling.
				if capped, spent := s.regrabCapped(ctx, fresh); capped {
					unlock()
					s.log.Info("rss: regrab capped; not grabbing", "release", r.Title,
						"wantable", fresh.ID(), "failed_grabs", spent)
					continue
				}
				freshProfile, err := s.db.GetProfile(ctx, fresh.ProfileID())
				if err != nil || !wants(freshProfile, fresh) {
					unlock()
					continue
				}
				// Read again: a download may have finished since the first look.
				if memory, err = s.releaseMemory(ctx, w.MediaItemID()); err != nil {
					unlock()
					s.log.Warn("rss: could not read what this title's releases measured", "wantable", w.ID(), "err", err)
					continue
				}
				known := memory.judge(r, p, fresh)
				named = memory.decide(known, r, fresh, freshProfile)
				if !named.Accepted && !named.Measurable {
					unlock()
					continue
				}
				// RSS grabs are measured like searched ones (ADR 0031 §6),
				// and a name that can only suggest an HDR upgrade is grabbed
				// only on a measurement. One already measured is decided.
				if !known.HDR.Measured {
					if ok, why := s.preflightOne(ctx, fresh, freshProfile, r, p, named); !ok {
						unlock()
						s.log.Info("rss: declined on pre-flight", "release", r.Title, "why", why.Reason)
						continue
					}
				}
				evidence := matchEvidence(p, fresh, r, match)
				id, err := s.autoGrab(ctx, fresh, r, evidence)
				if err != nil {
					unlock()
					s.log.Warn("rss: grab failed", "release", r.Title, "err", err)
					continue
				}
				unlock()
				s.recordSearch(ctx, fresh, "rss", searchTally{Seen: 1, Matched: 1, Accepted: 1, Grabbed: r.Title, DownloadID: id}, nil)
				grabbed[string(w.ID())] = true
				s.log.Info("rss: grabbed", "release", r.Title, "wantable", w.ID())
			}
		}
	}
	if len(grabbed) > 0 {
		s.InvalidateWanted()
	}
	return nil
}

// BacklogSearch actively searches indexers for wanted items — the catch-up
// pass for things RSS already scrolled past (blueprint §5.1).
func (s *Service) BacklogSearch(ctx context.Context) error {
	wanted, err := s.Wanted(ctx)
	if err != nil {
		return err
	}
	wanted = s.notInFlight(ctx, wanted)
	if len(wanted) == 0 {
		return nil
	}
	wanted = s.watchedFirst(ctx, wanted)
	enabled, err := s.enabledIndexers(ctx)
	if err != nil || len(enabled) == 0 {
		return err
	}

	wanted = missingFirst(wanted)
	queued := map[string]bool{}
	searched := 0
	for _, w := range wanted {
		if searched >= backlogPerRun {
			s.log.Info("backlog: per-run cap reached", "cap", backlogPerRun)
			break
		}
		if ep, ok := w.(domain.EpisodeWantable); ok {
			key := seasonJobKey(ep.Item, ep.Copy, ep.Season)
			if !queued[key] {
				if err := s.enqueueSeason(ctx, ep.Item, ep.Copy, ep.Season, "backlog", !ep.OnDisk()); err != nil {
					return err
				}
				queued[key] = true
				searched++
			}
			continue
		}
		searched++
		if _, err := s.searchAndGrabBest(ctx, w, enabled); err != nil {
			s.log.Warn("backlog: search failed", "wantable", w.ID(), "err", err)
		}
	}
	if searched > 0 {
		s.InvalidateWanted()
	}
	return nil
}

// activeWindow is how recently something must have been watched to count as
// "being watched". A month covers the gap between seasons of a show somebody
// is following without letting a series they finished last spring outrank
// one they started on Tuesday.
const activeWindow = 30 * 24 * time.Hour

// watchedFirst reorders the backlog so things somebody is actually watching
// are searched first (master plan §11.1).
//
// This matters because of the per-run cap: what gets searched first is, on a
// large backlog, what gets searched at all this run. Being three episodes
// into a series and waiting a week for the upgrade — while a film nobody has
// opened in two years is retried nightly — is the case this exists for.
//
// A stable partition rather than a score. The signal is "somebody watched
// this recently", and turning a handful of timestamps into a numeric
// intensity would be precision nobody asked for and nobody could check.
// Without plurx paired the map is empty and the order is exactly what it was.
func (s *Service) watchedFirst(ctx context.Context, wanted []domain.Wantable) []domain.Wantable {
	active, err := s.db.ActivelyWatched(ctx, time.Now().Add(-activeWindow))
	if err != nil {
		// Ordering is an optimization; failing to read it must not stop the
		// backlog from running at all.
		s.log.Debug("backlog: cannot read watch signals", "err", err)
		return wanted
	}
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
	if len(out) > 0 {
		s.log.Info("backlog: prioritizing what is being watched",
			"active", len(out), "total", len(wanted))
	}
	return append(out, rest...)
}

// searchTally counts what one wantable's search saw, so a caller can say
// something truer than "nothing happened".
//
// The funnel is the diagnosis: 0 seen means the indexers returned nothing for
// the query, seen>0 with matched 0 means the releases were for something else
// (or the title does not normalize the same way), and matched>0 with accepted
// 0 means the profile turned every one of them down. Those are three
// completely different problems and they used to look identical from outside.
type searchTally struct {
	Seen     int    // releases returned, after de-duplication
	Matched  int    // releases the matcher tied to this wantable
	Accepted int    // of those, ones the profile would take
	Grabbed  string // release title, "" if nothing was grabbed
	// Incomplete names every indexer that could not be fully searched, and
	// why ("nzb.life: indexer search request allowance exhausted; retry at
	// …"). Without it a search the request budget refused before any wire
	// call is indistinguishable from an indexer that answered with nothing —
	// Seen is 0 either way — and the person is told there are no releases
	// when nobody was asked.
	Incomplete []string
	// TopRejection is the commonest reason a seen release was refused, with
	// its count ("below the profile's cutoff (9 of 11)"); Skipped is set when
	// the wantable was not searched at all, and why. DownloadID is the grab.
	TopRejection string
	Skipped      string
	DownloadID   int64
	// OverBudget counts acceptable releases refused for size alone: larger
	// than a binge plan's remaining budget, or of unknown size.
	OverBudget int
}

// CodeOverBudget is a release a binge plan's remaining budget cannot hold.
const CodeOverBudget = "over_budget"

// rejections counts why seen releases were refused, by code, keeping the
// first wording seen for each so the record reads as a sentence.
type rejections struct {
	count map[string]int
	words map[string]string
	order []string
}

func (r *rejections) add(code, reason string) {
	if r.count == nil {
		r.count, r.words = map[string]int{}, map[string]string{}
	}
	if _, ok := r.count[code]; !ok {
		r.order = append(r.order, code)
		r.words[code] = reason
	}
	r.count[code]++
}

func (r *rejections) top(seen int) string {
	best := ""
	for _, code := range r.order {
		if best == "" || r.count[code] > r.count[best] {
			best = code
		}
	}
	if best == "" {
		return ""
	}
	return fmt.Sprintf("%s (%d of %d)", r.words[best], r.count[best], seen)
}

type searchTriggerKey struct{}

// withSearchTrigger names who ran a search, for its search record: wanted,
// replacement. Unset, a manual search is "manual" and anything else
// "automatic".
func withSearchTrigger(ctx context.Context, trigger string) context.Context {
	return context.WithValue(ctx, searchTriggerKey{}, trigger)
}

func searchTrigger(ctx context.Context) string {
	if t, _ := ctx.Value(searchTriggerKey{}).(string); t != "" {
		return t
	}
	if manualSearch(ctx) {
		return "manual"
	}
	return "automatic"
}

// recordSearch writes one search record for the item page's Searched stage.
// It is a record of what happened, never a reason to fail the search: a
// write error is logged and dropped.
func (s *Service) recordSearch(ctx context.Context, w domain.Wantable, trigger string, t searchTally, err error) {
	season, episode := wantableGrabTarget(w)
	r := sqlite.SearchRecord{MediaItemID: w.MediaItemID(), CopyID: domain.WantableCopy(w), WantableID: string(w.ID()),
		Season: season, Episode: episode, Trigger: trigger, Seen: t.Seen, Matched: t.Matched, Accepted: t.Accepted,
		TopRejection: t.TopRejection, Grabbed: t.Grabbed, DownloadID: t.DownloadID, Skipped: t.Skipped}
	if r.Skipped == "" && t.Seen == 0 && t.Grabbed == "" && len(t.Incomplete) > 0 {
		r.Skipped, r.Error = SkipIndexersUnavailable, strings.Join(t.Incomplete, "; ")
	}
	if err != nil {
		r.Error = err.Error()
	}
	// Detached from the caller's cancellation: a cancelled Wanted run still
	// searched, and the record of it is what the item page shows.
	if e := s.db.RecordSearch(context.WithoutCancel(ctx), r); e != nil {
		s.log.Warn("search record: write failed", "wantable", w.ID(), "err", e)
	}
}

type manualSearchKey struct{}

// WithManualSearch marks a search as one a person is waiting on. It is charged
// to the indexer's interactive allowance (reserve, then headroom, then unspent
// search capacity) instead of the automatic one, which is rationed over twelve
// hours so unattended passes cannot starve each other. A pressed button is not
// unattended work, and docs/settings.md already promises manual searches the
// interactive allowance.
func WithManualSearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, manualSearchKey{}, true)
}

func manualSearch(ctx context.Context) bool {
	manual, _ := ctx.Value(manualSearchKey{}).(bool)
	return manual
}

// incompleteReasons folds one indexer's per-tier failures into distinct
// "indexer: reason" lines. Every tier of a budget refusal carries the same
// reason; repeating it per tier is noise.
func incompleteReasons(indexer string, reasons []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, reason := range reasons {
		if rest, ok := strings.CutPrefix(reason, "tier "); ok {
			if _, after, found := strings.Cut(rest, ": "); found {
				reason = after
			}
		}
		if seen[reason] {
			continue
		}
		seen[reason] = true
		out = append(out, indexer+": "+reason)
	}
	return out
}

// searchAndGrabBest runs the wantable's planned queries against the given
// indexers and grabs the single best accepted release, if any.
//
// The indexer fan-out is concurrent, as it is in interactive search. It was
// serial, which was tolerable when only the nightly backlog called this and
// is not now that a person can be sitting in front of it: with the 30 s
// per-call bound, four indexers meant a two-minute worst case.
func (s *Service) searchAndGrabBest(ctx context.Context, w domain.Wantable,
	enabled []ports.IndexerConfig) (searchTally, error) {
	return s.searchAndGrabBestWhere(ctx, w, enabled, nil)
}

// candidatePredicate narrows an automatic search without changing the
// decision engine. Explicit Wanted searches use it to reject packs and
// multi-episode releases both while planning queries and before the grab.
type candidatePredicate func(parser.Parsed) bool

func (s *Service) searchAndGrabBestWhere(ctx context.Context, w domain.Wantable,
	enabled []ports.IndexerConfig, allowed candidatePredicate) (searchTally, error) {
	return s.searchAndGrabBestScoped(ctx, w, enabled, allowed, nil)
}

func (s *Service) searchAndGrabBestScoped(ctx context.Context, w domain.Wantable,
	enabled []ports.IndexerConfig, allowed candidatePredicate, beforeGrab func() error) (tally searchTally, err error) {
	if pack, ok := w.(domain.SeasonWantable); ok {
		// The season comparison writes its own record when it runs.
		return searchTally{}, s.enqueueSeason(ctx, pack.Item, pack.Copy, pack.Season, "automatic", true)
	}
	defer func() { s.recordSearch(ctx, w, searchTrigger(ctx), tally, err) }()
	return s.searchAndGrabBestUnrecorded(ctx, w, enabled, allowed, beforeGrab)
}

func (s *Service) searchAndGrabBestUnrecorded(ctx context.Context, w domain.Wantable,
	enabled []ports.IndexerConfig, allowed candidatePredicate, beforeGrab func() error) (searchTally, error) {
	// Refuse an invalid caller snapshot explicitly. Re-resolving below is for
	// freshness after reservation wait, not permission to silently substitute a
	// different profile for a malformed or stale request.
	if _, err := s.db.GetProfile(ctx, w.ProfileID()); err != nil {
		return searchTally{}, err
	}
	release, err := s.reservations.acquire(ctx, w)
	if err != nil {
		return searchTally{}, err
	}
	defer release()
	if beforeGrab != nil {
		if err := beforeGrab(); err != nil {
			return searchTally{}, err
		}
	}
	// A caller may have waited behind a season/episode operation for this
	// item-copy. Re-resolve after acquiring, because that predecessor may have
	// satisfied the target or put it in flight while this caller waited.
	fresh, err := s.wantableFromID(ctx, string(w.ID()))
	if err != nil {
		return searchTally{Skipped: "no_longer_wanted"}, nil
	}
	if !fresh.Monitored() {
		return searchTally{Skipped: SkipUnmonitored}, nil
	}
	profile, err := s.db.GetProfile(ctx, fresh.ProfileID())
	if err != nil {
		return searchTally{}, err
	}
	if !wants(profile, fresh) {
		return searchTally{Skipped: "no_longer_wanted"}, nil
	}
	if len(s.notInFlight(ctx, []domain.Wantable{fresh})) == 0 {
		return searchTally{Skipped: SkipInFlight}, nil
	}
	w = fresh
	return s.searchAndGrabBestReserved(ctx, w, enabled, allowed, beforeGrab)
}

func (s *Service) searchAndGrabBestReserved(ctx context.Context, w domain.Wantable,
	enabled []ports.IndexerConfig, allowed candidatePredicate, beforeGrab func() error) (searchTally, error) {
	if pack, ok := w.(domain.SeasonWantable); ok {
		return searchTally{}, s.enqueueSeason(ctx, pack.Item, pack.Copy, pack.Season, "automatic", true)
	}
	return s.searchAndGrabDirect(ctx, w, enabled, allowed, noSizeCap, beforeGrab)
}

// noSizeCap: searchAndGrabDirect takes any release size.
const noSizeCap int64 = -1

// searchAndGrabRecorded searches and grabs w directly, a season pack
// included, and writes the search record. The caller holds w's reservation.
func (s *Service) searchAndGrabRecorded(ctx context.Context, w domain.Wantable, enabled []ports.IndexerConfig,
	allowed candidatePredicate, maxBytes int64, beforeGrab func() error) (tally searchTally, err error) {
	defer func() { s.recordSearch(ctx, w, searchTrigger(ctx), tally, err) }()
	return s.searchAndGrabDirect(ctx, w, enabled, allowed, maxBytes, beforeGrab)
}

// searchAndGrabDirect searches every enabled indexer for w and grabs the best
// accepted release. A season wantable is searched as a pack here rather than
// handed to the season planner: only a caller that has already decided a pack
// is what it wants (a binge plan's pack fallback, ADR 0033 §8) comes here
// with one. maxBytes >= 0 refuses any release larger than it, or of unknown
// size (counted in OverBudget).
func (s *Service) searchAndGrabDirect(ctx context.Context, w domain.Wantable,
	enabled []ports.IndexerConfig, allowed candidatePredicate, maxBytes int64, beforeGrab func() error) (searchTally, error) {
	var tally searchTally
	profile, err := s.db.GetProfile(ctx, w.ProfileID())
	if err != nil {
		return tally, err
	}

	formats, _ := s.db.ListCustomFormats(ctx)
	runtime := s.db.ItemRuntime(ctx, w.MediaItemID())
	matches, err := s.releaseMatcher(ctx, time.Now())
	if err != nil {
		return tally, err
	}
	memory, err := s.releaseMemory(ctx, w.MediaItemID())
	if err != nil {
		return tally, err
	}
	memory.aim, _ = ctx.Value(packAimKey{}).(domain.Wantable)

	var (
		mu       sync.Mutex
		releases []ports.Release
		wg       sync.WaitGroup
	)
	manual := manualSearch(ctx)
	for _, cfg := range enabled {
		wg.Add(1)
		go func(cfg ports.IndexerConfig) {
			defer wg.Done()
			// Either way the release is grabbed without a person reviewing
			// it, so the strict acquisition capabilities always apply; only
			// the allowance it is charged to differs.
			bucket, automatic := "search", true
			if manual {
				bucket, automatic = "interactive", false
			}
			indexer := s.budgetIndexerStrict(cfg, bucket, automatic, true)
			eligible := func(rs []ports.Release) bool {
				eligible := false
				for _, release := range rs {
					if s.skipCandidateFor(ctx, w.MediaItemID(), release) {
						continue
					}
					resolved := matches.resolve(release)
					parsed := resolved.parsed
					if allowed != nil && !allowed(parsed) {
						continue
					}
					if !resolved.match(w).Matched {
						continue
					}
					rel := memory.judge(release, parsed, w)
					if !memory.decide(rel, release, w, profile).Accepted {
						continue
					}
					if _, bad := sizeImplausible(parsed.Quality, release, runtime); bad {
						continue
					}
					if _, episode := w.(domain.EpisodeWantable); episode && !profile.Met(rel.Quality, true) {
						continue
					}
					eligible = true
					break
				}
				return eligible
			}
			rs, reasons := s.executeIndexerSearch(ctx, indexer, w, false, eligible)
			for _, reason := range reasons {
				s.log.Warn("auto search: indexer incomplete", "indexer", cfg.Name, "reason", reason)
			}
			mu.Lock()
			releases = append(releases, rs...)
			tally.Incomplete = append(tally.Incomplete, incompleteReasons(cfg.Name, reasons)...)
			mu.Unlock()
		}(cfg)
	}
	wg.Wait()
	sort.Strings(tally.Incomplete)

	type scored struct {
		r        ports.Release
		p        parser.Parsed
		q        quality.Quality
		hdr      hdr.Evidence
		score    int
		evidence domain.MatchEvidence
		// refusal is set while the release is only Measurable: refused on
		// its name, kept for pre-flight to measure, and dropped with this
		// reason unless a measurement accepts it.
		refusal *decision.Rejection
		// unproven is set while an accepted release is an upgrade only if
		// its named HDR is true (decision.HDRUnproven).
		unproven bool
	}
	better := func(a, b *scored) bool { // is a strictly better than b
		if ep, ok := w.(domain.EpisodeWantable); ok {
			key := acquisitionplan.EpisodeKey(ep.EpisodeID)
			candidate := func(c *scored, k string) acquisitionplan.Candidate {
				class := quality.Rank(c.q)
				if profile.Met(c.q, true) {
					class = acquisitionplan.TargetMet
				}
				return acquisitionplan.Candidate{Key: acquisitionplan.CandidateKey(k), Pref: acquisitionplan.Preference{Class: class, QualityRank: quality.Rank(c.q), FormatScore: c.score, HDRRank: profile.HDRRank(c.hdr.Tier), HDRMeasured: c.hdr.Measured}, Eligible: []acquisitionplan.EpisodeKey{key}, Payload: []acquisitionplan.EpisodeKey{key}, SizeBytes: c.r.Size, SizeKnown: c.r.Size > 0, Protocol: c.r.Protocol, Seeders: c.r.Seeders, SeedersKnown: c.r.SeedersKnown}
			}
			ka, kb := a.r.Title+"|"+a.r.GUID, b.r.Title+"|"+b.r.GUID
			if ka == kb {
				ka += "|" + a.r.DownloadURL
				kb += "|" + b.r.DownloadURL
			}
			if ka == kb {
				return false
			}
			p, e := acquisitionplan.Build(acquisitionplan.Input{Episodes: []acquisitionplan.EpisodeKey{key}, Candidates: []acquisitionplan.Candidate{candidate(a, ka), candidate(b, kb)}})
			return e == nil && len(p.Releases) > 0 && string(p.Releases[0]) == ka
		}
		if quality.Rank(a.q) != quality.Rank(b.q) {
			return quality.Rank(a.q) > quality.Rank(b.q)
		}
		if hdrBetter(profile, a.hdr, b.hdr) || hdrBetter(profile, b.hdr, a.hdr) {
			return hdrBetter(profile, a.hdr, b.hdr)
		}
		if a.score != b.score {
			return a.score > b.score
		}
		return a.r.Seeders > b.r.Seeders
	}
	var accepted []*scored
	var refused rejections
	for _, r := range deduplicateReleases(releases) {
		tally.Seen++

		if s.skipCandidateFor(ctx, w.MediaItemID(), r) {
			refused.add("blocklisted", "blocklisted or already tried")
			continue
		}
		resolved := matches.resolve(r)
		p := resolved.parsed
		if allowed != nil && !allowed(p) {
			refused.add("scope", "a pack or multi-episode release")
			continue
		}
		match := resolved.match(w)
		if !match.Matched {
			refused.add("identity", "failed release identity")
			continue
		}
		tally.Matched++
		rel := memory.judge(r, p, w)
		d := memory.decide(rel, r, w, profile)
		if !d.Accepted && !d.Measurable {
			if len(d.Rejections) > 0 {
				refused.add(d.Rejections[0].Code, d.Rejections[0].Reason)
			}
			continue
		}
		if why, bad := sizeImplausible(p.Quality, r, runtime); bad {
			s.log.Info("auto search: declined on size", "release", r.Title, "why", why.Reason)
			refused.add(why.Code, why.Reason)
			continue
		}
		if maxBytes >= 0 && (r.Size <= 0 || r.Size > maxBytes) {
			refused.add(CodeOverBudget, "larger than the binge plan's remaining budget")
			tally.OverBudget++
			continue
		}
		c := &scored{r: r, p: p, q: rel.Quality, hdr: rel.HDR, score: format.Score(r.Title, formats), evidence: matchEvidence(p, w, r, match), unproven: d.HDRUnproven}
		if !d.Accepted && len(d.Rejections) > 0 {
			c.refusal = &d.Rejections[0]
		}
		accepted = append(accepted, c)
	}
	sort.SliceStable(accepted, func(i, j int) bool { return better(accepted[i], accepted[j]) })
	// Pre-flight (ADR 0031 §6): measure the best few before choosing, and
	// choose on the measurement.
	if top, bytes, ok := profile.Probes(); ok && len(accepted) > 0 {
		if prober, ok := s.releaseProber(ctx); ok {
			// Releases accepted on their name take the probe slots first: a
			// release only Measurable must not push one that would be grabbed
			// out of measurement (and past the profile's skip rule).
			var could []*scored
			var rels []ports.Release
			for _, unsure := range []bool{false, true} {
				for _, c := range accepted {
					if c.r.Protocol == ports.ProtocolUsenet && !c.hdr.Measured && (c.refusal != nil) == unsure {
						could, rels = append(could, c), append(rels, c.r)
					}
				}
			}
			order, _, n := s.probes.order(rels, top, time.Now())
			picked := make([]*scored, n)
			rels = make([]ports.Release, n)
			for i, at := range order[:n] {
				picked[i], rels[i] = could[at], could[at].r
			}
			evidence := s.probeReleases(ctx, prober, w.MediaItemID(), rels, bytes)
			drop := map[*scored]bool{}
			answered := map[*scored]bool{}
			for i, c := range picked {
				ev := evidence[i]
				if ev == nil {
					continue
				}
				answered[c] = ev.answered()
				s.recordDiscMaster(ctx, w.MediaItemID(), ev)
				switch {
				case ev.measured():
					if d := memory.decide(memory.judgeProbed(c.r, c.p, w, ev), c.r, w, profile); !d.Accepted {
						s.log.Info("auto search: declined on the measured HDR", "release", c.r.Title, "tier", string(ev.Tier))
						if len(d.Rejections) > 0 {
							refused.add(d.Rejections[0].Code, d.Rejections[0].Reason)
						}
						drop[c] = true
						continue
					}
					c.hdr, c.refusal = hdr.Measure(ev.Tier), nil
				case c.refusal == nil && ev.refusesUnder(profile):
					s.log.Info("auto search: declined, could not measure", "release", c.r.Title, "reason", ev.Reason)
					refused.add(CodeProbeUnreadable, unreadableReason(ev))
					drop[c] = true
				}
			}
			kept := accepted[:0]
			for _, c := range accepted {
				// A probe could settle this one and has not: wait for it.
				// What this search measured is remembered, so the next one
				// measures further down the list.
				if c.unproven && c.r.Protocol == ports.ProtocolUsenet && !c.hdr.Measured && !answered[c] && !drop[c] {
					why := unprovenRejection(c.p)
					refused.add(why.Code, why.Reason)
					continue
				}
				if !drop[c] {
					kept = append(kept, c)
				}
			}
			accepted = kept
		}
	}
	// A release still refused on its name was not measured into acceptance
	// (not picked, not usenet, or the probe could not run): its refusal
	// stands.
	kept := accepted[:0]
	for _, c := range accepted {
		if c.refusal != nil {
			refused.add(c.refusal.Code, c.refusal.Reason)
			continue
		}
		kept = append(kept, c)
	}
	accepted = kept
	tally.Accepted = len(accepted)
	sort.SliceStable(accepted, func(i, j int) bool { return better(accepted[i], accepted[j]) })
	tally.TopRejection = refused.top(tally.Seen)
	if len(accepted) == 0 {
		return tally, nil
	}
	best := accepted[0]
	if beforeGrab != nil {
		if err := beforeGrab(); err != nil {
			return tally, err
		}
	} else {
		if capped, _ := s.regrabCapped(ctx, w); capped {
			tally.Skipped = "regrab_capped"
			return tally, nil
		}
		if len(s.notInFlight(ctx, []domain.Wantable{w})) == 0 {
			tally.Skipped = SkipInFlight
			return tally, nil
		}
	}
	id, err := s.autoGrab(ctx, w, best.r, best.evidence)
	if err != nil {
		return tally, fmt.Errorf("grab %q: %w", best.r.Title, err)
	}
	tally.Grabbed, tally.DownloadID = best.r.Title, id
	s.log.Info("auto search: grabbed", "release", best.r.Title, "wantable", w.ID())
	return tally, nil
}

// WantedSummary is one wanted entry for the API/UI.
type WantedSummary struct {
	WantableID  string `json:"wantableId"`
	MediaItemID int64  `json:"mediaItemId"`
	Title       string `json:"title"`
	Detail      string `json:"detail"`  // "S01E03", "by Author", "(2024)"
	Missing     bool   `json:"missing"` // false = cutoff unmet (upgrade wanted)
	Current     string `json:"current"` // current quality display, "" if missing
	Copy        string `json:"copy"`    // media-copy label; "" = the primary
	Reason      string `json:"reason"`  // missing | upgrade
	Kind        string `json:"kind"`    // movie | series | book
	CopyID      int64  `json:"copyId"`  // 0 = primary
	Season      *int   `json:"season,omitempty"`
	Episode     *int   `json:"episode,omitempty"`
}

// WantedList renders the wanted index for the API, stably ordered.
func (s *Service) WantedList(ctx context.Context) ([]WantedSummary, error) {
	wanted, err := s.Wanted(ctx)
	if err != nil {
		return nil, err
	}
	// The profiles say why an upgrade is wanted; a failed read is an error,
	// not a list that quietly drops the language reason.
	ps, err := s.db.ListProfiles(ctx)
	if err != nil {
		return nil, err
	}
	profiles := make(map[int64]quality.Profile, len(ps))
	for _, p := range ps {
		profiles[p.ID] = p
	}
	out := make([]WantedSummary, 0, len(wanted))
	for _, w := range wanted {
		ws := WantedSummary{
			WantableID: string(w.ID()), MediaItemID: w.MediaItemID(), Missing: true,
			Copy: domain.WantableCopyName(w), CopyID: domain.WantableCopy(w), Reason: "missing",
		}
		if q, ok := w.CurrentQuality(); ok {
			ws.Missing, ws.Current, ws.Reason = false, q.Display(), "upgrade"
			// The language rides along with the quality (ADR 0022) so
			// "upgrade from WEB-DL 1080p" reads "upgrade from WEB-DL 1080p
			// (German)" — only when the language is why it is wanted.
			if a := w.AudioLanguages(); a.Known && len(a.Languages) > 0 {
				if p, ok := profiles[w.ProfileID()]; ok && !p.LanguageMet(a) {
					ws.Current += " (" + strings.Join(displayAll(a.Languages), "/") + ")"
				}
			}
		}
		switch t := w.(type) {
		case domain.MovieWantable:
			ws.Title, ws.Detail, ws.Kind = t.Title, fmt.Sprintf("(%d)", t.Year), "movie"
		case domain.EpisodeWantable:
			season, episode := t.Season, t.Episode
			ws.Title, ws.Detail, ws.Kind = t.Title, fmt.Sprintf("S%02dE%02d", t.Season, t.Episode), "series"
			ws.Season, ws.Episode = &season, &episode
		case domain.BookWantable:
			ws.Title, ws.Kind = t.Title, "book"
			if t.Author != "" {
				ws.Detail = "by " + t.Author
			}
		}
		out = append(out, ws)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Title != out[j].Title {
			return out[i].Title < out[j].Title
		}
		return out[i].WantableID < out[j].WantableID
	})
	return out, nil
}

// displayAll renders language codes as names, in order.
func displayAll(codes []string) []string {
	out := make([]string, 0, len(codes))
	for _, c := range codes {
		out = append(out, language.Display(c))
	}
	return out
}

// isBlocklisted reports whether this (release, indexer) pair failed before.
func (s *Service) isBlocklisted(ctx context.Context, title, indexer string) bool {
	blocked, err := s.db.IsBlocklisted(ctx, title, indexer)
	if err != nil {
		return false
	}
	return blocked
}

// Skip reasons reported by AutoSearchItem for a target it did not search.
// These are the answers to "I pressed the button and nothing happened".
const (
	SkipUnmonitored = "unmonitored"
	SkipInFlight    = "downloading"
	// SkipIndexersUnavailable: nothing was seen and at least one indexer
	// could not be searched (allowance spent, retry delay, timeout).
	SkipIndexersUnavailable = "indexers_unavailable"
	// SkipComparedRecently: this season's comparison completed with the
	// same want set too recently to repeat, so nothing was queued.
	SkipComparedRecently = "compared_recently"
)

// AutoSearchTarget is what happened to one wantable in an auto search.
type AutoSearchTarget struct {
	WantableID string `json:"wantableId"`
	Label      string `json:"label"`             // "Blade Runner (1982)", "Show season 2"
	Skipped    string `json:"skipped,omitempty"` // set = not searched, and why
	Seen       int    `json:"seen"`              // releases the indexers returned
	Matched    int    `json:"matched"`           // releases that were for this
	Accepted   int    `json:"accepted"`          // of those, ones the profile takes
	Grabbed    string `json:"grabbed,omitempty"` // release title, if one was grabbed
	Error      string `json:"error,omitempty"`
	// Incomplete lists indexers that could not be fully searched, and why.
	// Seen 0 with this set means "nobody was asked", not "nothing exists".
	Incomplete []string `json:"incomplete,omitempty"`
	// Search is the season comparison this target was queued into, and
	// AlreadyOpen says it was open before this press (the press joined it).
	Search      *OpenSearch `json:"search,omitempty"`
	AlreadyOpen bool        `json:"alreadyOpen,omitempty"`
}

// AutoSearchOutcome is what an auto search actually did.
//
// This exists because the endpoint used to return 202 and nothing else. Every
// outcome — grabbed a 2160p remux, found four releases and declined all four,
// skipped the item entirely because a download row from March was still
// counted as in flight — produced the same "Searching in the background"
// banner. A button whose only feedback is identical whether it worked or not
// is a button you cannot trust, and the notInFlight bug hid behind it for as
// long as it did precisely because of that.
type AutoSearchOutcome struct {
	Targets []AutoSearchTarget `json:"targets"`
	Grabbed int                `json:"grabbed"`
}

// AutoSearchItem searches for everything one item still wants and grabs
// the best accepted release per wantable — Sonarr's "search on add" /
// "automatic search" semantics: no candidate list, the decision engine
// picks. Completed, fully wanted seasons try packs first; individual aired
// episodes follow when no pack was grabbed.
func (s *Service) AutoSearchItem(ctx context.Context, itemID int64) (AutoSearchOutcome, error) {
	var out AutoSearchOutcome
	item, err := s.db.GetMediaItemFull(ctx, itemID)
	if err != nil {
		return out, err
	}
	if item.Kind == domain.KindSeries {
		return s.enqueueItemSeasons(ctx, item)
	}

	enabled, err := s.enabledIndexers(ctx)
	if err != nil {
		return out, err
	}
	if len(enabled) == 0 {
		s.log.Info("auto search: no enabled indexers yet", "item", item.Title)
		return out, ErrNoIndexers
	}

	var targets []domain.Wantable
	addTargets := func(cp *domain.MediaCopy) error {
		if item.Kind != domain.KindSeries {
			w, err := s.targetCopy(ctx, item, 0, 0, cp)
			if err != nil {
				return err
			}
			targets = append(targets, w)
			return nil
		}
		return nil
	}
	if err := addTargets(nil); err != nil {
		return out, err
	}
	for i := range item.Copies {
		if item.Copies[i].Monitored {
			if err := addTargets(&item.Copies[i]); err != nil {
				return out, err
			}
		}
	}

	// Report on every target, including the ones that are not going to be
	// searched. A skipped target is the single most useful thing this can
	// say, and it is the one thing the old fire-and-forget version could not.
	out.Targets = make([]AutoSearchTarget, 0, len(targets))
	for _, w := range targets {
		t := AutoSearchTarget{WantableID: string(w.ID()), Label: describeTarget(w)}
		switch {
		case !w.Monitored():
			t.Skipped = SkipUnmonitored
			s.recordSearch(ctx, w, searchTrigger(ctx), searchTally{Skipped: t.Skipped}, nil)
		case len(s.notInFlight(ctx, []domain.Wantable{w})) == 0:
			t.Skipped = SkipInFlight
			s.recordSearch(ctx, w, searchTrigger(ctx), searchTally{Skipped: t.Skipped}, nil)
		default:
			var allowed candidatePredicate
			if _, episode := w.(domain.EpisodeWantable); episode {
				allowed = exactWantedCandidate
			}
			tally, err := s.searchAndGrabBestScoped(ctx, w, enabled, allowed, nil)
			t.Seen, t.Matched, t.Accepted = tally.Seen, tally.Matched, tally.Accepted
			t.Grabbed = tally.Grabbed
			t.Incomplete = tally.Incomplete
			if err != nil {
				t.Error = err.Error()
				s.log.Warn("auto search: failed", "wantable", w.ID(), "err", err)
			}
			if t.Grabbed != "" {
				out.Grabbed++
			}
		}
		out.Targets = append(out.Targets, t)
	}
	s.log.Info("auto search: done", "item", item.Title,
		"targets", len(out.Targets), "grabbed", out.Grabbed)
	s.InvalidateWanted()
	return out, nil
}
