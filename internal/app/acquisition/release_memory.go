package acquisition

import (
	"context"
	"strconv"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/decision"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/parser"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// releaseMemory is what one title's releases were measured to be (ADR 0031
// §11). Every automatic decision reads a release through it, so a measurement
// outlives the search or the download that made it and a name never argues
// with it again.
type releaseMemory map[releaseMemoryKey]releaseFacts

// releaseFacts are the measured facts that outrank a name. The resolution is
// an import's, 0 when only a probe looked.
type releaseFacts struct {
	tier       hdr.Tier
	resolution int
}

// over puts the facts in place of what the name claims.
func (f releaseFacts) over(r decision.Release) decision.Release {
	r.HDR = hdr.Measure(f.tier)
	if f.resolution != 0 {
		r.Quality.Resolution = f.resolution
	}
	return r
}

type releaseMemoryKey struct {
	release, post   string
	season, episode int
}

// postKey names one indexer post of a release. It carries no download URL:
// that holds the indexer's API key.
func postKey(r ports.Release) string {
	return r.Indexer + "\x00" + r.GUID + "\x00" + strconv.FormatInt(r.Size, 10)
}

// downloadRelease is the indexer post a download was grabbed from.
func downloadRelease(dl sqlite.Download) ports.Release {
	return ports.Release{Title: dl.ReleaseTitle, Indexer: dl.Indexer, IndexerID: dl.SourceIndexerID, GUID: dl.SourceGUID, Size: dl.Size}
}

func (s *Service) releaseMemory(ctx context.Context, itemID int64) (releaseMemory, error) {
	rows, err := s.db.ReleaseMeasurements(ctx, itemID)
	if err != nil {
		return nil, err
	}
	m := make(releaseMemory, len(rows))
	for _, r := range rows {
		m[releaseMemoryKey{r.ReleaseKey, r.PostKey, r.Season, r.Episode}] = releaseFacts{r.Tier, r.Resolution}
	}
	return m, nil
}

// imported is what importing the release delivered for a wantable. A season
// is known only when all its imported episodes measured alike: a mixed season
// is unknown, as on disk.
func (m releaseMemory) imported(title string, w domain.Wantable) (releaseFacts, bool) {
	key := releaseMemoryKey{release: normalizeRelease(title), season: sqlite.WholeRelease, episode: sqlite.WholeRelease}
	switch t := w.(type) {
	case domain.EpisodeWantable:
		key.season, key.episode = t.Season, t.Episode
	case domain.SeasonWantable:
		facts, found := releaseFacts{}, false
		for _, e := range t.Episodes {
			key.season, key.episode = t.Season, e.Episode
			got, ok := m[key]
			if !ok {
				continue
			}
			if found && got != facts {
				return releaseFacts{}, false
			}
			facts, found = got, true
		}
		return facts, found
	}
	facts, ok := m[key]
	return facts, ok
}

// judge is the decision engine's view of a release for a wantable: the name's
// quality and languages, and the best evidence of its HDR. What an import
// delivered comes first, because those were the bytes themselves; then a probe
// of this post; then the name.
func (m releaseMemory) judge(r ports.Release, p parser.Parsed, w domain.Wantable) decision.Release {
	out := releaseOf(p)
	if facts, ok := m.imported(r.Title, w); ok {
		return facts.over(out)
	}
	if facts, ok := m[releaseMemoryKey{normalizeRelease(r.Title), postKey(r), sqlite.WholeRelease, sqlite.WholeRelease}]; ok {
		return facts.over(out)
	}
	return out
}

// judgeProbed is judge with a fresh probe of the release in hand.
func (m releaseMemory) judgeProbed(r ports.Release, p parser.Parsed, w domain.Wantable, ev *ProbeEvidence) decision.Release {
	out := measuredRelease(p, ev)
	if facts, ok := m.imported(r.Title, w); ok {
		return facts.over(out)
	}
	return out
}

// rememberProbe keeps a pre-flight measurement of an indexer post.
func (s *Service) rememberProbe(ctx context.Context, itemID int64, r ports.Release, ev *ProbeEvidence) {
	if !ev.measured() {
		return
	}
	s.rememberMeasurement(ctx, sqlite.ReleaseMeasurement{MediaItemID: itemID, ReleaseKey: normalizeRelease(r.Title),
		PostKey: postKey(r), Season: sqlite.WholeRelease, Episode: sqlite.WholeRelease, Tier: ev.Tier})
}

// rememberImport keeps what a file an indexer release delivered measured,
// whether or not the library then took it: a file refused as no improvement
// is exactly the one that must not be fetched again. A file with no indexer
// behind it names a folder, not a release, and a file that refutes itself or
// the title's runtime is not this release's picture; neither teaches anything.
func (s *Service) rememberImport(ctx context.Context, item domain.MediaItem, dl sqlite.Download, p parser.Parsed, info mediainfo.Info) {
	if dl.Indexer == "" || dl.ReleaseTitle == "" || !info.Measured() {
		return
	}
	if _, bad := mediainfo.Check(info, item.Runtime); bad {
		return
	}
	m := sqlite.ReleaseMeasurement{MediaItemID: item.ID, ReleaseKey: normalizeRelease(dl.ReleaseTitle),
		Season: sqlite.WholeRelease, Episode: sqlite.WholeRelease, Tier: info.HDRTier(), Resolution: info.ResolutionTier()}
	switch item.Kind {
	case domain.KindMovie:
		s.rememberMeasurement(ctx, m)
	case domain.KindSeries:
		for _, e := range p.Episodes {
			m.Season, m.Episode = p.Season, e
			s.rememberMeasurement(ctx, m)
		}
	}
}

func (s *Service) rememberMeasurement(ctx context.Context, m sqlite.ReleaseMeasurement) {
	if err := s.db.RecordReleaseMeasurement(ctx, m); err != nil {
		s.log.Warn("could not remember what a release measured", "release", m.ReleaseKey, "item", m.MediaItemID, "err", err)
	}
}
