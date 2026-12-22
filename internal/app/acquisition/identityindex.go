package acquisition

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/matcher"
	"github.com/pjunod/monarr/internal/domain/parser"
	"github.com/pjunod/monarr/internal/ports"
)

func deduplicateReleases(releases []ports.Release) []ports.Release {
	out := make([]ports.Release, 0, len(releases))
	positions := make(map[string]int, len(releases))
	for _, release := range releases {
		key := release.GUID
		if key != "" {
			key = "guid|" + release.Indexer + "|" + key
		} else if release.DownloadURL != "" {
			key = "url|" + release.Indexer + "|" + release.DownloadURL
		}
		if key == "" {
			out = append(out, release)
			continue
		}
		if pos, ok := positions[key]; ok {
			mergeReleaseIdentity(&out[pos], release)
			continue
		}
		positions[key] = len(out)
		out = append(out, release)
	}
	return out
}

func mergeReleaseIdentity(dst *ports.Release, src ports.Release) {
	dst.IDIssues = append(dst.IDIssues, src.IDIssues...)
	merge := func(provider, current, incoming string, assign func()) {
		if incoming == "" {
			return
		}
		if current == "" {
			assign()
			return
		}
		if !strings.EqualFold(current, incoming) {
			dst.IDIssues = append(dst.IDIssues, domain.IdentityIssue{
				Code: "conflicting_ids", Provider: provider, Values: []string{current, incoming},
			})
		}
	}
	merge("tmdb", idString(dst.IDs.TMDB), idString(src.IDs.TMDB), func() { dst.IDs.TMDB = src.IDs.TMDB })
	merge("tvdb", idString(dst.IDs.TVDB), idString(src.IDs.TVDB), func() { dst.IDs.TVDB = src.IDs.TVDB })
	merge("imdb", dst.IDs.IMDB, src.IDs.IMDB, func() { dst.IDs.IMDB = src.IDs.IMDB })
}

func idString(value int64) string {
	if value == 0 {
		return ""
	}
	return strconv.FormatInt(value, 10)
}

func (s *Service) allIdentity(ctx context.Context, now time.Time) (matcher.IdentityIndex, error) {
	s.identityMu.Lock()
	defer s.identityMu.Unlock()
	for attempt := 0; attempt < 2; attempt++ {
		revision, err := s.db.IdentityRevision(ctx)
		if err != nil {
			return matcher.IdentityIndex{}, err
		}
		if s.identityCache.Works != nil && s.identityRevision == revision {
			index := s.identityCache
			index.Now = now
			return index, nil
		}
		items, err := s.db.ListMediaItems(ctx, "")
		if err != nil {
			return matcher.IdentityIndex{}, err
		}
		confirmedRevision, err := s.db.IdentityRevision(ctx)
		if err != nil {
			return matcher.IdentityIndex{}, err
		}
		if confirmedRevision != revision {
			continue
		}
		index := matcher.NewIdentityIndex(items, now)
		s.identityCache, s.identityRevision = index, revision
		return index, nil
	}
	return matcher.IdentityIndex{}, fmt.Errorf("library identity changed while building release match index")
}

// releaseMatcher decides releases against one library snapshot. It lives for
// one matching pass and reads each release's name and identity once, however
// many wanted items, indexers or pages the pass compares it with. It is safe
// for concurrent use.
type releaseMatcher struct {
	index    matcher.IdentityIndex
	mu       sync.Mutex
	resolved map[releaseKey]*resolvedRelease
}

// releaseKey is everything about a release that its identity depends on.
type releaseKey struct {
	title  string
	ids    domain.ExternalIDs
	issues string
}

type resolvedRelease struct {
	parsed   parser.Parsed
	identity *matcher.Resolution
}

// releaseMatcher starts a matching pass on the current library snapshot.
func (s *Service) releaseMatcher(ctx context.Context, now time.Time) (*releaseMatcher, error) {
	index, err := s.allIdentity(ctx, now)
	if err != nil {
		return nil, err
	}
	return newReleaseMatcher(index), nil
}

func newReleaseMatcher(index matcher.IdentityIndex) *releaseMatcher {
	return &releaseMatcher{index: index, resolved: map[releaseKey]*resolvedRelease{}}
}

func (m *releaseMatcher) resolve(r ports.Release) *resolvedRelease {
	key := releaseKey{title: r.Title, ids: r.IDs}
	if len(r.IDIssues) > 0 {
		key.issues = fmt.Sprintf("%q", r.IDIssues)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if known := m.resolved[key]; known != nil {
		return known
	}
	parsed := parser.Parse(r.Title)
	resolved := &resolvedRelease{parsed: parsed, identity: matcher.Resolve(
		matcher.ReleaseEvidence{Parsed: parsed, IDs: r.IDs, IDIssues: r.IDIssues}, m.index)}
	m.resolved[key] = resolved
	return resolved
}

func (r *resolvedRelease) match(want domain.Wantable) matcher.MatchDecision {
	if _, ok := want.(domain.BookWantable); ok {
		if len(matcher.Match(r.parsed, []domain.Wantable{want})) > 0 {
			return matcher.MatchDecision{Matched: true, Method: "title", Reason: "Matched book title and author"}
		}
		return matcher.MatchDecision{Code: "title_mismatch", Reason: "Release does not match the requested book"}
	}
	return r.identity.Evaluate(want)
}

func matchEvidence(parsed parser.Parsed, want domain.Wantable, release ports.Release, decision matcher.MatchDecision) domain.MatchEvidence {
	identity := identityForWantable(want)
	return domain.MatchEvidence{
		Version: 1, Matched: decision.Matched, Method: decision.Method, Code: decision.Code,
		Reason: decision.Reason, OriginalTitle: parsed.RawTitle, ParsedTitle: parsed.Title,
		TargetTitle: identity.Title, MatchedTitle: decision.MatchedTitle, MatchedID: decision.MatchedID,
		SuppliedIDs: release.IDs, TargetIDs: identity.IDs, Country: decision.Country,
		Warnings: decision.Warnings, ConventionIDs: decision.ConventionIDs, SnapshotTimes: decision.SnapshotTimes,
	}
}

func identityForWantable(w domain.Wantable) domain.MediaIdentity {
	switch value := w.(type) {
	case domain.MovieWantable:
		return value.Identity
	case domain.EpisodeWantable:
		return value.Identity
	case domain.SeasonWantable:
		return value.Identity
	case domain.BookWantable:
		return domain.MediaIdentity{Title: value.Title, Year: value.Year}
	default:
		return domain.MediaIdentity{}
	}
}

func wantableWithIdentity(w domain.Wantable, identity domain.MediaIdentity) domain.Wantable {
	switch value := w.(type) {
	case domain.MovieWantable:
		value.Identity, value.Title, value.Year = identity, identity.Title, identity.Year
		return value
	case domain.EpisodeWantable:
		value.Identity, value.Title, value.Year = identity, identity.Title, identity.Year
		return value
	case domain.SeasonWantable:
		value.Identity, value.Title, value.Year = identity, identity.Title, identity.Year
		return value
	default:
		return w
	}
}
