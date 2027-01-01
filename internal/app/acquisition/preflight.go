package acquisition

import (
	"context"
	"errors"
	"io"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/acquisitionplan"
	"github.com/pjunod/monarr/internal/domain/decision"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/parser"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/ports"
)

// Pre-flight probing (ADR 0031 §6): before a release is grabbed, Runner reads
// the head of its main file and Curator measures those bytes with the same
// prober it runs on imported files. The measurement replaces the name's HDR
// claim in the decision and the ranking; a release Runner cannot peek at
// keeps its claim and ranks below every measured one of the same tier.

// preflightConcurrency bounds how many probes run at once: each is a handful
// of NNTP articles, and Runner shares its servers with real downloads.
const preflightConcurrency = 3

// preflightTimeout bounds the whole pre-flight pass of one search.
const preflightTimeout = 2 * time.Minute

// probeCacheTTL is how long a probe's answer about a release stands. A post
// does not change, so a measurement or a release-attributable refusal is
// reused: an item searched every few hours does not fetch the same NZBs from
// the indexer and read the same articles again. Failures (Runner or the
// network did not answer) are never cached.
const (
	probeCacheTTL = 24 * time.Hour
	probeCacheMax = 4096
)

// probeCache remembers what pre-flight learned about a release, keyed by the
// release itself: indexer, GUID, title, size, and the download URL's host and
// path. The URL's query is left out (it carries the indexer's API key and
// can change between searches); the path is kept because some indexers send
// no GUID, and two posts can share a title and size.
type probeCache struct {
	mu      sync.Mutex
	entries map[string]probeCacheEntry
	// failed is when a release's probe last said nothing about the release: no
	// answer, or a head nobody could read. It is asked again, after the ones not asked yet:
	// a post that always times out must not hold a slot from the rest.
	failed map[string]time.Time
}

type probeCacheEntry struct {
	ev *ProbeEvidence
	at time.Time
}

func probeKey(r ports.Release) string {
	where := r.DownloadURL
	if u, err := url.Parse(r.DownloadURL); err == nil {
		where = u.Host + u.Path
	}
	return r.Indexer + "\x00" + r.GUID + "\x00" + r.Title + "\x00" + strconv.FormatInt(r.Size, 10) + "\x00" + where
}

func (c *probeCache) get(r ports.Release, now time.Time) *ProbeEvidence {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[probeKey(r)]
	if !ok || now.Sub(e.at) > probeCacheTTL {
		return nil
	}
	return e.ev
}

func (c *probeCache) put(r ports.Release, ev *ProbeEvidence, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !ev.measured() && !ev.aboutRelease() {
		if c.failed == nil || len(c.failed) >= probeCacheMax {
			c.failed = map[string]time.Time{}
		}
		c.failed[probeKey(r)] = now
		return
	}
	delete(c.failed, probeKey(r))
	if c.entries == nil {
		c.entries = map[string]probeCacheEntry{}
	}
	if len(c.entries) >= probeCacheMax {
		for k, e := range c.entries {
			if now.Sub(e.at) > probeCacheTTL || len(c.entries) >= probeCacheMax {
				delete(c.entries, k)
			}
		}
	}
	c.entries[probeKey(r)] = probeCacheEntry{ev: ev, at: now}
}

// order arranges ranked releases for probing and says how many of them to
// probe: those whose answer is already here, which cost no slot, then the best
// top of the rest, with the ones that recently did not answer last. It returns
// indexes into rs, and how many of them were already answered.
func (c *probeCache) order(rs []ports.Release, top int, now time.Time) (order []int, answered, picks int) {
	var fresh, failed []int
	for i, r := range rs {
		if c.get(r, now) != nil {
			order = append(order, i)
			continue
		}
		c.mu.Lock()
		at, ok := c.failed[probeKey(r)]
		c.mu.Unlock()
		if ok && now.Sub(at) <= probeCacheTTL {
			failed = append(failed, i)
		} else {
			fresh = append(fresh, i)
		}
	}
	answered = len(order)
	order = slices.Concat(order, fresh, failed)
	return order, answered, min(answered+top, len(order))
}

