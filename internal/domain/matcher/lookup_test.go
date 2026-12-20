package matcher

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/parser"
)

// The lookup tables only narrow which works Evaluate examines; every rule is
// unchanged. These references are the pre-lookup implementations, which
// examined every work, kept verbatim so the narrowed path can be compared
// against them on libraries built to collide.

func referenceTitleHits(works map[int64]IndexedWork, kind domain.MediaKind, literal string, variants []TitleVariant, parsed parser.Parsed) []titleHit {
	best := map[int64]titleHit{}
	add := func(hit titleHit) {
		old, exists := best[hit.itemID]
		if !exists || hit.tier < old.tier {
			best[hit.itemID] = hit
		}
	}
	for itemID, work := range works {
		if work.Kind != kind || !yearCompatible(kind, parsed, work.Identity.Year) {
			continue
		}
		if key := NormalizeTitle(work.Identity.Title); key != "" && key == literal {
			add(titleHit{itemID: itemID, tier: 1, title: work.Identity.Title, method: "title"})
		}
		for _, alias := range work.Identity.Aliases {
			if alias.Scope != "work" {
				continue
			}
			key := NormalizeTitle(alias.Title)
			if key == "" || key != literal {
				continue
			}
			tier := 3
			if alias.Source == "manual" || alias.Role == "manual" {
				tier = 2
			}
			add(titleHit{itemID: itemID, tier: tier, title: alias.Title, method: "alias"})
		}
		for _, variant := range variants {
			if variant.Rule == "literal" || variant.Country == "" || variant.Conflict {
				continue
			}
			base := NormalizeTitle(variant.Base)
			if base == "" || NormalizeTitle(work.Identity.Title) != base {
				continue
			}
			if qualifierSupported(work.Identity, variant.Country, base) {
				add(titleHit{itemID: itemID, tier: 4, title: work.Identity.Title,
					method: "country", country: variant.Country})
			}
		}
	}
	hits := make([]titleHit, 0, len(best))
	for _, hit := range best {
		hits = append(hits, hit)
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].tier == hits[j].tier {
			return hits[i].itemID < hits[j].itemID
		}
		return hits[i].tier < hits[j].tier
	})
	return hits
}

func referenceReleaseIDs(works map[int64]IndexedWork, kind domain.MediaKind, ids domain.ExternalIDs) ([]int64, *domain.ExternalRef, string) {
	selected := map[int64]bool{}
	var matched *domain.ExternalRef
	for _, candidate := range []domain.ExternalRef{
		{Provider: "tvdb", Value: intString(ids.TVDB)},
		{Provider: "imdb", Value: strings.ToLower(ids.IMDB)},
		{Provider: "tmdb", Value: intString(ids.TMDB)},
	} {
		if candidate.Value == "" {
			continue
		}
		var found []int64
		for itemID, work := range works {
			if work.Kind == kind && externalValue(work.Identity.IDs, candidate.Provider) == candidate.Value {
				found = append(found, itemID)
			}
		}
		if len(found) > 1 {
			return nil, nil, fmt.Sprintf("%s ID identifies multiple library items", strings.ToUpper(candidate.Provider))
		}
		if len(found) == 1 {
			selected[found[0]] = true
			copy := candidate
			matched = &copy
		}
	}
	if len(selected) > 1 {
		return nil, nil, "Release IDs identify different library items"
	}
	items := make([]int64, 0, len(selected))
	for itemID := range selected {
		items = append(items, itemID)
	}
	return items, matched, ""
}

var (
	lookupTitles    = []string{"Have I Got News for You", "The Office", "Shameless", "Heat", "Cunk on Earth", "Ghosts", "Gomorra", "Quem Ama Cuida"}
	lookupCountries = []string{"US", "UK", "GB", "AU", "BR", "IT"}
)

