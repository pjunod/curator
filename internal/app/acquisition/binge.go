package acquisition

import (
	"context"
	"errors"
	"fmt"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/parser"
	"github.com/pjunod/monarr/internal/infra/logging"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// Binge plan acquisition (ADR 0033 §8): the plan's target worker asks for one
// admitted episode at a time through AcquireBingeTarget, which reuses the
// matching, ranking, reservations and automatic handoff every grab uses, and
// records the plan's origin with the download so the import can set the
// file's plan id.

type bingeAdmissionKey struct{}

// packAimKey carries the episode a season pack search is for.
type packAimKey struct{}

// bingeAdmission is the origin a plan grab carries into GrabRequest, with
// the Runner priority its target wants (ADR 0033 §9).
type bingeAdmission struct {
	PlanID, TargetID int64
	Priority         int
}

// ErrNotBingeAdmitted refuses an automatic grab for a show in the binge
// monitor mode that the open plan has not admitted (or already covers).
var ErrNotBingeAdmitted = errors.New("the binge plan has not admitted this episode")

// BingeTarget is one admitted episode the target worker asks for.
type BingeTarget struct {
	ID, PlanID, MediaItemID int64
	Season, Episode         int
	// AllowPack: the target's first full exact-episode pass found nothing,
	// so a season pack may be grabbed if it fits PackBudget bytes (negative:
	// the plan has no budget, so any pack fits).
	AllowPack  bool
	PackBudget int64
	// MaxBytes caps an exact-episode release (negative: no cap): the
	// budget's room, or twice the episode's expected size when larger.
	MaxBytes int64
	// Priority is the Runner priority the grab is admitted at (ADR 0033
	// §9): 100 for an active member's next episode, else 50.
	Priority int
}

// BingeOutcome is what one search for a target found.
type BingeOutcome struct {
	DownloadID int64
	Grabbed    string
	// Covered: the episode is already on disk or in flight; nothing was
	// searched.
	Covered bool
	// Busy: an offload of the title is running; ask again later.
	Busy bool
	// Floor: the plan's store is below its free-space floor; nothing was
	// searched (ADR 0032 §2).
	Floor bool
	// FullPass: every enabled indexer answered the exact-episode search.
	// EpisodeFound: some exact-episode release was acceptable.
	FullPass     bool
	EpisodeFound bool
	// PackOverBudget: acceptable season packs exist and none fits the
	// remaining budget (waiting pack_over_budget).
	PackOverBudget bool
	Reason         string
}

// AcquireBingeTarget searches one admitted episode: exact-episode releases
// first (never a pack or a multi-episode file), then, only when allowed, a
// season pack that fits the budget. An offloaded episode is brought back the
// way Re-acquire does (its offloaded state cleared and Cinema's unconfirmed
// notifications narrowed) before it is searched. A grab carries the plan's
// origin; ErrNoIndexers and search errors are returned for the worker's
// backoff.
func (s *Service) AcquireBingeTarget(ctx context.Context, t BingeTarget) (BingeOutcome, error) {
	item, err := s.db.GetMediaItemFull(ctx, t.MediaItemID)
	if err != nil {
		return BingeOutcome{}, err
	}
	if item.Kind != domain.KindSeries {
		return BingeOutcome{}, fmt.Errorf("binge target %d: %q is not a series", t.ID, item.Title)
	}
	enabled, err := s.enabledIndexers(ctx)
	if err != nil {
		return BingeOutcome{}, err
	}
	if len(enabled) == 0 {
		return BingeOutcome{}, ErrNoIndexers
	}
	root, err := s.db.BingePlanRoot(ctx, t.PlanID)
	if err != nil {
		return BingeOutcome{}, err
	}
	if root != 0 && s.StoreBelowFloor(ctx, root) {
		return BingeOutcome{Floor: true, Reason: "the store is below its free-space floor"}, nil
	}
	w, err := s.bingeWantable(ctx, item, t)
	if err != nil {
		return BingeOutcome{}, err
	}
	release, err := s.reservations.acquire(ctx, w)
	if err != nil {
		return BingeOutcome{}, err
	}
	defer release()
	if item, err = s.bringBackForBinge(ctx, item, w); errors.Is(err, ErrOffloadBusy) {
		return BingeOutcome{Busy: true, Reason: "an offload of the title is running"}, nil
	} else if err != nil {
		return BingeOutcome{}, err
	}
	if w, err = s.bingeWantable(ctx, item, t); err != nil {
		return BingeOutcome{}, err
	}
	if w.OnDisk() || len(s.notInFlight(ctx, []domain.Wantable{w})) == 0 {
		return BingeOutcome{Covered: true}, nil
	}
	ctx = withSearchTrigger(context.WithValue(ctx, bingeAdmissionKey{}, bingeAdmission{t.PlanID, t.ID, t.Priority}), "binge")
	// The plan's own backoff, not the regrab cap, paces its retries: a
	// failed release is blocklisted, so the next pass takes another.
	proceed := func() error { return nil }
	// The reservation is per title, so it covers the season pack search
	// below too.
	tally, err := s.searchAndGrabRecorded(ctx, w, enabled, exactWantedCandidate, t.MaxBytes, proceed)
	out := BingeOutcome{DownloadID: tally.DownloadID, Grabbed: tally.Grabbed, FullPass: len(tally.Incomplete) == 0,
		EpisodeFound: tally.Accepted > 0, Reason: tally.TopRejection}
	if err != nil || out.Grabbed != "" || !t.AllowPack {
		return out, err
	}
	sw, err := s.target(ctx, item, t.Season, 0)
	if err != nil {
		return out, err
	}
	pack, ok := sw.(domain.SeasonWantable)
	if !ok {
		return out, fmt.Errorf("binge target %d: season %d is not a series season", t.ID, t.Season)
	}
	pack.Mon = true
	season := t.Season
	onlyPack := func(p parser.Parsed) bool { return p.SeasonPack && p.Season == season }
	packTally, err := s.searchAndGrabRecorded(context.WithValue(ctx, packAimKey{}, domain.Wantable(w)), pack, enabled, onlyPack, t.PackBudget, proceed)
	out.DownloadID, out.Grabbed = packTally.DownloadID, packTally.Grabbed
	out.PackOverBudget = packTally.Grabbed == "" && packTally.OverBudget > 0
	if packTally.TopRejection != "" {
		out.Reason = packTally.TopRejection
	}
	return out, err
}

// bingeWantable is the target's episode as an automatic grab sees it. The
// plan's admission is the authority, as a household target's is: the show's
// own monitoring and old file rows do not decide it.
func (s *Service) bingeWantable(ctx context.Context, item domain.MediaItem, t BingeTarget) (domain.EpisodeWantable, error) {
	w, err := s.target(ctx, item, t.Season, t.Episode)
	if err != nil {
		return domain.EpisodeWantable{}, err
	}
	ep, ok := w.(domain.EpisodeWantable)
	if !ok {
		return domain.EpisodeWantable{}, fmt.Errorf("binge target %d: not an episode", t.ID)
	}
	ep.Mon = true
	return ep, nil
}

// bringBackForBinge clears the offloaded state of a target's episode, as
// Re-acquire does (ADR 0028), so it can be grabbed and imported again. The
// plan only admits an offloaded episode it acquired itself or the owner's
// approval listed (ADR 0033 §6, §11). The caller holds the reservation.
func (s *Service) bringBackForBinge(ctx context.Context, item domain.MediaItem, w domain.EpisodeWantable) (domain.MediaItem, error) {
	sc, err := s.reacquireScope(ctx, ReacquireRequest{ItemID: item.ID, Scope: "episode", EpisodeID: w.EpisodeID})
	if err != nil {
		return item, err
	}
	if !sc.offloadedIn() {
		return item, nil
	}
	if open, err := s.reacquireOffloadConflict(ctx, sc); err != nil {
		return item, err
	} else if open {
		return item, ErrOffloadBusy
	}
	cleared, err := s.db.ClearOffloaded(ctx, item.ID, sc.clear, sc.season, sc.episode)
	if err != nil {
		return item, err
	}
	s.cancelOffloadDeliveries(ctx, sc)
	_ = s.db.AddHistory(ctx, HistoryReacquired, item.ID, "", map[string]any{"scope": "episode", "episodes": len(cleared.Episodes),
		"binge": true})
	s.InvalidateWanted()
	return s.db.GetMediaItemFull(ctx, item.ID)
}

// bingeOrigin decides the plan origin of an automatic grab. The target
// worker's grab carries its own. Any other automatic grab of a show in the
// binge monitor mode — a wanted pass, RSS — belongs to the plan target
// still waiting for a grab, and is refused when there is none, when the
// plan's store is below its free-space floor, or when the release is larger
// than the target's cap: the show wants exactly what its plan admits (ADR
// 0033 §8). A person's search (manual), a household target and a
// replacement grab carry no plan origin. A failure to read the show's mode
// never fails a grab of a show that is not in binge mode: it is logged and
// the grab goes ahead without an origin.
func (s *Service) bingeOrigin(ctx context.Context, w domain.Wantable, household bool, size int64) (bingeAdmission, error) {
	if b, ok := ctx.Value(bingeAdmissionKey{}).(bingeAdmission); ok {
		return b, nil
	}
	if household || manualSearch(ctx) || replacementGrabOwner(ctx) > 0 {
		return bingeAdmission{}, nil
	}
	switch w.(type) {
	case domain.EpisodeWantable, domain.SeasonWantable:
	default:
		return bingeAdmission{}, nil
	}
	mode, err := s.db.MediaItemMonitor(ctx, w.MediaItemID())
	if err != nil {
		s.log.Warn("binge: could not read a show's monitor mode; grabbing without a plan origin",
			"item", w.MediaItemID(), "err", logging.SafeErr(err))
		return bingeAdmission{}, nil
	}
	if mode != domain.MonitorBinge {
		return bingeAdmission{}, nil
	}
	ep, ok := w.(domain.EpisodeWantable)
	if !ok || ep.Copy != 0 {
		return bingeAdmission{}, ErrNotBingeAdmitted
	}
	g, found, err := s.db.BingeGrabTarget(ctx, ep.Item, ep.Season, ep.Episode)
	if err != nil {
		return bingeAdmission{}, err
	}
	if !found {
		return bingeAdmission{}, ErrNotBingeAdmitted
	}
	if g.RootFolderID != 0 && s.StoreBelowFloor(ctx, g.RootFolderID) {
		return bingeAdmission{}, fmt.Errorf("%w: its store is below its free-space floor", ErrNotBingeAdmitted)
	}
	if g.MaxBytes >= 0 && (size <= 0 || size > g.MaxBytes) {
		return bingeAdmission{}, fmt.Errorf("%w: the release (%d bytes) exceeds what the plan's budget allows (%d)", ErrNotBingeAdmitted, size, g.MaxBytes)
	}
	return bingeAdmission{g.PlanID, g.TargetID, g.Priority}, nil
}

// bingeAcquiring is the binge term of the Mon computation for a show: the
// episodes its open plan is acquiring. nil when the show is not in the binge
// monitor mode.
func (s *Service) bingeAcquiring(ctx context.Context, item domain.MediaItem) (map[int64]bool, error) {
	if !item.BingeMode() {
		return nil, nil
	}
	states, err := s.db.BingeEpisodes(ctx, item.ID)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]bool, len(states))
	for id, state := range states {
		if sqlite.BingeAcquiringState(state) {
			out[id] = true
		}
	}
	return out, nil
}