// ProbeEvidence is what a pre-flight probe found, for the decision and for
// the evidence panel the search list shows.
type ProbeEvidence struct {
	codec string // the measured video codec, kept with the measurement
	// Status is "measured", "unavailable" (Runner said why it could not
	// read the head) or "failed" (Runner or the network did not answer).
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
	// What Runner read.
	File     string   `json:"file,omitempty"`
	Path     []string `json:"path,omitempty"`
	Articles int      `json:"articles,omitempty"`
	Missing  int      `json:"missing,omitempty"`
	Bytes    int      `json:"bytes,omitempty"`
	Millis   int64    `json:"millis,omitempty"`
	// What the bytes measured.
	Container string              `json:"container,omitempty"`
	Facts     string              `json:"facts,omitempty"`
	Tier      hdr.Tier            `json:"tier,omitempty"`
	DoVi      *mediainfo.DoViInfo `json:"dovi,omitempty"`
}

// Probe statuses.
const (
	ProbeMeasured    = "measured"
	ProbeUnavailable = "unavailable"
	ProbeFailed      = "failed"
)

// measured reports whether the probe produced an HDR measurement.
func (e *ProbeEvidence) measured() bool { return e != nil && e.Status == ProbeMeasured }

// aboutRelease reports whether an unmeasured probe says something about the
// release itself: it is encrypted, compressed, incomplete or holds no media.
// Only that can refuse it under SkipUnreadable. "unreadable" (which Runner
// also uses when no news server answered), a timeout, a Runner error or a
// cancelled pass is about the path to the release, and a release is never
// refused for it: with no working probe, search behaves as it did without
// one (ADR 0031 §6).
func (e *ProbeEvidence) aboutRelease() bool {
	if e == nil || e.Status != ProbeUnavailable {
		return false
	}
	switch e.Reason {
	case ports.ProbeEncrypted, ports.ProbeCompressed, ports.ProbeMissingArticles, ports.ProbeNoMedia:
		return true
	}
	return false
}

// answered reports whether the probe said anything about the release: it
// measured it, or Runner said why it could not be read. No answer (Runner or
// the network failed, or the pass ran out of time) says only that nobody
// looked yet.
func (e *ProbeEvidence) answered() bool { return e != nil && e.Status != ProbeFailed }

// unprovenRejection holds back an upgrade that rests on the HDR a release
// names (decision.HDRUnproven) when a probe could settle it but has not yet.
// The file on disk stays, and the next search measures the release.
func unprovenRejection(p parser.Parsed) decision.Rejection {
	claim := "its name does not say what HDR it carries"
	if t := p.HDR.Tier(); t != hdr.TierUnknown {
		claim = "named " + t.Label()
	}
	return decision.Rejection{Code: decision.CodeHDRUnmeasured,
		Reason: claim + "; it is an upgrade only if that is so, and it has not been measured yet"}
}

// refusesUnder reports whether a probe result refuses its release under the
// profile.
func (e *ProbeEvidence) refusesUnder(p quality.Profile) bool {
	return p.Preflight.SkipUnreadable && e.aboutRelease()
}

// releaseProber returns the client pre-flight probes go through: the first
// enabled usenet client that can probe. A client that cannot (SABnzbd, or a
// Runner too old to advertise release-probe-v1) is passed over rather than
// ending the search: the probe only reads, so it need not be the client a
// grab would use.
func (s *Service) releaseProber(ctx context.Context) (ports.ReleaseProber, bool) {
	clients, err := s.db.ListDownloadClients(ctx)
	if err != nil {
		return nil, false
	}
	for _, cfg := range clients {
		if !cfg.Enabled || protocolOfClient(cfg.Type) != ports.ProtocolUsenet {
			continue
		}
		prober, ok := s.newClient(cfg).(ports.ReleaseProber)
		if !ok {
			continue
		}
		if supported, err := prober.SupportsReleaseProbe(ctx); err != nil || !supported {
			continue
		}
		return prober, true
	}
	return nil, false
}