// randomLibrary builds works that share titles, aliases, years and IDs so
// ties, aliases, country qualifiers and ID conflicts all occur.
func randomLibrary(r *rand.Rand, now time.Time) []domain.MediaItem {
	n := 2 + r.IntN(12)
	items := make([]domain.MediaItem, 0, n)
	pick := func(list []string) string { return list[r.IntN(len(list))] }
	for i := 0; i < n; i++ {
		kind := domain.KindSeries
		if r.IntN(3) == 0 {
			kind = domain.KindMovie
		}
		title := pick(lookupTitles)
		item := domain.MediaItem{
			ID: int64(i + 1), Kind: kind, Title: title, Year: []int{0, 1995, 2005, 2006, 2024}[r.IntN(5)],
			IDs: domain.ExternalIDs{TVDB: int64(r.IntN(4)), TMDB: int64(r.IntN(4))},
		}
		if r.IntN(3) == 0 {
			item.IDs.IMDB = fmt.Sprintf("TT%07d", r.IntN(3))
		}
		for a := r.IntN(4); a > 0; a-- {
			alias := domain.TitleAlias{Source: pick([]string{"tvmaze", "manual", "tmdb"}),
				Scope: pick([]string{"work", "work", "season"}), Role: pick([]string{"alternate", "manual"})}
			switch r.IntN(3) {
			case 0:
				alias.Title = title + " " + pick(lookupCountries)
			case 1:
				alias.Title = title + " (" + pick(lookupCountries) + ")"
			default:
				alias.Title = pick(lookupTitles)
			}
			item.Aliases = append(item.Aliases, alias)
		}
		if r.IntN(2) == 0 {
			item.Countries = []domain.CountryEvidence{{Code: pick(lookupCountries), Basis: pick([]string{"origin", "network", "manual", "title_qualifier"})}}
		}
		item.IdentitySources = []domain.IdentitySourceStatus{{Source: "tvmaze", FetchedAt: now.Add(-time.Duration(r.IntN(240)) * time.Hour)}}
		items = append(items, item)
	}
	return items
}

func randomRelease(r *rand.Rand) (string, domain.ExternalIDs) {
	title := strings.ReplaceAll(lookupTitles[r.IntN(len(lookupTitles))], " ", ".")
	switch r.IntN(4) {
	case 0:
		title += "." + lookupCountries[r.IntN(len(lookupCountries))]
	case 1:
		title += ".(" + lookupCountries[r.IntN(len(lookupCountries))] + ")"
	case 2:
		title += "." + []string{"1995", "2005", "2024"}[r.IntN(3)]
	}
	if r.IntN(2) == 0 {
		title += fmt.Sprintf(".S%02dE%02d.1080p.WEB-DL", 1+r.IntN(3), 1+r.IntN(5))
	} else {
		title += ".1080p.BluRay.x264"
	}
	var ids domain.ExternalIDs
	if r.IntN(3) == 0 {
		ids.TVDB = int64(r.IntN(4))
	}
	if r.IntN(4) == 0 {
		ids.TMDB = int64(r.IntN(4))
	}
	if r.IntN(5) == 0 {
		ids.IMDB = fmt.Sprintf("tt%07d", r.IntN(3))
	}
	return title, ids
}

func TestLookupMatchesFullScan(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	r := rand.New(rand.NewPCG(20261220, 1))
	compared := 0
	for round := 0; round < 3000; round++ {
		items := randomLibrary(r, now)
		index := NewIdentityIndex(items, now)
		works := index.Works
		// Half the rounds evaluate a target the snapshot does not hold.
		var extra *IndexedWork
		if r.IntN(2) == 0 {
			extra = &IndexedWork{ItemID: 999, Kind: domain.KindSeries,
				Identity: domain.MediaIdentity{Title: lookupTitles[r.IntN(len(lookupTitles))], Year: 2024,
					IDs: domain.ExternalIDs{TVDB: int64(r.IntN(4))}}}
			works = map[int64]IndexedWork{}
			for id, work := range index.Works {
				works[id] = work
			}
			works[extra.ItemID] = *extra
		}
		view := indexView{index: index, lookup: index.lookup, extra: extra}
		for k := 0; k < 8; k++ {
			raw, ids := randomRelease(r)
			parsed := parser.Parse(raw)
			rawTitle := parsed.RawTitle
			if rawTitle == "" {
				rawTitle = parsed.Title
			}
			variants := TitleVariants(rawTitle)
			literal := NormalizeTitle(parsed.Title)
			if literal == "" {
				literal = NormalizeTitle(rawTitle)
			}
			for _, kind := range []domain.MediaKind{domain.KindSeries, domain.KindMovie} {
				got := collectTitleHits(view, kind, literal, variants, parsed)
				want := referenceTitleHits(works, kind, literal, variants, parsed)
				if len(got) == 0 && len(want) == 0 {
					continue
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("round %d %q kind %s: hits differ\n got  %+v\n want %+v", round, raw, kind, got, want)
				}
				compared++
				gotIDs, gotRef, gotErr := resolveReleaseIDs(view, kind, ids)
				wantIDs, wantRef, wantErr := referenceReleaseIDs(works, kind, ids)
				if !reflect.DeepEqual(gotIDs, wantIDs) || !reflect.DeepEqual(gotRef, wantRef) || gotErr != wantErr {
					t.Fatalf("round %d %q kind %s ids %+v: got (%v %v %q) want (%v %v %q)",
						round, raw, kind, ids, gotIDs, gotRef, gotErr, wantIDs, wantRef, wantErr)
				}
			}
		}
	}
	if compared < 1000 {
		t.Fatalf("only %d non-empty comparisons; the generator no longer exercises matches", compared)
	}
}

