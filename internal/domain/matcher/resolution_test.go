package matcher

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/parser"
)

// referenceEvaluate is Evaluate as it was before a release was resolved
// apart from its targets: everything worked out again for one target, over
// every work in the library. Resolution must decide exactly the same.
func referenceEvaluate(e ReleaseEvidence, want domain.Wantable, index IdentityIndex) MatchDecision {
	target := identityOf(want)
	if target.Title == "" {
		return rejected("identity_unresolved", "Target has no usable identity metadata")
	}
	works := make(map[int64]IndexedWork, len(index.Works)+1)
	for id, work := range index.Works {
		works[id] = work
	}
	if _, ok := works[want.MediaItemID()]; !ok {
		works[want.MediaItemID()] = IndexedWork{ItemID: want.MediaItemID(), Kind: kindOf(want), Identity: target}
	}
	view := indexView{index: IdentityIndex{Works: works, Now: index.Now}}

	var warnings []string
	for _, issue := range e.IDIssues {
		if issue.Code == "conflicting_ids" {
			return rejected("id_conflict", fmt.Sprintf(
				"Release reports conflicting %s IDs", strings.ToUpper(issue.Provider)))
		}
		warnings = append(warnings, fmt.Sprintf("ignored malformed %s id", issue.Provider))
	}
	names := []string{NormalizeTitle(e.Parsed.Title), NormalizeTitle(e.Parsed.RawTitle)}
	for _, alias := range target.Aliases {
		key := NormalizeTitle(alias.Title)
		if alias.Scope != "work" && key != "" && (key == names[0] || key == names[1]) {
			return rejected("numbering_scope_conflict",
				"This alias names a provider grouping whose episode numbering cannot be mapped")
		}
	}
	rawTitle := e.Parsed.RawTitle
	if rawTitle == "" {
		rawTitle = e.Parsed.Title
	}
	variants := TitleVariants(rawTitle)
	for _, variant := range variants {
		if variant.Conflict {
			return rejected("country_conflict", "Release contains conflicting country qualifiers")
		}
	}
	literalKey := NormalizeTitle(e.Parsed.Title)
	if literalKey == "" {
		literalKey = NormalizeTitle(rawTitle)
	}
	if !yearCompatible(kindOf(want), e.Parsed, target.Year) {
		actual := e.Parsed.Year
		if kindOf(want) == domain.KindSeries {
			actual = e.Parsed.SeriesTitleYear
		}
		return rejected("year_conflict", fmt.Sprintf("Release year %d differs from library year %d", actual, target.Year))
	}
	titleHits := referenceTitleHits(works, kindOf(want), literalKey, variants, e.Parsed)
	idItems, matchedID, idErr := referenceReleaseIDs(works, kindOf(want), e.IDs)
	if idErr != "" {
		return rejected("id_conflict", idErr)
	}
	reject := func(code, reason string) MatchDecision {
		decision := rejected(code, reason)
		decision.Warnings = warnings
		return decision
	}
	selection := selectIdentity(view, titleHits, idItems, variants)
	if selection.code != "" {
		return reject(selection.code, selection.reason)
	}
	if selection.itemID == 0 {
		return reject("title_mismatch", fmt.Sprintf(
			"Release title %q does not match %q or its known aliases", e.Parsed.Title, target.Title))
	}
	if selection.itemID != want.MediaItemID() {
		code := "ambiguous_identity"
		if len(idItems) == 1 {
			code = "id_conflict"
		}
		return reject(code, "Release identity selects a different library item")
	}
	if conflict := targetIDConflict(e.IDs, target.IDs); conflict != "" {
		return rejected("id_conflict", conflict)
	}
	releaseCountry := countryForTarget(variants, target)
	if conflict := countryConflict(target, releaseCountry); conflict != "" {
		return rejected("country_conflict", conflict)
	}
	if code, reason := coverageDecision(e.Parsed, want); code != "" {
		return reject(code, reason)
	}
	return MatchDecision{
		Matched: true, Method: selection.method,
		Reason:       successReason(selection.method, selection.matchedTitle, matchedID),
		MatchedTitle: selection.matchedTitle, MatchedID: matchedID,
		Warnings: warnings, Country: releaseCountry,
		ConventionIDs: selection.conventionIDs, SnapshotTimes: selection.snapshotTimes,
	}
}

