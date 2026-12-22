package matcher

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/parser"
)

// ReleaseEvidence contains only attributes reported by the release itself.
// IDs used to issue a query must never be copied into this structure.
type ReleaseEvidence struct {
	Parsed   parser.Parsed
	IDs      domain.ExternalIDs
	IDIssues []domain.IdentityIssue
}

// MatchDecision explains identity and episode coverage. Acquisition policy
// (quality, size, blocklist, and in-flight state) remains a later decision.
type MatchDecision struct {
	Matched       bool
	Method        string
	Code          string
	Reason        string
	MatchedTitle  string
	MatchedID     *domain.ExternalRef
	Warnings      []string
	Country       string
	ConventionIDs []int64
	SnapshotTimes []time.Time
}

// IndexedWork is one distinct video work. Episodes and quality copies of a
// media item intentionally share it.
type IndexedWork struct {
	ItemID   int64
	Kind     domain.MediaKind
	Source   string
	Identity domain.MediaIdentity
}

// IdentityIndex is an immutable all-library snapshot. Now is captured by the
// operation so age-based freshness changes even without a database revision.
//
// Copies share Works and the lookup tables, and callers evaluate one snapshot
// from several goroutines at once (the RSS sweep and season searches), so
// nothing here may be written after NewIdentityIndex returns.
type IdentityIndex struct {
	Works  map[int64]IndexedWork
	Now    time.Time
	lookup *identityLookup
}

// identityLookup narrows a release to the works that can possibly match it.
// A title, alias or ID hit requires an exact normalized key, so the works
// worth examining are exactly those filed under the release's keys. Without
// it every Resolve would re-normalize every title and alias in the library.
type identityLookup struct {
	titles  map[domain.MediaKind]map[string][]int64 // normalized title -> works
	aliases map[domain.MediaKind]map[string][]int64 // normalized work-scope alias -> works
	ids     map[domain.MediaKind]map[string][]int64 // provider|value -> works
	// scoped holds the normalized form of every alias that names less than a
	// whole work, which each target checks against each release.
	scoped map[string]string
}

func newIdentityLookup(works map[int64]IndexedWork) *identityLookup {
	lk := &identityLookup{
		titles:  map[domain.MediaKind]map[string][]int64{},
		aliases: map[domain.MediaKind]map[string][]int64{},
		ids:     map[domain.MediaKind]map[string][]int64{},
		scoped:  map[string]string{},
	}
	file := func(table map[domain.MediaKind]map[string][]int64, kind domain.MediaKind, key string, itemID int64) {
		if key == "" {
			return
		}
		byKey := table[kind]
		if byKey == nil {
			byKey = map[string][]int64{}
			table[kind] = byKey
		}
		for _, existing := range byKey[key] {
			if existing == itemID {
				return
			}
		}
		byKey[key] = append(byKey[key], itemID)
	}
	for itemID, work := range works {
		file(lk.titles, work.Kind, NormalizeTitle(work.Identity.Title), itemID)
		for _, alias := range work.Identity.Aliases {
			if alias.Scope == "work" {
				file(lk.aliases, work.Kind, NormalizeTitle(alias.Title), itemID)
			} else {
				lk.scoped[alias.Title] = NormalizeTitle(alias.Title)
			}
		}
		for _, provider := range idProviders {
			if value := externalValue(work.Identity.IDs, provider); value != "" {
				file(lk.ids, work.Kind, provider+"|"+value, itemID)
			}
		}
	}
	return lk
}

var idProviders = []string{"tvdb", "imdb", "tmdb"}

// indexView is one evaluation's reading of the snapshot: the shared index
// plus, when the target is not in it, the target itself. The target always
// takes part in its own evaluation; it is never written into the shared map.
type indexView struct {
	index  IdentityIndex
	lookup *identityLookup
	extra  *IndexedWork
}

func (v indexView) work(itemID int64) (IndexedWork, bool) {
	if v.extra != nil && v.extra.ItemID == itemID {
		return *v.extra, true
	}
	work, ok := v.index.Works[itemID]
	return work, ok
}