// A target the snapshot does not hold must be decided exactly as if the
// snapshot held it (what the old in-place insert did for that call), end to
// end through Evaluate, including ties, ID conflicts and conventions.
func TestEvaluateMissingTargetMatchesIncludedTarget(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	r := rand.New(rand.NewPCG(20261220, 2))
	matched := 0
	for round := 0; round < 3000; round++ {
		items := randomLibrary(r, now)
		target := randomLibrary(r, now)[0]
		target.ID = 900 + int64(r.IntN(50))
		if r.IntN(3) == 0 {
			target.IDs = items[r.IntN(len(items))].IDs // collide with the library
		}
		identity := domain.MediaIdentity{Title: target.Title, Year: target.Year, IDs: target.IDs,
			Aliases: target.Aliases, Countries: target.Countries, Sources: target.IdentitySources}
		var want domain.Wantable
		if target.Kind == domain.KindMovie {
			want = domain.MovieWantable{Item: target.ID, Title: target.Title, Year: target.Year, Identity: identity}
		} else {
			want = domain.EpisodeWantable{Item: target.ID, Title: target.Title, Year: target.Year,
				Season: 1 + r.IntN(3), Episode: 1 + r.IntN(5), Identity: identity}
		}
		without := NewIdentityIndex(items, now)
		with := NewIdentityIndex(append(append([]domain.MediaItem(nil), items...), target), now)
		for k := 0; k < 6; k++ {
			raw, ids := randomRelease(r)
			evidence := ReleaseEvidence{Parsed: parser.Parse(raw), IDs: ids}
			got := Evaluate(evidence, want, without)
			expected := Evaluate(evidence, want, with)
			if !reflect.DeepEqual(got, expected) {
				t.Fatalf("round %d %q: missing target decided differently\n got  %+v\n want %+v", round, raw, got, expected)
			}
			if got.Matched {
				matched++
			}
		}
		if len(without.Works) != len(items) {
			t.Fatalf("round %d: Evaluate wrote to the snapshot", round)
		}
	}
	if matched < 100 {
		t.Fatalf("only %d matches; the generator no longer exercises successful matches", matched)
	}
}

// A target missing from the snapshot takes part in its own evaluation only.
// The snapshot is shared by concurrent evaluations, so Evaluate must never
// write to it (run with -race).
func TestEvaluateLeavesSharedSnapshotUntouched(t *testing.T) {
	now := time.Date(2026, 9, 17, 12, 0, 0, 0, time.UTC)
	items, _, _ := identityFixture(now)
	index := NewIdentityIndex(items, now)
	before := len(index.Works)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			want := domain.EpisodeWantable{Item: int64(100 + g), Title: "Shameless", Year: 2011, Season: 1, Episode: 1}
			decision := Evaluate(ReleaseEvidence{Parsed: parser.Parse("Shameless.S01E01.1080p")}, want, index)
			if !decision.Matched {
				t.Errorf("missing target must still match its own title: %+v", decision)
			}
		}(g)
	}
	wg.Wait()
	if len(index.Works) != before {
		t.Fatalf("Evaluate wrote to the shared snapshot: %d works, want %d", len(index.Works), before)
	}
}

// BenchmarkEvaluateLargeLibrary is one RSS comparison against a library the
// size of the production one that motivated the lookup (977 works with
// aliases). Before it, each call normalized every title and alias.
func BenchmarkEvaluateLargeLibrary(b *testing.B) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	items := make([]domain.MediaItem, 0, 977)
	for i := 0; i < 977; i++ {
		kind := domain.KindMovie
		if i%4 == 0 {
			kind = domain.KindSeries
		}
		title := fmt.Sprintf("Library Work Number %d", i)
		items = append(items, domain.MediaItem{ID: int64(i + 1), Kind: kind, Title: title, Year: 1990 + i%30,
			IDs: domain.ExternalIDs{TVDB: int64(1000 + i), TMDB: int64(5000 + i)},
			Aliases: []domain.TitleAlias{
				{Title: title + " Alt", Scope: "work", Source: "tmdb"},
				{Title: "Another Name " + title, Scope: "work", Source: "tvmaze"},
				{Title: title + " (US)", Scope: "work", Source: "tvmaze"},
			}})
	}
	index := NewIdentityIndex(items, now)
	want := domain.EpisodeWantable{Item: 5, Title: "Library Work Number 4", Year: 1994, Season: 1, Episode: 2,
		Identity: domain.MediaIdentity{Title: "Library Work Number 4", Year: 1994}}
	evidence := ReleaseEvidence{Parsed: parser.Parse("Unrelated.Show.Name.S01E02.1080p.WEB-DL.DDP5.1.H.264-GRP")}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		Evaluate(evidence, want, index)
	}
}
