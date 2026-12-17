package acquisition

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/infra/sqlite"
)

// wantedIndex caches "everything the system still wants": monitored
// wantables that are missing or below their profile cutoff (blueprint §5.1).
// It is invalidated by library/import events and rebuilt lazily.
type wantedIndex struct {
	mu    sync.Mutex
	items []domain.Wantable
	fresh bool
	day   string
}

// InvalidateWanted marks the index stale; the next Wanted() rebuilds it.
// Wired to library events in cmd/monarr (adds, imports, scans).
func (s *Service) InvalidateWanted() {
	s.wanted.mu.Lock()
	s.wanted.fresh = false
	s.wanted.mu.Unlock()
}

// Wanted returns the current wanted list, rebuilding it if stale.
func (s *Service) Wanted(ctx context.Context) ([]domain.Wantable, error) {
	s.wanted.mu.Lock()
	defer s.wanted.mu.Unlock()
	today := time.Now().UTC().Format(time.DateOnly)
	if s.wanted.fresh && s.wanted.day == today {
		return s.wanted.items, nil
	}
	items, err := s.buildWanted(ctx)
	if err != nil {
		return nil, err
	}
	s.wanted.items, s.wanted.fresh, s.wanted.day = items, true, today
	return items, nil
}

// buildWanted walks the library and collects monitored wantables that are
// missing or upgradable. Series contribute per-episode wantables (season packs
// are a search strategy, not a wanted unit). A title or profile removed
// while the walk runs is skipped; any other read failure fails the walk, so
// Wanted never caches a list that silently lost titles for the rest of the
// day.
func (s *Service) buildWanted(ctx context.Context) ([]domain.Wantable, error) {
	summaries, err := s.db.ListMediaItems(ctx, "")
	if err != nil {
		return nil, err
	}
	var out []domain.Wantable
	for _, sum := range summaries {
		if !sum.Monitored {
			continue
		}
		item, err := s.db.GetMediaItemFull(ctx, sum.ID)
		if errors.Is(err, sqlite.ErrNotFound) {
			continue // removed since the list was read
		}
		if err != nil {
			return nil, err
		}
		profile, err := s.db.GetProfile(ctx, item.QualityProfileID)
		if errors.Is(err, sqlite.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if item.Kind == domain.KindMovie && item.Offloaded() {
			continue // Offload (ADR 0028): the movie and every copy are not wanted
		}
		switch item.Kind {
		case domain.KindMovie, domain.KindBook:
			w, err := s.target(ctx, item, 0, 0)
			if errors.Is(err, sqlite.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if wants(profile, w) {
				out = append(out, w)
			}
		case domain.KindSeries:
			epStates, err := s.wantedEpisodeStates(ctx, item, 0)
			if err != nil {
				return nil, err
			}
			binge, err := s.bingeAcquiring(ctx, item)
			if err != nil {
				return nil, err
			}
			out = append(out, s.wantedEpisodes(item, profile, epStates, nil, binge)...)
		}

		// Additional targets: a video copy or the other book edition wants its
		// own file set at its own profile.
		for i := range item.Copies {
			cp := item.Copies[i]
			if !cp.Monitored {
				continue
			}
			copyProfile, err := s.db.GetProfile(ctx, cp.QualityProfileID)
			if errors.Is(err, sqlite.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, err
			}
			switch item.Kind {
			case domain.KindMovie, domain.KindBook:
				w, err := s.targetCopy(ctx, item, 0, 0, &cp)
				if errors.Is(err, sqlite.ErrNotFound) {
					continue
				}
				if err != nil {
					return nil, err
				}
				if wants(copyProfile, w) {
					out = append(out, w)
				}
			case domain.KindSeries:
				epStates, err := s.episodeStates(ctx, item, cp.ID)
				if err != nil {
					return nil, err
				}
				out = append(out, s.wantedEpisodes(item, copyProfile, epStates, &cp, nil)...)
			}
		}
	}
	return out, nil
}

// wants is THE line this whole phase exists to change (ADR 0013 §5).
//
// Three states, three answers:
//
//   - Nothing on disk: wanted. This is what "missing" means, and it still
//     hunts exactly as before.
//   - Files on disk whose quality could not be determined: NOT wanted. The
//     files are right there. Hunting a replacement for something we simply
//     failed to measure is how a 17 GB library file got a duplicate grabbed
//     on top of it and the original left behind with no story.
//   - Files with a known quality: wanted only while upgrades are on and the
//     profile is not satisfied — where "met" carries the don't-churn rule,
//     so an unverified SOURCE at the target resolution counts as done, and
//     where satisfied means the language requirement too (ADR 0022): a file
//     measured to carry none of the required languages keeps the item
//     wanted at any quality.
func wants(profile quality.Profile, w domain.Wantable) bool {
	current, known := w.CurrentQuality()
	if !known {
		return !w.OnDisk()
	}
	return profile.UpgradesAllowed && !profile.Satisfied(current, w.SourceVerified(), w.AudioLanguages(), w.CurrentHDR())
}

// wantedEpisodes builds the episode wantables for one copy of a series (cp nil
// = the primary). binge is the episodes a binge-mode show's open plan is
// acquiring: such a show wants exactly those, for its primary only, whatever
// its checkboxes say (ADR 0033 §8).
func (s *Service) wantedEpisodes(item domain.MediaItem, profile quality.Profile,
	states map[int64]episodeState, cp *domain.MediaCopy, binge map[int64]bool) []domain.Wantable {
	profileID := item.QualityProfileID
	var copyID int64
	copyName := ""
	if cp != nil {
		profileID, copyID, copyName = cp.QualityProfileID, cp.ID, copyLabel(*cp)
	}
	today := time.Now().UTC().Format(time.DateOnly)
	var out []domain.Wantable
	bingeMode := item.BingeMode()
	for _, season := range item.Seasons {
		if !bingeMode && (!season.Monitored || season.FullyOffloaded()) {
			continue
		}
		for _, e := range season.Episodes {
			selected := e.Monitored
			if bingeMode {
				selected = cp == nil && binge[e.ID]
			}
			if !selected || e.Offloaded() || e.AirDate == "" || e.AirDate > today {
				continue
			}
			ep := states[e.ID].onEpisode(domain.EpisodeWantable{
				Item: item.ID, EpisodeID: e.ID, Profile: profileID,
				Mon: true, Title: item.Title, Year: item.Year,
				Identity: mediaIdentity(item),
				Season:   e.SeasonNumber, Episode: e.EpisodeNumber,
				Absolute: e.AbsoluteNum, Copy: copyID, CopyName: copyName,
			})
			if wants(profile, ep) {
				out = append(out, ep)
			}
		}
	}
	return out
}

// notInFlight filters out wantables that already have an active download —
// including episodes covered by an in-flight season pack.
//
// "Active" means work that is actually still moving: grabbed, downloading,
// downloaded, awaiting import, importing. It deliberately does NOT include
// terminal rows.
//
// This used to read every row that was not 'imported', which is every row
// that ever failed — and a download row stays 'failed' forever, because
// nothing ever transitions it out and only the user deleting it from the
// queue removes it. Three separate paths park a row there: handleFailure (the
// client reported the download broke), handleRemoved (the user deleted the
// job in their client), and the import handoff. So one failure of any kind
// made its wantable invisible to *every* search path — Auto Search, the RSS
// sync, and the backlog pass — permanently, and silently. handleRemoved's own
// contract ("the want stays wanted... the next deliberate search still finds
// it") was not true.
//
// Suppressing on terminal rows was also redundant: a release that failed is
// blocklisted, which is the mechanism that stops us re-grabbing the same bad
// copy. Suppressing the whole wantable stopped us grabbing a DIFFERENT one,
// which is exactly what should happen next.
func (s *Service) notInFlight(ctx context.Context, wanted []domain.Wantable) []domain.Wantable {
	active, err := s.db.ListDownloadReservations(ctx)
	if err != nil {
		return wanted
	}
	inFlight := map[string]bool{}
	// A failed download's replacement grab that has not run yet owns its
	// wantables: the wanted pass must not grab them a second time. The grab
	// worker's own search excludes its row's grab.
	if pending, err := s.db.PendingReplacementWantablesExcept(ctx, replacementGrabOwner(ctx)); err == nil {
		for id := range pending {
			inFlight[id] = true
		}
	}
	for _, dl := range active {
		if dl.State == "failed" && dl.CleanupPending {
			continue
		}
		for _, id := range dl.WantableIDs {
			inFlight[id] = true
		}
	}
	var out []domain.Wantable
	for _, w := range wanted {
		id := string(w.ID())
		if inFlight[id] {
			continue
		}
		if ep, ok := w.(domain.EpisodeWantable); ok {
			// A season pack in flight FOR THE SAME COPY covers this episode.
			packID := fmt.Sprintf("season:%d:%d", ep.Item, ep.Season)
			if ep.Copy != 0 {
				packID = fmt.Sprintf("%s:c%d", packID, ep.Copy)
			}
			reserved := false
			for _, dl := range active {
				if dl.MediaItemID == ep.Item && dl.CopyID == ep.Copy && (dl.State != "failed" || !dl.CleanupPending) && slices.Contains(dl.ReservedEpisodes, ep.EpisodeID) {
					reserved = true
				}
			}
			if inFlight[packID] || reserved {
				continue
			}
		}
		out = append(out, w)
	}
	return out
}

// wantableGrabTarget maps a wantable to the grab request coordinates.
func wantableGrabTarget(w domain.Wantable) (season, episode int) {
	switch t := w.(type) {
	case domain.EpisodeWantable:
		return t.Season, t.Episode
	case domain.SeasonWantable:
		return t.Season, 0
	}
	return -1, 0
}