// candidates lists, once each, the works filed under any of keys in table,
// plus the evaluation's extra work.
func (v indexView) candidates(table map[domain.MediaKind]map[string][]int64, kind domain.MediaKind, keys ...string) []int64 {
	var out []int64
	seen := map[int64]bool{}
	for _, key := range keys {
		for _, itemID := range table[kind][key] {
			if !seen[itemID] {
				seen[itemID] = true
				out = append(out, itemID)
			}
		}
	}
	if v.extra != nil && v.extra.Kind == kind && !seen[v.extra.ItemID] {
		out = append(out, v.extra.ItemID)
	}
	return out
}

// NewIdentityIndex builds the matching view from all video library items,
// including unmonitored and already-complete works.
func NewIdentityIndex(items []domain.MediaItem, now time.Time) IdentityIndex {
	idx := IdentityIndex{Works: make(map[int64]IndexedWork, len(items)), Now: now}
	for _, item := range items {
		if item.Kind == domain.KindBook {
			continue
		}
		idx.Works[item.ID] = IndexedWork{
			ItemID: item.ID, Kind: item.Kind, Source: item.Source,
			Identity: domain.MediaIdentity{
				IDs: item.IDs, Title: item.Title, Year: item.Year,
				Aliases:   append([]domain.TitleAlias(nil), item.Aliases...),
				Countries: append([]domain.CountryEvidence(nil), item.Countries...),
				Sources:   append([]domain.IdentitySourceStatus(nil), item.IdentitySources...),
			},
		}
	}
	idx.lookup = newIdentityLookup(idx.Works)
	return idx
}

type titleHit struct {
	itemID  int64
	tier    int
	title   string
	method  string
	country string
}

// Resolution is one release's identity against one library snapshot: which
// work it names, worked out once and then compared with any number of wanted
// items. An RSS pass or season search asks about many wanted items per
// release, and nothing here depends on which one is asking.
//
// It is safe for concurrent use.
type Resolution struct {
	evidence ReleaseEvidence
	index    IdentityIndex
	idIssue  string   // hard conflict in the release's own IDs
	warnings []string // non-fatal ID problems
	variants []TitleVariant
	conflict bool // variants name different countries
	literal  string
	// titleKeys are the release's names as a blocked alias would spell them.
	titleKeys [2]string
	movie     lazyIdentity
	series    lazyIdentity
}

type lazyIdentity struct {
	once  sync.Once
	value releaseIdentity
}

// releaseIdentity is the work a release selects among one media kind.
type releaseIdentity struct {
	idItems   []int64
	matchedID *domain.ExternalRef
	idErr     string
	selection identitySelection
}

// Resolve reads what the release says about itself. The library lookup for
// each media kind happens the first time a target of that kind is evaluated.
func Resolve(e ReleaseEvidence, index IdentityIndex) *Resolution {
	if index.Now.IsZero() {
		index.Now = time.Now()
	}
	if index.lookup == nil {
		// Built by hand rather than by NewIdentityIndex: file it now.
		index.lookup = newIdentityLookup(index.Works)
	}
	r := &Resolution{evidence: e, index: index}
	for _, issue := range e.IDIssues {
		if issue.Code == "conflicting_ids" {
			r.idIssue = fmt.Sprintf("Release reports conflicting %s IDs", strings.ToUpper(issue.Provider))
			break
		}
		r.warnings = append(r.warnings, fmt.Sprintf("ignored malformed %s id", issue.Provider))
	}
	rawTitle := e.Parsed.RawTitle
	if rawTitle == "" {
		rawTitle = e.Parsed.Title
	}
	r.variants = TitleVariants(rawTitle)
	for _, variant := range r.variants {
		r.conflict = r.conflict || variant.Conflict
	}
	r.titleKeys = [2]string{NormalizeTitle(e.Parsed.Title), NormalizeTitle(e.Parsed.RawTitle)}
	r.literal = r.titleKeys[0]
	if r.literal == "" {
		r.literal = NormalizeTitle(rawTitle)
	}
	return r
}