// CancelBingeDownloads cancels a plan's grabs not yet downloaded, as an
// owner's removal does (§7: ending a plan cancels its grabs not yet
// imported). A grab already downloaded imports as an ordinary file, and so
// does one that something else still wants (the show's own monitoring, once
// the plan's admission is gone): cancelling it would only grab it again.
// Called after the plan is ended.
func (s *Service) CancelBingeDownloads(ctx context.Context, planID int64) error {
	grabs, err := s.db.BingePlanCancellable(ctx, planID)
	if err != nil {
		return err
	}
	s.InvalidateWanted()
	wanted := map[string]bool{}
	if len(grabs) > 0 {
		ws, err := s.Wanted(ctx)
		if err != nil {
			return err
		}
		for _, w := range ws {
			switch v := w.(type) {
			case domain.EpisodeWantable:
				if v.Copy == 0 {
					wanted[fmt.Sprintf("%d:%d:%d", v.Item, v.Season, v.Episode)] = true
					wanted[fmt.Sprintf("%d:%d:0", v.Item, v.Season)] = true
				}
			case domain.SeasonWantable:
				if domain.WantableCopy(v) == 0 {
					wanted[fmt.Sprintf("%d:%d:0", v.MediaItemID(), v.Season)] = true
				}
			}
		}
	}
	var errs []error
	for _, g := range grabs {
		if wanted[fmt.Sprintf("%d:%d:%d", g.MediaItemID, g.Season, g.Episode)] {
			continue
		}
		if err := s.RemoveDownload(ctx, g.ID, true); err != nil {
			errs = append(errs, fmt.Errorf("download %d: %w", g.ID, err))
		}
	}
	s.InvalidateWanted()
	return errors.Join(errs...)
}

// StoreBelowFloor reports whether a library root's store is below its
// free-space floor (ADR 0032 §2): every plan on it stops admitting.
func (s *Service) StoreBelowFloor(ctx context.Context, rootID int64) bool {
	for _, st := range s.StoreMap(ctx) {
		if st.RootID == rootID {
			return st.BelowFloor()
		}
	}
	return false
}
