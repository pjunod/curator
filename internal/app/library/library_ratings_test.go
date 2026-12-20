package library

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/infra/bus"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/infra/sqlite/sqlitetest"
	"github.com/pjunod/monarr/internal/ports"
)

// fakeRatings hands back canned OMDb-style extras.
type fakeRatings struct{ calls int }

func (f *fakeRatings) Ratings(ctx context.Context, imdbID string) ([]domain.Rating, error) {
	f.calls++
	if imdbID != "tt0137523" {
		return nil, nil
	}
	return []domain.Rating{
		{Source: "imdb", Value: 8.8, Votes: 2412725, Scale: 10},
		{Source: "rt", Value: 79, Scale: 100},
	}, nil
}

func TestAddEnrichesRatingsFromProvider(t *testing.T) {
	db, err := sqlite.Open(sqlitetest.Dir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	b := bus.New(nil)
	t.Cleanup(b.Close)

	prov := &mutableProvider{movie: domain.MediaItem{
		Kind: domain.KindMovie, Title: "Fight Club", SortTitle: "fight club",
		Year: 1999, IDs: domain.ExternalIDs{TMDB: 550, IMDB: "tt0137523"},
		Rating: 8.4, RatingVotes: 26280,
		Ratings: []domain.Rating{{Source: "tmdb", Value: 8.4, Votes: 26280, Scale: 10}},
	}}
	fr := &fakeRatings{}
	svc := New(db, prov, b, nil).WithRatings(fr)

	item, err := svc.Add(ctx, AddRequest{Kind: domain.KindMovie, TMDBID: 550, Monitored: true})
	if err != nil {
		t.Fatal(err)
	}
	bySource := map[string]domain.Rating{}
	for _, r := range item.Ratings {
		bySource[r.Source] = r
	}
	if len(item.Ratings) != 3 {
		t.Fatalf("ratings = %+v", item.Ratings)
	}
	if bySource["tmdb"].Value != 8.4 || bySource["imdb"].Value != 8.8 || bySource["rt"].Value != 79 {
		t.Errorf("merged wrong: %+v", item.Ratings)
	}
	if bySource["rt"].Scale != 100 {
		t.Errorf("rt scale = %d", bySource["rt"].Scale)
	}

	// Refresh re-enriches and stays deduped.
	got, err := svc.RefreshItem(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Ratings) != 3 {
		t.Errorf("after refresh: %+v", got.Ratings)
	}
	if fr.calls != 2 {
		t.Errorf("provider calls = %d", fr.calls)
	}
}

// A provider with no key must never fail an add.
type unconfiguredRatings struct{}

func (unconfiguredRatings) Ratings(ctx context.Context, imdbID string) ([]domain.Rating, error) {
	return nil, ports.ErrProviderNotConfigured
}

func TestAddToleratesUnconfiguredRatingsProvider(t *testing.T) {
	svc, _, _ := newService(t)
	svc.WithRatings(unconfiguredRatings{})
	if _, err := svc.Add(context.Background(), AddRequest{Kind: domain.KindMovie, TMDBID: 550, Monitored: true}); err != nil {
		t.Fatalf("add should succeed without a ratings key: %v", err)
	}
}

// switchableRatings answers like fakeRatings, or fails when broken is set.
type switchableRatings struct {
	fakeRatings
	broken bool
	empty  bool
	quota  bool
}

func (f *switchableRatings) Ratings(ctx context.Context, imdbID string) ([]domain.Rating, error) {
	if f.broken {
		f.calls++
		return nil, errors.New("omdb: 503")
	}
	if f.quota {
		f.calls++
		return nil, fmt.Errorf("omdb: limit: %w", ports.ErrProviderQuotaExhausted)
	}
	if f.empty {
		f.calls++
		return nil, nil
	}
	return f.fakeRatings.Ratings(ctx, imdbID)
}

func ratingsBySource(rs []domain.Rating) map[string]domain.Rating {
	out := map[string]domain.Rating{}
	for _, r := range rs {
		out[r.Source] = r
	}
	return out
}

// newRatingsService adds Fight Club with OMDb extras, on a clock the test
// moves. The add itself is one provider call.
// moviesByID answers GetMovie per TMDB id, falling back to movie.
type moviesByID struct {
	mutableProvider
	byID map[int64]domain.MediaItem
}

func (p *moviesByID) GetMovie(ctx context.Context, id int64) (domain.MediaItem, error) {
	if m, ok := p.byID[id]; ok {
		return m, nil
	}
	return p.movie, nil
}

func newRatingsService(t *testing.T) (*Service, *moviesByID, *switchableRatings, *time.Time, domain.MediaItem) {
	t.Helper()
	db, err := sqlite.Open(sqlitetest.Dir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	b := bus.New(nil)
	t.Cleanup(b.Close)
	prov := &moviesByID{mutableProvider: mutableProvider{movie: domain.MediaItem{
		Kind: domain.KindMovie, Title: "Fight Club", SortTitle: "fight club",
		Year: 1999, IDs: domain.ExternalIDs{TMDB: 550, IMDB: "tt0137523"},
		Rating: 8.4, RatingVotes: 26280,
		Ratings: []domain.Rating{{Source: "tmdb", Value: 8.4, Votes: 26280, Scale: 10}},
	}}, byID: map[int64]domain.MediaItem{}}
	fr := &switchableRatings{}
	svc := New(db, prov, b, nil).WithRatings(fr)
	clock := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return clock }
	item, err := svc.Add(ctx, AddRequest{Kind: domain.KindMovie, TMDBID: 550, Monitored: true})
	if err != nil {
		t.Fatal(err)
	}
	if item.RatingsFetchedAt != clock.UnixMilli() {
		t.Fatalf("add stamped ratings_fetched_at %d, want %d", item.RatingsFetchedAt, clock.UnixMilli())
	}
	return svc, prov, fr, &clock, item
}

func TestScheduledRefreshSkipsFreshRatings(t *testing.T) {
	svc, prov, fr, clock, item := newRatingsService(t)
	ctx := context.Background()
	addedAt := clock.UnixMilli()

	// Half a day later: the scheduled pass must not ask OMDb, and must
	// keep the stored IMDb/RT ratings alongside the refreshed TMDB one.
	*clock = clock.Add(12 * time.Hour)
	prov.movie.Ratings = []domain.Rating{{Source: "tmdb", Value: 8.5, Votes: 26300, Scale: 10}}
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	if fr.calls != 1 {
		t.Fatalf("provider calls = %d, want 1 (the add only)", fr.calls)
	}
	got, err := svc.Get(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	by := ratingsBySource(got.Ratings)
	if len(got.Ratings) != 3 || by["tmdb"].Value != 8.5 || by["imdb"].Value != 8.8 || by["rt"].Value != 79 {
		t.Fatalf("ratings after skipped fetch = %+v", got.Ratings)
	}
	if got.RatingsFetchedAt != addedAt {
		t.Fatalf("ratings_fetched_at moved to %d without a fetch", got.RatingsFetchedAt)
	}

	// Past the window, the scheduled pass fetches again and restamps.
	*clock = time.UnixMilli(addedAt).Add(ratingsMaxAge + time.Minute)
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	if fr.calls != 2 {
		t.Fatalf("provider calls = %d, want 2 after the window", fr.calls)
	}
	got, _ = svc.Get(ctx, item.ID)
	if got.RatingsFetchedAt != clock.UnixMilli() || len(got.Ratings) != 3 {
		t.Fatalf("after due fetch: at=%d ratings=%+v", got.RatingsFetchedAt, got.Ratings)
	}
}

func TestExplicitRefreshAlwaysFetchesRatings(t *testing.T) {
	svc, _, fr, clock, item := newRatingsService(t)
	*clock = clock.Add(time.Hour)
	got, err := svc.RefreshItem(context.Background(), item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if fr.calls != 2 || got.RatingsFetchedAt != clock.UnixMilli() {
		t.Fatalf("explicit refresh: calls=%d at=%d", fr.calls, got.RatingsFetchedAt)
	}
}

// A failed OMDb call used to write the item back with only the metadata
// provider's ratings, erasing IMDb/RT/Metacritic until the next success.
func TestRatingsProviderFailureKeepsStoredRatings(t *testing.T) {
	svc, _, fr, clock, item := newRatingsService(t)
	addedAt := clock.UnixMilli()
	fr.broken = true
	*clock = clock.Add(ratingsMaxAge + time.Hour)
	for _, refresh := range []func() error{
		func() error { return svc.RefreshAll(context.Background()) },
		func() error { _, err := svc.RefreshItem(context.Background(), item.ID); return err },
	} {
		before := fr.calls
		if err := refresh(); err != nil {
			t.Fatal(err)
		}
		if fr.calls != before+1 {
			t.Fatalf("a due item must ask the provider: calls %d -> %d", before, fr.calls)
		}
		got, _ := svc.Get(context.Background(), item.ID)
		by := ratingsBySource(got.Ratings)
		if by["imdb"].Value != 8.8 || by["rt"].Value != 79 {
			t.Fatalf("failure erased stored ratings: %+v", got.Ratings)
		}
		// Still due: a failure is not a fetch.
		if got.RatingsFetchedAt != addedAt {
			t.Fatalf("failure restamped ratings_fetched_at: %d", got.RatingsFetchedAt)
		}
	}
}

// Ratings belong to an IMDb id. Refresh never changes an item's IMDb id
// (identity refuses it); a match correction does, and the stored ratings
// are then another work's: they must go, and the new work is due at once.
func TestMatchCorrectionDropsRatingsOfThePreviousWork(t *testing.T) {
	svc, prov, fr, clock, item := newRatingsService(t)
	ctx := context.Background()
	*clock = clock.Add(time.Hour)
	prov.movie.IDs = domain.ExternalIDs{TMDB: 551, IMDB: "tt9999999"}
	prov.movie.Title, prov.movie.SortTitle = "Fight Club II", "fight club ii"
	got, err := svc.CorrectMovieMatch(ctx, item.ID, 550, 551)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Ratings) != 1 || got.Ratings[0].Source != "tmdb" || got.RatingsFetchedAt != 0 {
		t.Fatalf("ratings of the old work survived: at=%d %+v", got.RatingsFetchedAt, got.Ratings)
	}
	// And the scheduled pass fetches for it, though the old stamp was fresh.
	before := fr.calls
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	if fr.calls != before+1 {
		t.Fatalf("new work not fetched: calls %d -> %d", before, fr.calls)
	}
}

func TestRatingsDueWindow(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if !ratingsDue(domain.MediaItem{ID: 1}, now) {
		t.Error("never fetched must be due")
	}
	future := domain.MediaItem{ID: 1, RatingsFetchedAt: now.Add(48 * time.Hour).UnixMilli()}
	if !ratingsDue(future, now) {
		t.Error("a stamp from the future must be due")
	}
	windows := map[time.Duration]bool{}
	for id := int64(1); id <= 500; id++ {
		fresh := domain.MediaItem{ID: id, RatingsFetchedAt: now.Add(-(ratingsMaxAge - ratingsSpread - time.Minute)).UnixMilli()}
		if ratingsDue(fresh, now) {
			t.Fatalf("item %d due before the shortest window", id)
		}
		stale := domain.MediaItem{ID: id, RatingsFetchedAt: now.Add(-ratingsMaxAge).UnixMilli()}
		if !ratingsDue(stale, now) {
			t.Fatalf("item %d not due at the longest window", id)
		}
		// Bucket each item's due hour to check the spread is real.
		for h := time.Duration(0); h <= 24; h++ {
			at := domain.MediaItem{ID: id, RatingsFetchedAt: now.Add(-(ratingsMaxAge - ratingsSpread + h*time.Hour)).UnixMilli()}
			if ratingsDue(at, now) {
				windows[h] = true
				break
			}
		}
	}
	if len(windows) < 20 {
		t.Errorf("items come due in only %d distinct hours of the day-long spread", len(windows))
	}
}

// An empty answer for a work we hold ratings for keeps them and leaves the
// item due; an empty answer for a work with none is stamped, so a title
// OMDb does not know is not asked about every run.
func TestEmptyRatingsAnswerNeverErasesStoredOnes(t *testing.T) {
	svc, prov, fr, clock, item := newRatingsService(t)
	ctx := context.Background()
	addedAt := clock.UnixMilli()
	fr.empty = true
	*clock = clock.Add(ratingsMaxAge + time.Hour)
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.Get(ctx, item.ID)
	by := ratingsBySource(got.Ratings)
	if by["imdb"].Value != 8.8 || by["rt"].Value != 79 || got.RatingsFetchedAt != addedAt {
		t.Fatalf("empty answer: at=%d ratings=%+v", got.RatingsFetchedAt, got.Ratings)
	}

	// A different work with no external ratings at all.
	prov.movie = domain.MediaItem{
		Kind: domain.KindMovie, Title: "Obscure", SortTitle: "obscure",
		Year: 2001, IDs: domain.ExternalIDs{TMDB: 777, IMDB: "tt7777777"},
		Ratings: []domain.Rating{{Source: "tmdb", Value: 6, Votes: 3, Scale: 10}},
	}
	other, err := svc.Add(ctx, AddRequest{Kind: domain.KindMovie, TMDBID: 777, Monitored: true})
	if err != nil {
		t.Fatal(err)
	}
	if other.RatingsFetchedAt != clock.UnixMilli() {
		t.Fatalf("a confirmed-empty answer should be stamped: %d", other.RatingsFetchedAt)
	}
}

// Once the provider reports its quota spent, the rest of the scheduled
// pass does not ask it again; stored ratings stay and items stay due.
func TestRefreshAllStopsAskingAfterQuotaExhausted(t *testing.T) {
	svc, prov, fr, clock, first := newRatingsService(t)
	ctx := context.Background()
	prov.byID[550] = prov.movie
	second := prov.movie
	second.IDs = domain.ExternalIDs{TMDB: 551, IMDB: "tt0137524"}
	second.Title, second.SortTitle = "Second", "second"
	prov.byID[551] = second
	if _, err := svc.Add(ctx, AddRequest{Kind: domain.KindMovie, TMDBID: 551, Monitored: true}); err != nil {
		t.Fatal(err)
	}
	stamp := clock.UnixMilli()
	fr.quota = true
	before := fr.calls
	*clock = clock.Add(ratingsMaxAge + time.Hour)
	if err := svc.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	if fr.calls != before+1 {
		t.Fatalf("provider asked %d times after its quota was spent, want 1", fr.calls-before)
	}
	got, _ := svc.Get(ctx, first.ID)
	if by := ratingsBySource(got.Ratings); by["imdb"].Value != 8.8 || got.RatingsFetchedAt != stamp {
		t.Fatalf("stored ratings not kept: at=%d %+v", got.RatingsFetchedAt, got.Ratings)
	}
	// A later explicit refresh asks again (the client's breaker decides).
	if _, err := svc.RefreshItem(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if fr.calls != before+2 {
		t.Fatalf("explicit refresh after the pass: calls=%d", fr.calls-before)
	}
}