// identity is the work the release selects for want. Every target in the
// snapshot shares one answer per kind. A target the snapshot does not hold
// takes part in its own evaluation, so it gets an answer of its own.
func (r *Resolution) identity(want domain.Wantable, target domain.MediaIdentity) releaseIdentity {
	kind := kindOf(want)
	if _, ok := r.index.Works[want.MediaItemID()]; !ok {
		return r.resolveKind(kind, &IndexedWork{ItemID: want.MediaItemID(), Kind: kind, Identity: target})
	}
	lazy := &r.series
	if kind == domain.KindMovie {
		lazy = &r.movie
	}
	lazy.once.Do(func() { lazy.value = r.resolveKind(kind, nil) })
	return lazy.value
}

func (r *Resolution) resolveKind(kind domain.MediaKind, extra *IndexedWork) releaseIdentity {
	view := indexView{index: r.index, lookup: r.index.lookup, extra: extra}
	var id releaseIdentity
	id.idItems, id.matchedID, id.idErr = resolveReleaseIDs(view, kind, r.evidence.IDs)
	if id.idErr == "" {
		hits := collectTitleHits(view, kind, r.literal, r.variants, r.evidence.Parsed)
		id.selection = selectIdentity(view, hits, id.idItems, r.variants)
	}
	return id
}

// Evaluate resolves the release and decides one target. Callers with several
// targets for a release should Resolve once and reuse the result.
func Evaluate(e ReleaseEvidence, want domain.Wantable, index IdentityIndex) MatchDecision {
	return Resolve(e, index).Evaluate(want)
}

// Evaluate applies hard conflicts, ranked title evidence, exact IDs,
// ambiguity resolution, and finally requested coverage. It performs no I/O.
// Decisions from one Resolution share their slices; treat them as read-only.
func (r *Resolution) Evaluate(want domain.Wantable) MatchDecision {
	target := identityOf(want)
	if target.Title == "" {
		return rejected("identity_unresolved", "Target has no usable identity metadata")
	}
	if r.idIssue != "" {
		return rejected("id_conflict", r.idIssue)
	}
	if r.blockedAlias(target.Aliases) {
		return rejected("numbering_scope_conflict",
			"This alias names a provider grouping whose episode numbering cannot be mapped")
	}
	if r.conflict {
		return rejected("country_conflict", "Release contains conflicting country qualifiers")
	}
	parsed := r.evidence.Parsed
	if !yearCompatible(kindOf(want), parsed, target.Year) {
		actual := parsed.Year
		if kindOf(want) == domain.KindSeries {
			actual = parsed.SeriesTitleYear
		}
		return rejected("year_conflict", fmt.Sprintf("Release year %d differs from library year %d", actual, target.Year))
	}

	id := r.identity(want, target)
	if id.idErr != "" {
		return rejected("id_conflict", id.idErr)
	}
	selection := id.selection
	if selection.code != "" {
		decision := rejected(selection.code, selection.reason)
		decision.Warnings = r.warnings
		return decision
	}
	if selection.itemID == 0 {
		decision := rejected("title_mismatch", fmt.Sprintf(
			"Release title %q does not match %q or its known aliases",
			parsed.Title, target.Title))
		decision.Warnings = r.warnings
		return decision
	}
	if selection.itemID != want.MediaItemID() {
		code := "ambiguous_identity"
		if len(id.idItems) == 1 {
			code = "id_conflict"
		}
		decision := rejected(code, "Release identity selects a different library item")
		decision.Warnings = r.warnings
		return decision
	}
	if conflict := targetIDConflict(r.evidence.IDs, target.IDs); conflict != "" {
		return rejected("id_conflict", conflict)
	}
	releaseCountry := countryForTarget(r.variants, target)
	if conflict := countryConflict(target, releaseCountry); conflict != "" {
		return rejected("country_conflict", conflict)
	}
	if code, reason := coverageDecision(parsed, want); code != "" {
		decision := rejected(code, reason)
		decision.Warnings = r.warnings
		return decision
	}

	return MatchDecision{
		Matched: true, Method: selection.method,
		Reason:       successReason(selection.method, selection.matchedTitle, id.matchedID),
		MatchedTitle: selection.matchedTitle, MatchedID: id.matchedID,
		Warnings: r.warnings, Country: releaseCountry,
		ConventionIDs: selection.conventionIDs,
		SnapshotTimes: selection.snapshotTimes,
	}
}