func wantFor(r *rand.Rand, item domain.MediaItem) domain.Wantable {
	identity := domain.MediaIdentity{Title: item.Title, Year: item.Year, IDs: item.IDs,
		Aliases: item.Aliases, Countries: item.Countries, Sources: item.IdentitySources}
	if r.IntN(40) == 0 {
		identity = domain.MediaIdentity{} // no usable metadata
		item.Title = ""
	}
	season, episode := 1+r.IntN(3), 1+r.IntN(5)
	if r.IntN(2) == 0 {
		season, episode = 1, 1 // what the releases below mostly carry
	}
	switch {
	case item.Kind == domain.KindMovie:
		return domain.MovieWantable{Item: item.ID, Title: item.Title, Year: item.Year, Identity: identity}
	case r.IntN(4) == 0:
		return domain.SeasonWantable{Item: item.ID, Title: item.Title, Year: item.Year,
			Season: season, Identity: identity}
	default:
		return domain.EpisodeWantable{Item: item.ID, Title: item.Title, Year: item.Year,
			Season: season, Episode: episode, Identity: identity}
	}
}

// One Resolution answers for many targets, of both kinds, inside and outside
// the snapshot, in any order and from several goroutines. Each answer must be
// the one the target would have had evaluated alone.
func TestResolutionDecidesEachTargetAsIfAlone(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	r := rand.New(rand.NewPCG(20261221, 1))
	outcomes := map[string]int{}
	for round := 0; round < 160; round++ {
		items := randomLibrary(r, now)
		if round%4 == 0 {
			// Random libraries rarely hold a pair the naming convention can
			// settle, so make one.
			pair, _, _ := identityFixture(now)
			items = pair
		}
		index := NewIdentityIndex(items, now)
		var wants []domain.Wantable
		for _, item := range items {
			wants = append(wants, wantFor(r, item), wantFor(r, item))
		}
		for i, item := range randomLibrary(r, now)[:2] {
			item.ID = int64(900 + i) // not in the snapshot
			wants = append(wants, wantFor(r, item))
		}
		r.Shuffle(len(wants), func(i, j int) { wants[i], wants[j] = wants[j], wants[i] })
		for k := 0; k < 6; k++ {
			raw, ids := randomRelease(r)
			if round%4 == 0 && k < 3 {
				suffix := []string{"", ".US", ".(USA)"}[k] // convention, alias, country
				raw, ids = strings.ReplaceAll(items[0].Title, " ", ".")+suffix+".S01E01.1080p.WEB-DL", domain.ExternalIDs{}
			}
			switch r.IntN(8) {
			case 0:
				raw = strings.ReplaceAll(lookupTitles[r.IntN(len(lookupTitles))], " ", ".") + ".S01.1080p.WEB-DL"
			case 2, 3:
				raw = strings.ReplaceAll(lookupTitles[r.IntN(len(lookupTitles))], " ", ".") + ".S01E01.1080p.WEB-DL"
			case 1:
				raw = "(US) " + lookupTitles[r.IntN(len(lookupTitles))] + " (UK) S01E01 1080p WEB-DL"
			}
			evidence := ReleaseEvidence{Parsed: parser.Parse(raw), IDs: ids}
			switch r.IntN(8) {
			case 0:
				evidence.IDIssues = []domain.IdentityIssue{{Code: "malformed_id", Provider: "imdb"}}
			case 1:
				evidence.IDIssues = []domain.IdentityIssue{{Code: "malformed_id", Provider: "tmdb"}, {Code: "conflicting_ids", Provider: "tvdb"}}
			}
			resolution := Resolve(evidence, index)
			got := make([]MatchDecision, len(wants))
			var wg sync.WaitGroup
			for i, want := range wants {
				wg.Add(1)
				go func() {
					defer wg.Done()
					got[i] = resolution.Evaluate(want)
				}()
			}
			wg.Wait()
			for i, want := range wants {
				expected := referenceEvaluate(evidence, want, index)
				if !reflect.DeepEqual(got[i], expected) {
					t.Fatalf("round %d %q for %+v:\n got  %+v\n want %+v", round, raw, want, got[i], expected)
				}
				if expected.Matched {
					outcomes["matched:"+expected.Method]++
				} else {
					outcomes[expected.Code]++
				}
			}
		}
	}
	for _, outcome := range []string{"matched:title", "matched:alias", "matched:country", "matched:convention", "matched:id",
		"identity_unresolved", "id_conflict", "numbering_scope_conflict", "country_conflict", "year_conflict",
		"ambiguous_identity", "title_mismatch", "episode_mismatch"} {
		if outcomes[outcome] < 15 {
			t.Errorf("only %d %q outcomes; the generator no longer exercises it (all: %v)", outcomes[outcome], outcome, outcomes)
		}
	}
}

