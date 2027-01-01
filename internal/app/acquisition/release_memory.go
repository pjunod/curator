package acquisition

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/decision"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/parser"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// releaseMemory is what one title's releases were measured to be, and which
// of them have been imported to no further use (ADR 0031 §11). Every
// automatic decision reads a release through it, so what a search or a
// download learned outlives it and a name never argues with it again.
type releaseMemory struct {
	facts    map[releaseMemoryKey]releaseFacts
	outcomes map[releaseOutcomeKey]string // the standing it had nothing to add to
	short    map[releaseMemoryKey]int     // downloads in which a post arrived cut short
	// aim is the one episode a search is for when it takes a whole season to
	// get it (a binge plan's pack): a pack short of that episode is no use.
	aim domain.Wantable
}

// shortPostLimit is how many downloads of one post may arrive cut short before
// automation leaves it alone. One can be a transfer that stopped; the same post
// again is a post that was never whole.
const shortPostLimit = 2

// CodeCutShort refuses an indexer post that keeps arriving cut short.
const CodeCutShort = "cut_short"

type releaseOutcomeKey struct {
	copyID          int64
	release, post   string // post "" = the release name
	season, episode int
}

// releaseFacts are the measured facts that outrank a name. The resolution is
// an import's, 0 when only a probe looked; the source is that of a file still
// held from the release, "" when there is none. An unknown tier says nothing.
type releaseFacts struct {
	tier       hdr.Tier
	resolution int
	source     quality.Source
}