func countryForTarget(variants []TitleVariant, identity domain.MediaIdentity) string {
	canonical := NormalizeTitle(identity.Title)
	for _, variant := range variants {
		if variant.Country == "" || variant.Conflict {
			continue
		}
		if variant.Explicit {
			return variant.Country
		}
		base := NormalizeTitle(variant.Base)
		if base != canonical {
			continue
		}
		if qualifierSupported(identity, variant.Country, base) || hasAuthoritativeCountry(identity) {
			return variant.Country
		}
	}
	return ""
}

func hasAuthoritativeCountry(identity domain.MediaIdentity) bool {
	for _, evidence := range identity.Countries {
		if evidence.Basis == "origin" || evidence.Basis == "manual" || evidence.Basis == "title_qualifier" {
			return true
		}
	}
	return false
}

func collectTitleHits(view indexView, kind domain.MediaKind, literal string, variants []TitleVariant, parsed parser.Parsed) []titleHit {
	best := map[int64]titleHit{}
	add := func(hit titleHit) {
		old, exists := best[hit.itemID]
		if !exists || hit.tier < old.tier {
			best[hit.itemID] = hit
		}
	}
	// A work can only hit if its title or a work alias equals the literal
	// key, or its title equals a country variant's base; examine only those.
	var bases []string
	for _, variant := range variants {
		if variant.Rule == "literal" || variant.Country == "" || variant.Conflict {
			continue
		}
		bases = append(bases, NormalizeTitle(variant.Base))
	}
	seen := map[int64]bool{}
	var candidates []int64
	for _, group := range [][]int64{
		view.candidates(view.lookup.titles, kind, append([]string{literal}, bases...)...),
		view.candidates(view.lookup.aliases, kind, literal),
	} {
		for _, itemID := range group {
			if !seen[itemID] {
				seen[itemID] = true
				candidates = append(candidates, itemID)
			}
		}
	}
	for _, itemID := range candidates {
		work, _ := view.work(itemID)
		if work.Kind != kind || !yearCompatible(kind, parsed, work.Identity.Year) {
			continue
		}
		titleKey := NormalizeTitle(work.Identity.Title)
		if titleKey != "" && titleKey == literal {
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
			if base == "" || titleKey != base {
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

type identitySelection struct {
	itemID        int64
	method        string
	matchedTitle  string
	country       string
	conventionIDs []int64
	snapshotTimes []time.Time
	code          string
	reason        string
}

func selectIdentity(view indexView, hits []titleHit, idItems []int64, variants []TitleVariant) identitySelection {
	if len(idItems) == 1 {
		for _, hit := range hits {
			if hit.itemID == idItems[0] {
				return identitySelection{itemID: hit.itemID, method: hit.method,
					matchedTitle: hit.title, country: hit.country}
			}
		}
		return identitySelection{itemID: idItems[0], method: "id", country: variantCountry(variants)}
	}
	if len(hits) == 0 {
		return identitySelection{}
	}
	bestTier := hits[0].tier
	var tied []titleHit
	for _, hit := range hits {
		if hit.tier == bestTier {
			tied = append(tied, hit)
		}
	}
	if len(tied) == 1 {
		hit := tied[0]
		return identitySelection{itemID: hit.itemID, method: hit.method,
			matchedTitle: hit.title, country: hit.country}
	}
	if len(tied) == 2 && bestTier == 1 && variantCountry(variants) == "" {
		return originalConvention(view, tied)
	}
	return identitySelection{code: "ambiguous_identity",
		reason: "This name identifies multiple library items; a matching ID is needed"}
}

func originalConvention(view indexView, tied []titleHit) identitySelection {
	qualified := [2]bool{}
	qualifiedAlias := ""
	var snapshots []time.Time
	for i, hit := range tied {
		work, _ := view.work(hit.itemID)
		// Unqualified means "the original" for series only. Movies are told
		// apart by year, and a guess here could grab the wrong film.
		if work.Kind != domain.KindSeries {
			return identitySelection{code: "ambiguous_identity",
				reason: "This name identifies multiple library items; a matching ID is needed"}
		}
		identity := work.Identity
		if !snapshotsComplete(identity, view.index.Now) {
			return identitySelection{code: "ambiguous_identity",
				reason: "Regional naming convention cannot be used with incomplete or stale identity metadata"}
		}
		for _, source := range identity.Sources {
			snapshots = append(snapshots, source.FetchedAt)
		}
		for _, alias := range identity.Aliases {
			if alias.Scope != "work" {
				continue
			}
			for _, variant := range TitleVariants(alias.Title) {
				if variant.Country != "" && NormalizeTitle(variant.Base) == NormalizeTitle(identity.Title) {
					qualified[i] = true
					qualifiedAlias = alias.Title
				}
			}
		}
	}
	if qualified[0] == qualified[1] {
		return identitySelection{code: "ambiguous_identity",
			reason: "Both regional works have the same qualifier evidence"}
	}
	pick := 0
	if qualified[0] {
		pick = 1
	}
	return identitySelection{
		itemID: tied[pick].itemID, method: "convention", matchedTitle: qualifiedAlias,
		conventionIDs: []int64{tied[0].itemID, tied[1].itemID}, snapshotTimes: snapshots,
	}
}

func resolveReleaseIDs(view indexView, kind domain.MediaKind, ids domain.ExternalIDs) ([]int64, *domain.ExternalRef, string) {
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
		for _, itemID := range view.candidates(view.lookup.ids, kind, candidate.Provider+"|"+candidate.Value) {
			work, _ := view.work(itemID)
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

func identityOf(want domain.Wantable) domain.MediaIdentity {
	switch target := want.(type) {
	case domain.MovieWantable:
		if target.Identity.Title != "" {
			return target.Identity
		}
		return domain.MediaIdentity{Title: target.Title, Year: target.Year}
	case domain.EpisodeWantable:
		if target.Identity.Title != "" {
			return target.Identity
		}
		return domain.MediaIdentity{Title: target.Title, Year: target.Year}
	case domain.SeasonWantable:
		if target.Identity.Title != "" {
			return target.Identity
		}
		return domain.MediaIdentity{Title: target.Title, Year: target.Year}
	}
	return domain.MediaIdentity{}
}

func kindOf(want domain.Wantable) domain.MediaKind {
	switch want.(type) {
	case domain.MovieWantable:
		return domain.KindMovie
	case domain.EpisodeWantable, domain.SeasonWantable:
		return domain.KindSeries
	default:
		return domain.KindBook
	}
}

func qualifierSupported(identity domain.MediaIdentity, country, base string) bool {
	for _, evidence := range identity.Countries {
		if evidence.Code == country && (evidence.Basis == "origin" ||
			evidence.Basis == "manual" || evidence.Basis == "title_qualifier") {
			return true
		}
	}
	for _, alias := range identity.Aliases {
		if alias.Scope != "work" {
			continue
		}
		for _, variant := range TitleVariants(alias.Title) {
			if variant.Country == country && NormalizeTitle(variant.Base) == base {
				return true
			}
		}
	}
	return false
}

func countryConflict(identity domain.MediaIdentity, releaseCountry string) string {
	if releaseCountry == "" {
		return ""
	}
	known := map[string]bool{}
	for _, evidence := range identity.Countries {
		if evidence.Basis == "origin" || evidence.Basis == "manual" || evidence.Basis == "title_qualifier" {
			known[evidence.Code] = true
		}
	}
	if len(known) == 1 && !known[releaseCountry] {
		for country := range known {
			return fmt.Sprintf("Release specifies %s; library item specifies %s", releaseCountry, country)
		}
	}
	return ""
}

func (r *Resolution) blockedAlias(aliases []domain.TitleAlias) bool {
	for _, alias := range aliases {
		if alias.Scope == "work" {
			continue
		}
		key, known := r.index.lookup.scoped[alias.Title]
		if !known {
			key = NormalizeTitle(alias.Title)
		}
		if key == "" {
			continue
		}
		for _, candidate := range r.titleKeys {
			if candidate == key {
				return true
			}
		}
	}
	return false
}

func snapshotsComplete(identity domain.MediaIdentity, now time.Time) bool {
	if len(identity.Sources) == 0 {
		return false
	}
	for _, source := range identity.Sources {
		if !source.CompleteAt(now) {
			return false
		}
	}
	return true
}

func yearCompatible(kind domain.MediaKind, parsed parser.Parsed, year int) bool {
	if year == 0 {
		return true
	}
	if kind == domain.KindSeries {
		return parsed.SeriesTitleYear == 0 || parsed.SeriesTitleYear == year
	}
	if parsed.Year == 0 {
		return true
	}
	delta := parsed.Year - year
	return delta >= -1 && delta <= 1
}

func targetIDConflict(release, target domain.ExternalIDs) string {
	for _, provider := range []string{"tvdb", "imdb", "tmdb"} {
		actual, expected := externalValue(release, provider), externalValue(target, provider)
		if actual != "" && expected != "" && actual != expected {
			return fmt.Sprintf("Release %s ID %s differs from library %s",
				strings.ToUpper(provider), actual, expected)
		}
	}
	return ""
}

func coverageDecision(parsed parser.Parsed, want domain.Wantable) (string, string) {
	if parsed.Daily != "" {
		return "coverage_unsupported", "Date-named episodes are not supported by this matching path"
	}
	switch target := want.(type) {
	case domain.MovieWantable:
		if len(parsed.Episodes) > 0 || parsed.SeasonPack {
			return "episode_mismatch", "Release contains episode coverage for a movie"
		}
	case domain.EpisodeWantable:
		if parsed.SeasonPack && parsed.Season == target.Season {
			return "", ""
		}
		if len(parsed.Absolute) > 0 && target.Absolute > 0 {
			for _, absolute := range parsed.Absolute {
				if absolute == target.Absolute {
					return "", ""
				}
			}
			return "episode_mismatch", fmt.Sprintf("Release does not contain absolute episode %d", target.Absolute)
		}
		if parsed.Season != target.Season {
			return "episode_mismatch", fmt.Sprintf("Release season %d does not match season %d", parsed.Season, target.Season)
		}
		for _, episode := range parsed.Episodes {
			if episode == target.Episode {
				return "", ""
			}
		}
		return "episode_mismatch", fmt.Sprintf("Release does not contain S%02dE%02d", target.Season, target.Episode)
	case domain.SeasonWantable:
		if !parsed.SeasonPack || parsed.Season != target.Season {
			return "episode_mismatch", fmt.Sprintf("Release is not season %d", target.Season)
		}
	}
	return "", ""
}

func variantCountry(variants []TitleVariant) string {
	for _, variant := range variants {
		if variant.Country != "" {
			return variant.Country
		}
	}
	return ""
}

func externalValue(ids domain.ExternalIDs, provider string) string {
	switch provider {
	case "tvdb":
		return intString(ids.TVDB)
	case "imdb":
		return strings.ToLower(ids.IMDB)
	case "tmdb":
		return intString(ids.TMDB)
	default:
		return ""
	}
}

func intString(value int64) string {
	if value == 0 {
		return ""
	}
	return strconv.FormatInt(value, 10)
}

func rejected(code, reason string) MatchDecision {
	return MatchDecision{Code: code, Reason: reason}
}

func successReason(method, title string, ref *domain.ExternalRef) string {
	switch method {
	case "alias":
		return fmt.Sprintf("Matched alternate title: %s", title)
	case "country":
		return "Matched a verified country title variant"
	case "convention":
		return "Unqualified title assigned to the original under the known regional naming convention"
	case "id":
		if ref != nil {
			return fmt.Sprintf("Matched %s ID %s; release title differs", strings.ToUpper(ref.Provider), ref.Value)
		}
	}
	return "Matched canonical title"
}