// probeReleases probes each release, concurrently and bounded, and returns
// the evidence in the same order. A nil entry means the release was not
// probed (not usenet).
// Every measurement is remembered for the title (ADR 0031 §11).
func (s *Service) probeReleases(parent context.Context, prober ports.ReleaseProber, itemID int64, releases []ports.Release, maxBytes int64) []*ProbeEvidence {
	out := make([]*ProbeEvidence, len(releases))
	ctx, cancel := context.WithTimeout(parent, preflightTimeout)
	defer cancel()
	sem := make(chan struct{}, preflightConcurrency)
	var wg sync.WaitGroup
	for i, r := range releases {
		if r.Protocol != ports.ProtocolUsenet || r.DownloadURL == "" {
			continue
		}
		if ev := s.probes.get(r, time.Now()); ev != nil {
			out[i] = ev
			continue
		}
		wg.Add(1)
		go func(i int, r ports.Release) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return // the pass ran out of time: not probed, not refused
			}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			started := time.Now()
			head, err := prober.ProbeRelease(ctx, r.DownloadURL, maxBytes)
			ev := evidenceOf(head, err)
			ev.Millis = time.Since(started).Milliseconds()
			s.probes.put(r, ev, time.Now())
			out[i] = ev
			s.log.Debug("preflight: probed", "release", r.Title, "status", ev.Status,
				"reason", ev.Reason, "tier", string(ev.Tier), "bytes", ev.Bytes)
		}(i, r)
	}
	wg.Wait()
	for i, ev := range out {
		s.rememberProbe(parent, itemID, releases[i], ev)
	}
	return out
}

// evidenceOf measures what Runner returned.
func evidenceOf(head ports.ReleaseHead, err error) *ProbeEvidence {
	var refusal *ports.ProbeRefusal
	switch {
	case errors.As(err, &refusal):
		return &ProbeEvidence{Status: ProbeUnavailable, Reason: refusal.Reason, Detail: refusal.Detail}
	case err != nil:
		return &ProbeEvidence{Status: ProbeFailed, Detail: err.Error()}
	}
	ev := &ProbeEvidence{File: head.File, Path: head.Path, Articles: head.Articles,
		Missing: head.Missing, Bytes: len(head.Bytes)}
	size := head.FileSize
	if size < int64(len(head.Bytes)) {
		size = int64(len(head.Bytes))
	}
	info, _ := mediainfo.Probe(headReader(head.Bytes), size)
	if !info.Measured() {
		ev.Status, ev.Reason = ProbeUnavailable, ports.ProbeUnreadable
		ev.Detail = "the head Runner read does not parse as a video container"
		return ev
	}
	ev.Status = ProbeMeasured
	ev.Container = info.Container
	ev.Facts = info.Summary()
	ev.Tier = info.HDRTier()
	if info.Video != nil {
		ev.DoVi, ev.codec = info.Video.DoVi, info.Video.Codec
	}
	return ev
}

// headReader serves the bytes Runner read as the start of a file whose rest
// is absent: reads past the head end early, which the probers treat as
// "could not tell", never as an error about the file.
type headReader []byte