// over puts the facts in place of what the name claims.
func (f releaseFacts) over(r decision.Release) decision.Release {
	if f.tier != hdr.TierUnknown {
		r.HDR = hdr.Measure(f.tier)
	}
	if f.source != "" {
		r.Quality.Source = f.source
	}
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
// that holds the indexer's API key. A post without a GUID is told from
// another by a digest of the URL's host and path.
func postKey(r ports.Release) string {
	id := r.GUID
	if id == "" {
		if u, err := url.Parse(r.DownloadURL); err == nil {
			id = digest(u.Host + u.Path)
		}
	}
	return r.Indexer + "\x00" + id + "\x00" + strconv.FormatInt(r.Size, 10)
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

// downloadRelease is the indexer post a download is grabbed from.
func downloadRelease(dl sqlite.Download, downloadURL string) ports.Release {
	return ports.Release{Title: dl.ReleaseTitle, DownloadURL: downloadURL, Indexer: dl.Indexer, IndexerID: dl.SourceIndexerID, GUID: dl.SourceGUID, Size: dl.Size}
}

func (s *Service) releaseMemory(ctx context.Context, itemID int64) (releaseMemory, error) {
	rows, err := s.db.ReleaseMeasurements(ctx, itemID)
	if err != nil {
		return releaseMemory{}, err
	}
	outcomes, err := s.db.ReleaseOutcomes(ctx, itemID)
	if err != nil {
		return releaseMemory{}, err
	}
	short, err := s.db.ShortDeliveries(ctx, itemID)
	if err != nil {
		return releaseMemory{}, err
	}
	held, err := s.db.DeliveredFiles(ctx, itemID)
	if err != nil {
		return releaseMemory{}, err
	}
	m := releaseMemory{facts: make(map[releaseMemoryKey]releaseFacts, len(rows)), outcomes: make(map[releaseOutcomeKey]string, len(outcomes)),
		short: make(map[releaseMemoryKey]int, len(short))}
	for _, d := range short {
		m.short[releaseMemoryKey{d.ReleaseKey, d.PostKey, d.Season, d.Episode}] = d.Downloads
	}
	for _, r := range rows {
		m.facts[releaseMemoryKey{r.ReleaseKey, r.PostKey, r.Season, r.Episode}] = releaseFacts{tier: r.Tier, resolution: r.Resolution}
	}
	// A file still held from a release is the best witness to what the release
	// delivers, and the only one for an import from before this memory was
	// kept. Judged as that file, the release can never improve on it. A file
	// that refutes itself, or that nothing could read, is no witness: another
	// post of the release may be whole.
	for _, d := range held {
		f := d.File
		if !f.Known || !f.Info.Measured() || f.Provenance == mediainfo.ProvenanceFailed || f.Provenance == mediainfo.ProvenanceImplausible {
			continue
		}
		key := releaseMemoryKey{release: normalizeRelease(d.Release), season: d.Season, episode: d.Episode}
		facts := releaseFacts{tier: f.HDROf(), resolution: f.Quality.Resolution}
		if facts.tier == hdr.TierUnknown {
			facts.tier = m.facts[key].tier
		}
		if f.Quality.Source != quality.SourceUnknown {
			facts.source = f.Quality.Source
		}
		m.facts[key] = facts
	}
	for _, o := range outcomes {
		m.outcomes[releaseOutcomeKey{o.CopyID, o.ReleaseKey, o.PostKey, o.Season, o.Episode}] = o.Standing
	}
	return m, nil
}

// decide is the decision engine's verdict on a release seen through the
// memory: a release already imported for exactly this state of the library
// and the profile has nothing more to give, whatever its name says, and a post
// that keeps arriving cut short has nothing to give at all.
func (m releaseMemory) decide(rel decision.Release, r ports.Release, w domain.Wantable, profile quality.Profile) decision.Decision {
	d := decision.Decide(rel, w, profile)
	if !d.Accepted && !d.Measurable {
		return d
	}
	if m.cutShort(r, w) || m.aim != nil && m.cutShort(r, m.aim) {
		return decision.Decision{Rejections: []decision.Rejection{{Code: CodeCutShort,
			Reason: "this post has arrived cut short every time it was downloaded; another post of the release may be whole"}}}
	}
	if m.spent(r, w, profile) {
		return decision.Decision{Rejections: []decision.Rejection{{Code: decision.CodeNotAnUpgrade,
			Reason: "this release was already imported here and gained nothing, and neither the library nor the profile has changed since"}}}
	}
	return d
}

func (m releaseMemory) spent(r ports.Release, w domain.Wantable, profile quality.Profile) bool {
	key := releaseOutcomeKey{copyID: domain.WantableCopy(w), release: normalizeRelease(r.Title), season: sqlite.WholeRelease, episode: sqlite.WholeRelease}
	switch t := w.(type) {
	case domain.MovieWantable:
	case domain.EpisodeWantable:
		key.season, key.episode = t.Season, t.Episode
	case domain.SeasonWantable:
		// A pack is spent only when it is for every episode it would serve.
		for _, e := range t.Episodes {
			if !m.spent(r, e, profile) && !m.cutShort(r, e) {
				return false
			}
		}
		return len(t.Episodes) > 0
	default:
		return false
	}
	byName, named := m.outcomes[key]
	key.post = outcomePost(r)
	byPost, posted := m.outcomes[key]
	if !named && !posted {
		return false
	}
	now := standing(w, profile)
	return named && byName == now || posted && byPost == now
}

// cutShort reports whether a post has delivered a wantable cut short too often
// to be fetched again. A pack is refused so only when that holds for every
// episode it would serve.
func (m releaseMemory) cutShort(r ports.Release, w domain.Wantable) bool {
	key := releaseMemoryKey{release: normalizeRelease(r.Title), post: shortPost(r), season: sqlite.WholeRelease, episode: sqlite.WholeRelease}
	switch t := w.(type) {
	case domain.MovieWantable:
	case domain.EpisodeWantable:
		key.season, key.episode = t.Season, t.Episode
	case domain.SeasonWantable:
		for _, e := range t.Episodes {
			if !m.cutShort(r, e) {
				return false
			}
		}
		return len(t.Episodes) > 0
	default:
		return false
	}
	return m.short[key] >= shortPostLimit
}

// shortPost names the indexer post a cut-short delivery speaks for. Without a
// GUID the indexer's posts of one release name cannot be told apart once
// downloaded, and they stand together; another indexer's stay open.
func shortPost(r ports.Release) string { return r.Indexer + "\x00" + r.GUID }

// outcomePost names the indexer post an outcome speaks for. The size is left
// out: a download's follows what its client reports. Without a GUID the post
// cannot be told from another once downloaded, and the name stands for it.
func outcomePost(r ports.Release) string {
	if r.GUID == "" {
		return ""
	}
	return r.Indexer + "\x00" + r.GUID
}

// standing digests what a release is judged against: the file held, as it was
// measured, and the profile's rules about it.
func standing(w domain.Wantable, profile quality.Profile) string {
	profile.ID, profile.Name, profile.DownloadPriority, profile.Preflight = 0, "", 0, quality.Preflight{}
	have, known := w.CurrentQuality()
	raw, _ := json.Marshal(struct {
		Known, Verified bool
		Have            quality.Quality
		Audio           quality.Audio
		HDR             hdr.Tier
		Profile         quality.Profile
	}{known, w.SourceVerified(), have, w.AudioLanguages(), w.CurrentHDR(), profile})
	return digest(string(raw))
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
			got, ok := m.facts[key]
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
	facts, ok := m.facts[key]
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
	if facts, ok := m.facts[releaseMemoryKey{normalizeRelease(r.Title), postKey(r), sqlite.WholeRelease, sqlite.WholeRelease}]; ok {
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
		PostKey: postKey(r), Season: sqlite.WholeRelease, Episode: sqlite.WholeRelease, Tier: ev.Tier, Codec: ev.codec})
}

// delivery is one file an import judged.
type delivery struct {
	season   int
	episodes []int // empty for a movie
	info     mediainfo.Info
	size     int64
	placed   bool // the library took it
	noGain   bool // refused on what it is (importNoGainf)
	short    bool // refused because bytes it declares never arrived
}

// rememberDelivery keeps what an indexer release delivered, once its import
// is over: what the files measured, and that the release has no more to give
// the library as it now stands. Both hold whether or not the library took the
// file: one refused as no improvement is exactly the one that must not be
// fetched again. A file with no indexer behind it names a folder, not a
// release, and teaches nothing. A file cut short says nothing about the release
// either; it is counted against its post alone.
func (s *Service) rememberDelivery(ctx context.Context, item domain.MediaItem, copyID int64, dl sqlite.Download, profile quality.Profile, files []delivery) {
	if dl.Indexer == "" || dl.ReleaseTitle == "" || (item.Kind != domain.KindMovie && item.Kind != domain.KindSeries) {
		return
	}
	// A cancelled import still learned what it judged.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	type slot struct{ season, episode int }
	slots := func(f delivery) []slot {
		if item.Kind == domain.KindMovie {
			return []slot{{sqlite.WholeRelease, sqlite.WholeRelease}}
		}
		var out []slot
		for _, e := range f.episodes {
			out = append(out, slot{f.season, e})
		}
		return out
	}
	release := normalizeRelease(dl.ReleaseTitle)
	// The largest file is the picture; an extra beside it speaks for nothing.
	files = slices.Clone(files)
	arrived := map[slot]bool{} // whether each episode's file came whole
	unnamed := false
	for _, f := range files {
		at := slots(f)
		unnamed = unnamed || f.short && len(at) == 0
		for _, at := range at {
			arrived[at] = arrived[at] || !f.short
		}
	}
	if unnamed {
		// A short file that does not say which episode it is counts for every
		// one the download was for and did not deliver.
		for _, want := range grabbedFor(dl.WantableIDs, item) {
			at := slot{want.season, want.episodes[0]}
			if _, seen := arrived[at]; !seen {
				arrived[at] = false
			}
		}
	}
	for at, whole := range arrived {
		s.rememberArrival(ctx, sqlite.ShortDelivery{MediaItemID: item.ID, ReleaseKey: release,
			PostKey: shortPost(downloadRelease(dl, "")), Season: at.season, Episode: at.episode}, dl.GenerationKey, whole)
	}
	files = slices.DeleteFunc(files, func(f delivery) bool { return f.short })
	slices.SortStableFunc(files, func(a, b delivery) int { return cmp.Compare(b.size, a.size) })
	type outcome struct {
		slot
		post string
	}
	seen, judged := map[slot]bool{}, map[outcome]bool{}
	post := outcomePost(downloadRelease(dl, ""))
	for _, f := range files {
		// A file that refutes itself or the title's runtime, or that was
		// refused unread, does not say what the release's picture is, only
		// that this post delivers no use: the same release from another post
		// may be whole.
		_, implausible := mediainfo.Check(f.info, item.RuntimeOf(func(e domain.Episode) bool {
			return e.SeasonNumber == f.season && slices.Contains(f.episodes, e.EpisodeNumber)
		}))
		postOnly := implausible || (f.noGain && !f.info.Measured())
		for _, at := range slots(f) {
			// A file of two episodes refused for one is refused for both: it
			// cannot be split, so a pack must not be fetched again for the other.
			switch {
			case postOnly && (f.placed || f.noGain):
				judged[outcome{at, post}] = true
			case f.placed || f.noGain:
				judged[outcome{at, ""}] = true
			}
			if seen[at] {
				continue
			}
			seen[at] = true
			if f.info.Measured() && !implausible {
				s.rememberMeasurement(ctx, sqlite.ReleaseMeasurement{MediaItemID: item.ID, ReleaseKey: release,
					Season: at.season, Episode: at.episode, Tier: f.info.HDRTier(), Resolution: f.info.ResolutionTier(), Codec: f.info.Video.Codec})
			}
		}
	}
	var cp *domain.MediaCopy
	if copyID != 0 {
		c, err := s.db.GetMediaCopy(ctx, item.ID, copyID)
		if err != nil {
			s.log.Warn("could not remember what a release gained", "release", dl.ReleaseTitle, "item", item.ID, "err", err)
			return
		}
		cp = &c
	}
	for at := range judged {
		w, err := s.targetCopy(ctx, item, max(at.season, 0), max(at.episode, 0), cp)
		if err == nil {
			err = s.db.RecordReleaseOutcome(ctx, sqlite.ReleaseOutcome{MediaItemID: item.ID, CopyID: copyID, ReleaseKey: release, PostKey: at.post,
				Season: at.season, Episode: at.episode, Standing: standing(w, profile)})
		}
		if err != nil {
			s.log.Warn("could not remember what a release gained", "release", dl.ReleaseTitle, "item", item.ID, "err", err)
		}
	}
}

// grabbedFor lists the episodes a download was grabbed for, one each: those it
// names, and every episode of a season it names.
func grabbedFor(wantables []string, item domain.MediaItem) []delivery {
	var out []delivery
	for _, id := range wantables {
		var itemID, season, episode, copyID int64
		if parseEpisodeWantable(id, &itemID, &season, &episode, &copyID) && itemID == item.ID {
			out = append(out, delivery{season: int(season), episodes: []int{int(episode)}})
			continue
		}
		if !parseSeasonWantable(id, &itemID, &season, &copyID) || itemID != item.ID {
			continue
		}
		for _, s := range item.Seasons {
			for _, e := range s.Episodes {
				if s.Number == int(season) {
					out = append(out, delivery{season: s.Number, episodes: []int{e.EpisodeNumber}})
				}
			}
		}
	}
	return out
}

// rememberArrival counts a cut-short delivery against its post, or clears the
// count once the post has delivered the whole file.
func (s *Service) rememberArrival(ctx context.Context, d sqlite.ShortDelivery, downloadKey string, whole bool) {
	var err error
	if whole {
		err = s.db.ForgetShortDeliveries(ctx, d)
	} else {
		err = s.db.RecordShortDelivery(ctx, d, downloadKey)
	}
	if err != nil {
		s.log.Warn("could not remember whether a post arrived whole", "release", d.ReleaseKey, "item", d.MediaItemID, "err", err)
	}
}

func (s *Service) rememberMeasurement(ctx context.Context, m sqlite.ReleaseMeasurement) {
	if err := s.db.RecordReleaseMeasurement(ctx, m); err != nil {
		s.log.Warn("could not remember what a release measured", "release", m.ReleaseKey, "item", m.MediaItemID, "err", err)
	}
}