// When a release breaks several rules, the first one names the rejection.
func TestResolutionKeepsRejectionOrder(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	raw := "(US) Ghosts (UK) S01E01 1080p WEB-DL"
	parsed := parser.Parse(raw)
	item := domain.MediaItem{ID: 1, Kind: domain.KindSeries, Title: "Ghosts",
		Aliases: []domain.TitleAlias{{Title: parsed.Title, Scope: "season"}}}
	want := domain.EpisodeWantable{Item: 1, Title: "Ghosts", Season: 1, Episode: 1,
		Identity: domain.MediaIdentity{Title: "Ghosts", Aliases: item.Aliases}}
	index := NewIdentityIndex([]domain.MediaItem{item}, now)
	conflicts := []domain.IdentityIssue{{Code: "conflicting_ids", Provider: "tvdb"}, {Code: "conflicting_ids", Provider: "imdb"}}
	for _, tc := range []struct {
		name         string
		evidence     ReleaseEvidence
		code, reason string
	}{
		{"first ID conflict", ReleaseEvidence{Parsed: parsed, IDIssues: conflicts}, "id_conflict", "Release reports conflicting TVDB IDs"},
		{"blocked alias before country", ReleaseEvidence{Parsed: parsed}, "numbering_scope_conflict", ""},
	} {
		got := Evaluate(tc.evidence, want, index)
		if got.Code != tc.code || tc.reason != "" && got.Reason != tc.reason {
			t.Errorf("%s: got %+v", tc.name, got)
		}
		if expected := referenceEvaluate(tc.evidence, want, index); !reflect.DeepEqual(got, expected) {
			t.Errorf("%s: got %+v, previously %+v", tc.name, got, expected)
		}
	}
	want.Identity.Aliases = nil
	if got := Evaluate(ReleaseEvidence{Parsed: parsed}, want, index); got.Code != "country_conflict" {
		t.Errorf("fixture must also conflict on country: %+v", got)
	}
}

// BenchmarkReleaseAgainstWanted is one release compared with a whole wanted
// list. "resolve-once" is what an RSS pass does: the identity is worked out
// once and each wanted item adds only a cheap comparison.
// "resolve-per-target" works it out again for each wanted item.
func BenchmarkReleaseAgainstWanted(b *testing.B) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	for _, works := range []int{250, 1000, 4000} {
		items := make([]domain.MediaItem, 0, works)
		for i := 0; i < works; i++ {
			title := fmt.Sprintf("Library Work Number %d", i)
			items = append(items, domain.MediaItem{ID: int64(i + 1), Kind: domain.KindSeries, Title: title, Year: 1990 + i%30,
				IDs: domain.ExternalIDs{TVDB: int64(1000 + i)},
				Aliases: []domain.TitleAlias{
					{Title: title + " Alt", Scope: "work", Source: "tmdb"},
					{Title: title + " (US)", Scope: "work", Source: "tvmaze"},
					{Title: title + " Part Two", Scope: "season", Source: "tmdb"},
				}})
		}
		index := NewIdentityIndex(items, now)
		evidence := ReleaseEvidence{Parsed: parser.Parse("Library.Work.Number.4.S01E02.1080p.WEB-DL.DDP5.1.H.264-GRP")}
		for _, wanted := range []int{100, 1000, 4000} {
			wants := make([]domain.Wantable, 0, wanted)
			for i := 0; i < wanted; i++ {
				item := items[i%works]
				wants = append(wants, domain.EpisodeWantable{Item: item.ID, Title: item.Title, Year: item.Year,
					Season: 1, Episode: 1 + i/works,
					Identity: domain.MediaIdentity{Title: item.Title, Year: item.Year, IDs: item.IDs, Aliases: item.Aliases}})
			}
			b.Run(fmt.Sprintf("resolve-once/works=%d/wanted=%d", works, wanted), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					resolution := Resolve(evidence, index)
					for _, want := range wants {
						resolution.Evaluate(want)
					}
				}
			})
			b.Run(fmt.Sprintf("resolve-per-target/works=%d/wanted=%d", works, wanted), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					for _, want := range wants {
						Evaluate(evidence, want, index)
					}
				}
			})
		}
	}
}