func (h headReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off >= int64(len(h)) {
		return 0, io.EOF
	}
	n := copy(p, h[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// discMasterNote is the warning a profile 7 remux gets when the title's disc
// is known to be FEL and this release measured MEL (ADR 0031 §6).
func discMasterNote(discEL string, ev *ProbeEvidence) string {
	if !ev.measured() || discEL != hdr.ELFEL || ev.Tier != hdr.TierDVP7MEL {
		return ""
	}
	return "this title's disc carries a full enhancement layer (FEL); this release measures MEL, so it is a different master"
}

// recordDiscMaster stores what a probe showed about the title's disc.
func (s *Service) recordDiscMaster(ctx context.Context, itemID int64, ev *ProbeEvidence) {
	if !ev.measured() {
		return
	}
	el := ""
	switch ev.Tier {
	case hdr.TierDVP7FEL:
		el = hdr.ELFEL
	case hdr.TierDVP7MEL:
		el = hdr.ELMEL
	}
	if el == "" {
		return
	}
	if err := s.db.RecordDiscEnhancementLayer(ctx, itemID, el); err != nil {
		s.log.Warn("preflight: could not record the disc master", "item", itemID, "err", err)
	}
}

// preflightCandidates probes the best-ranked candidates of an interactive
// search (out is already sorted) and re-decides them on the measurement:
// the accepted ones, and those refused only because their name cannot be
// sure of an HDR upgrade (Candidate.measurable). A measurable release the
// probe could not measure keeps its refusal.
func (s *Service) preflightCandidates(ctx context.Context, out []Candidate, item domain.MediaItem,
	target domain.Wantable, profile quality.Profile, memory releaseMemory, top int, bytes int64) {
	prober, ok := s.releaseProber(ctx)
	if !ok {
		return
	}
	var could []int
	var releases []ports.Release
	for i := range out {
		if out[i].Release.Protocol != ports.ProtocolUsenet {
			continue
		}
		out[i].unasked = true
		if out[i].Accepted || out[i].measurable {
			could, releases = append(could, i), append(releases, out[i].Release)
		}
	}
	order, _, n := s.probes.order(releases, top, time.Now())
	picked := make([]int, n)
	for k, at := range order[:n] {
		picked[k] = could[at]
	}
	releases = make([]ports.Release, n)
	for k, i := range picked {
		releases[k] = out[i].Release
	}
	evidence := s.probeReleases(ctx, prober, item.ID, releases, bytes)
	for k, i := range picked {
		ev := evidence[k]
		if ev == nil {
			continue
		}
		c := &out[i]
		c.Probe, c.unasked = ev, !ev.answered()
		// Only a release that is this title can say what its disc is.
		if c.Match.Matched {
			s.recordDiscMaster(ctx, item.ID, ev)
		}
		if note := discMasterNote(item.DiscEL, ev); note != "" {
			c.Warning = joinWarning(c.Warning, note)
		}
		if ev.measured() {
			rel := memory.judgeProbed(c.Release, c.parsed, target, ev)
			if rel.HDR.Tier == ev.Tier {
				m := measuredHDR(ev)
				c.MeasuredHDR = &m
			}
			d := memory.decide(rel, c.Release, target, profile)
			c.Accepted, c.IsUpgrade, c.Rejections, c.measurable, c.unproven = d.Accepted, d.IsUpgrade, d.Rejections, false, d.HDRUnproven
			continue
		}
		if c.Accepted && ev.refusesUnder(profile) {
			c.Accepted, c.IsUpgrade = false, false
			c.Rejections = append(c.Rejections, decision.Rejection{Code: CodeProbeUnreadable, Reason: unreadableReason(ev)})
		}
	}
}

// CodeProbeUnreadable refuses a release whose head could not be read, under
// a profile that asks to skip those rather than rank them by name.
const CodeProbeUnreadable = "probe_unreadable"

func unreadableReason(ev *ProbeEvidence) string {
	why := ev.Reason
	if why == "" {
		why = ev.Detail
	}
	return "could not measure the release before grabbing (" + why + ") and the profile skips those"
}

// measuredRelease is the decision engine's view of a probed release: the
// name's quality and languages, the measured HDR.
func measuredRelease(p parser.Parsed, ev *ProbeEvidence) decision.Release {
	r := releaseOf(p)
	r.HDR = hdr.Measure(ev.Tier)
	return r
}

func measuredHDR(ev *ProbeEvidence) CandidateHDR {
	c := CandidateHDR{Tier: ev.Tier, Label: ev.Tier.Label(), Measured: true}
	if ev.DoVi != nil {
		c.DVProfile, c.ELType = ev.DoVi.Profile, ev.DoVi.ELType
		c.Label = ev.DoVi.Label()
	}
	return c
}

func joinWarning(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// preflightOne is pre-flight for a grab that does not go through a search
// ranking (RSS): when the profile asks for measurement and the name's HDR is
// not sure, the release is probed and decided on what it measures. name is
// the decision on the release's name, accepted or Measurable. It reports
// whether the grab may go ahead and, when it may not, why. A probe that could
// not run leaves the release to its name, as search does: an accepted name
// is grabbed, and a measurable one keeps its refusal. An upgrade that rests on
// the named HDR (HDRUnproven) waits for a probe that answers.
func (s *Service) preflightOne(ctx context.Context, w domain.Wantable, profile quality.Profile,
	r ports.Release, p parser.Parsed, name decision.Decision) (bool, decision.Rejection) {
	onName := func() (bool, decision.Rejection) {
		if name.Accepted || len(name.Rejections) == 0 {
			return name.Accepted, decision.Rejection{}
		}
		return false, name.Rejections[0]
	}
	_, bytes, ok := profile.Probes()
	// A sure name needs no probe unless the decision waits on one: leaving
	// SDR at a lower source takes a measurement whatever the name states.
	if !ok || r.Protocol != ports.ProtocolUsenet || (hdr.Claimed(p.HDR).Sure() && !name.Measurable && !name.HDRUnproven) {
		return onName()
	}
	prober, ok := s.releaseProber(ctx)
	if !ok {
		return onName()
	}
	ev := s.probeReleases(ctx, prober, w.MediaItemID(), []ports.Release{r}, bytes)[0]
	if name.HDRUnproven && !ev.answered() {
		return false, unprovenRejection(p)
	}
	if ev == nil {
		return onName()
	}
	if !ev.refusesUnder(profile) && !ev.measured() {
		return onName()
	}
	if ev.refusesUnder(profile) {
		return false, decision.Rejection{Code: CodeProbeUnreadable, Reason: unreadableReason(ev)}
	}
	s.recordDiscMaster(ctx, w.MediaItemID(), ev)
	if d := decision.Decide(measuredRelease(p, ev), w, profile); !d.Accepted {
		if len(d.Rejections) > 0 {
			return false, d.Rejections[0]
		}
		return false, decision.Rejection{Code: decision.CodeHDRRejected, Reason: "declined on the measured HDR"}
	}
	return true, decision.Rejection{}
}

// preflightPlan measures the best few usenet candidates of a season plan
// whose names do not state their HDR, or that some episode takes only on a
// measurement, and returns the candidates with the
// measurement in their preference (or without those the measurement or a
// release-attributable refusal rules out). unsure lists the episodes a
// candidate is eligible for only on a measurement (decision.Measurable):
// a measured candidate keeps each only if the measurement accepts it for
// that episode (byEp), and an unmeasured one loses them all. unproven lists
// the episodes it is an upgrade for only if its named HDR is true
// (decision.HDRUnproven): they too stand on a measurement, and without one
// only when the release was asked and could not be read, or cannot be probed
// at all.
func (s *Service) preflightPlan(ctx context.Context, profile quality.Profile, cands []acquisitionplan.Candidate,
	releases map[acquisitionplan.CandidateKey]ports.Release, parsed map[acquisitionplan.CandidateKey]parser.Parsed,
	wants map[acquisitionplan.CandidateKey]domain.Wantable, unsure, unproven map[acquisitionplan.CandidateKey][]acquisitionplan.EpisodeKey,
	memory releaseMemory, byEp map[acquisitionplan.EpisodeKey]domain.EpisodeWantable, itemID int64) []acquisitionplan.Candidate {
	measured := map[acquisitionplan.CandidateKey]bool{}
	drop := map[int]bool{}
	waits := map[acquisitionplan.CandidateKey]bool{} // could be probed, and was not
	if top, bytes, ok := profile.Probes(); ok && len(cands) > 0 {
		var picked []int
		for i, c := range cands {
			if releases[c.Key].Protocol == ports.ProtocolUsenet && !c.Pref.HDRMeasured &&
				(!hdr.Claimed(parsed[c.Key].HDR).Sure() || len(unsure[c.Key]) > 0 || len(unproven[c.Key]) > 0) {
				picked = append(picked, i)
			}
		}
		prober, canProbe := s.releaseProber(ctx)
		if len(picked) > 0 && canProbe {
			sort.SliceStable(picked, func(a, b int) bool {
				// Candidates the plan can take on their name are measured
				// before those that could only add episodes on a measurement.
				ua, ub := len(unsure[cands[picked[a]].Key]) > 0, len(unsure[cands[picked[b]].Key]) > 0
				if ua != ub {
					return ub
				}
				x, y := cands[picked[a]].Pref, cands[picked[b]].Pref
				if x.Class != y.Class {
					return x.Class > y.Class
				}
				if x.QualityRank != y.QualityRank {
					return x.QualityRank > y.QualityRank
				}
				if x.HDRRank != y.HDRRank {
					return x.HDRRank < y.HDRRank
				}
				return x.FormatScore > y.FormatScore
			})
			for _, i := range picked {
				waits[cands[i].Key] = true
			}
			could := make([]ports.Release, len(picked))
			for k, i := range picked {
				could[k] = releases[cands[i].Key]
			}
			order, answered, n := s.probes.order(could, top, time.Now())
			ranked := make([]int, len(order))
			for k, at := range order {
				ranked[k] = picked[at]
			}
			picked = probePicks(cands, ranked, unproven, answered, n)
			rels := make([]ports.Release, len(picked))
			for k, i := range picked {
				rels[k] = releases[cands[i].Key]
			}
			evidence := s.probeReleases(ctx, prober, itemID, rels, bytes)
			for k, i := range picked {
				ev, c := evidence[k], &cands[i]
				waits[c.Key] = !ev.answered()
				judged := len(unsure[c.Key]) > 0 || len(unproven[c.Key]) > 0
				switch {
				case ev == nil:
				case len(unsure[c.Key]) == 0 && ev.refusesUnder(profile):
					drop[i] = true
				case ev.measured():
					s.recordDiscMaster(ctx, itemID, ev)
					r, p := releases[c.Key], parsed[c.Key]
					if !judged && !memory.decide(memory.judgeProbed(r, p, wants[c.Key], ev), r, wants[c.Key], profile).Accepted {
						drop[i] = true
						continue
					}
					if judged {
						// Judge each episode on what the release measured.
						kept := c.Eligible[:0]
						for _, k := range c.Eligible {
							if ep, ok := byEp[k]; ok && memory.decide(memory.judgeProbed(r, p, ep, ev), r, ep, profile).Accepted {
								kept = append(kept, k)
							}
						}
						c.Eligible = kept
						if len(kept) == 0 {
							drop[i] = true
							continue
						}
					}
					measured[c.Key] = true
					c.Pref.HDRRank, c.Pref.HDRMeasured = profile.HDRRank(ev.Tier), true
				}
			}
		}
	}
	// Eligibility the name could only suggest stands only on a measurement.
	for i := range cands {
		c := &cands[i]
		lost := unsure[c.Key]
		if waits[c.Key] {
			lost = slices.Concat(lost, unproven[c.Key])
		}
		if drop[i] || len(lost) == 0 || measured[c.Key] {
			continue
		}
		kept := c.Eligible[:0]
		for _, k := range c.Eligible {
			if !slices.Contains(lost, k) {
				kept = append(kept, k)
			}
		}
		c.Eligible = kept
		if len(kept) == 0 {
			drop[i] = true
		}
	}
	if len(drop) == 0 {
		return cands
	}
	kept := make([]acquisitionplan.Candidate, 0, len(cands)-len(drop))
	for i, c := range cands {
		if !drop[i] {
			kept = append(kept, c)
		}
	}
	return kept
}

// probePicks chooses which of the ranked candidates (probeCache.order) to
// probe: the first n, and for each episode none of those covers, the best
// release whose upgrade rests on its named HDR. The first answered ones cover
// nothing: asking again about them measures no episode. A season of single-episode releases would otherwise
// leave every episode past the first few waiting for a later search.
func probePicks(cands []acquisitionplan.Candidate, ranked []int,
	unproven map[acquisitionplan.CandidateKey][]acquisitionplan.EpisodeKey, answered, n int) []int {
	picks := slices.Clone(ranked[:n])
	covered := map[acquisitionplan.EpisodeKey]bool{}
	for _, i := range picks[answered:] {
		for _, e := range cands[i].Eligible {
			covered[e] = true
		}
	}
	for _, i := range ranked[len(picks):] {
		adds := false
		for _, e := range unproven[cands[i].Key] {
			adds = adds || !covered[e]
		}
		if !adds {
			continue
		}
		picks = append(picks, i)
		for _, e := range cands[i].Eligible {
			covered[e] = true
		}
	}
	return picks
}
