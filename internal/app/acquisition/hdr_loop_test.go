package acquisition

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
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

const (
	sdrHead   = "mkv-1080p-h264-ac3.mkv"
	hdr10Head = "mkv-2160p-hevc-hdr10-truehd.mkv"
)

func bestProfile() quality.Profile {
	p := fel()
	p.Target = quality.Quality{Source: quality.SourceBluray, Resolution: 2160}
	return p
}

// onDiskWeb gives the item (or the episodes) a WEB-DL file measured at a
// resolution and HDR.
func onDiskWeb(t *testing.T, db *sqlite.DB, itemID int64, resolution int, formats []string, eps ...int64) {
	t.Helper()
	ctx := context.Background()
	item, err := db.GetMediaItemFull(ctx, itemID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(item.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	width := map[int]int{1080: 1920, 2160: 3840}[resolution]
	put := func(name string, ep int64) {
		path := filepath.Join(item.Path, name)
		if err := os.WriteFile(path, []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		fileID, err := db.UpsertFile(ctx, itemID, 0, path, 7<<30)
		if err != nil {
			t.Fatal(err)
		}
		if ep != 0 {
			if err := db.ReplaceFileEpisodeLinks(ctx, fileID, []int64{ep}); err != nil {
				t.Fatal(err)
			}
		}
		info := mediainfo.Info{Container: mediainfo.ContainerMKV, DurationMS: 50 * 60 * 1000, BitrateKbps: 16000, ProberRevision: mediainfo.ProberRevision,
			Video: &mediainfo.VideoInfo{Codec: "hevc", Width: width, Height: resolution, BitDepth: 10, HDR: formats},
			Audio: []mediainfo.AudioInfo{{Codec: "eac3", Channels: 6, Language: "eng"}}}
		if err := db.SetFileMediaInfo(ctx, fileID, info, mediainfo.ProvenanceRelease, mediainfo.ConfidenceHigh, time.Now()); err != nil {
			t.Fatal(err)
		}
		if err := db.SetFileQualityFrom(ctx, fileID, quality.Quality{Source: quality.SourceWEBDL, Resolution: resolution},
			mediainfo.ProvenanceRelease, mediainfo.ConfidenceHigh); err != nil {
			t.Fatal(err)
		}
	}
	if len(eps) == 0 {
		put("Title.mkv", 0)
	}
	for i, ep := range eps {
		put(fmt.Sprintf("S02E%02d.mkv", i+1), ep)
	}
}

// loopSeason is the Beauty in Black report: eight aired episodes, each a
// WEB-DL 2160p file measured SDR, and for each a release named HDR.
func loopSeason(t *testing.T, client *probingClient, head string) (*Service, *sqlite.DB, int64) {
	t.Helper()
	var releases []ports.Release
	season := domain.Season{Number: 2, Monitored: true}
	client.heads = map[string]string{}
	for n := 1; n <= 8; n++ {
		url := fmt.Sprintf("nzb://%d", n)
		client.heads[url] = head
		releases = append(releases, ports.Release{Title: fmt.Sprintf("Loop.Show.S02E%02d.GERMAN.DL.HDR.2160p.WEB.h265-GRP", n),
			DownloadURL: url, GUID: url, Indexer: "idx", IndexerID: 1, Protocol: "usenet", Size: 2 << 30})
		season.Episodes = append(season.Episodes, domain.Episode{SeasonNumber: 2, EpisodeNumber: n, Title: "E", Monitored: true, AirDate: "2020-01-01"})
	}
	svc, db, _ := preflightSetup(t, releases, client, bestProfile())
	ctx := context.Background()
	id, err := db.CreateMediaItem(ctx, domain.MediaItem{Kind: domain.KindSeries, Title: "Loop Show", SortTitle: "loop show", Year: 2020,
		IDs: domain.ExternalIDs{TMDB: 77}, Monitored: true, QualityProfileID: 3, Path: filepath.Join(t.TempDir(), "Loop Show (2020)"),
		Seasons: []domain.Season{season}})
	if err != nil {
		t.Fatal(err)
	}
	item, err := db.GetMediaItemFull(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var eps []int64
	for _, e := range item.Seasons[0].Episodes {
		eps = append(eps, e.ID)
	}
	onDiskWeb(t, db, id, 2160, nil, eps...)
	return svc, db, id
}

func searchSeason(t *testing.T, svc *Service, db *sqlite.DB, id int64) {
	t.Helper()
	if _, err := db.W.ExecContext(context.Background(), `DELETE FROM jobs`); err != nil {
		t.Fatal(err)
	}
	if err := svc.enqueueSeason(context.Background(), id, 0, 2, "automatic", false); err != nil {
		t.Fatal(err)
	}
	runQueuedSeason(t, svc, db)
}

// A season release named HDR over an SDR file is measured before the plan
// takes it. Every episode is measured in one search, more than the profile's
// five probe slots, and a restart does not make Curator ask again.
func TestSeasonSearchNeverGrabsAnUpgradeThatMeasuresSDR(t *testing.T) {
	client := &probingClient{}
	svc, db, id := loopSeason(t, client, sdrHead)
	searchSeason(t, svc, db, id)
	if len(client.added) != 0 {
		t.Fatalf("grabbed %v; every release measures SDR, as the files on disk do", client.added)
	}
	if len(client.probed) != 8 {
		t.Fatalf("probed %v, want each episode's release once", client.probed)
	}
	svc.probes = probeCache{} // a restart
	searchSeason(t, svc, db, id)
	if len(client.added) != 0 || len(client.probed) != 8 {
		t.Fatalf("second search: grabbed %v, probed %d times; want the measurements remembered", client.added, len(client.probed))
	}
}

// The same season whose releases really are HDR10 is still upgraded.
func TestSeasonSearchTakesAnUpgradeThatMeasuresHDR(t *testing.T) {
	client := &probingClient{}
	svc, db, id := loopSeason(t, client, hdr10Head)
	searchSeason(t, svc, db, id)
	if len(client.added) != 8 {
		t.Fatalf("grabbed %v, want all eight measured HDR10 episodes", client.added)
	}
}

// A release only a measurement accepts (its name guesses the Dolby Vision
// profile) used to be admitted and then refused at dispatch, which judged the
// name alone.
func TestSeasonDispatchJudgesWhatWasMeasured(t *testing.T) {
	client := &probingClient{heads: map[string]string{}}
	svc, db, id := loopSeason(t, client, "mp4-64p-hevc-dv-p81.mp4")
	rels := []ports.Release{{Title: "Loop.Show.S02E01.DV.HDR.2160p.WEB.h265-DVG", DownloadURL: "nzb://1", GUID: "dv", Indexer: "idx", IndexerID: 1, Protocol: "usenet", Size: 2 << 30}}
	svc.newIndexer = func(ports.IndexerConfig) ports.Indexer { return fakeIndexer{releases: rels} }
	searchSeason(t, svc, db, id)
	if len(client.added) != 1 {
		t.Fatalf("grabbed %v, want the release measured DV P8", client.added)
	}
}

// failingProber answers no probe at all: Runner is there, but not answering.
type failingProber struct{ probingClient }

func (f *failingProber) ProbeRelease(context.Context, string, int64) (ports.ReleaseHead, error) {
	return ports.ReleaseHead{}, errors.New("runner did not answer")
}

// The single-title paths (automatic search and RSS) hold the same line: a
// title whose file measures SDR never takes an HDR name that measures SDR,
// waits when the probe did not answer, and takes a real HDR10 one.
func TestSingleGrabsMeasureANamedHDRUpgrade(t *testing.T) {
	ctx := context.Background()
	release := ports.Release{Title: "Title.2021.HDR.2160p.WEB.h265-GRP", DownloadURL: "nzb://a", GUID: "a", Indexer: "idx", IndexerID: 1, Protocol: "usenet", Size: 12 << 30}
	paths := map[string]func(*Service, int64) error{
		"search": func(s *Service, id int64) error { _, err := s.AutoSearchItem(ctx, id); return err },
		"rss":    func(s *Service, _ int64) error { return s.SyncRSS(ctx) },
	}
	for path, run := range paths {
		for _, tc := range []struct {
			name, head string
			failing    bool
			grabs      int
		}{{"measures SDR", sdrHead, false, 0}, {"measures HDR10", hdr10Head, false, 1}, {"probe did not answer", "", true, 0}} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				client := &probingClient{heads: map[string]string{"nzb://a": tc.head}}
				svc, db, id := preflightSetup(t, []ports.Release{release}, client, bestProfile())
				if tc.failing {
					svc.newClient = func(ports.ClientConfig) ports.DownloadClient { return &failingProber{probingClient{}} }
				}
				onDiskWeb(t, db, id, 2160, nil)
				if err := run(svc, id); err != nil {
					t.Fatal(err)
				}
				rows, err := db.ListRecentDownloads(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if len(rows) != tc.grabs {
					t.Fatalf("downloads = %d, want %d", len(rows), tc.grabs)
				}
			})
		}
	}
}

// Without a probe (a torrent) the name is all there is, so the release is
// taken once. What it delivered is then known: the import measures no better
// than the file here, and neither search nor RSS takes that name again.
func TestAnImportThatGainsNothingIsNotGrabbedAgain(t *testing.T) {
	for _, tc := range []struct {
		name, title, file string
		runtime           int // minutes; a file far short of it refutes itself
	}{
		{"claims HDR, delivers SDR", "Title.2021.HDR.1080p.WEB.h265-GRP", "", 0},
		{"claims 2160p, delivers 1080p", "Title.2021.2160p.WEB.h265-GRP", "", 0},
		{"claims BluRay, delivers WEB", "Title.2021.1080p.BluRay.x264-GRP", "Title.2021.1080p.WEB.x264-GRP", 0},
		{"delivers a runt", "Title.2021.1080p.BluRay.x264-GRP", "", 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			client := &probingClient{}
			release := ports.Release{Title: tc.title, DownloadURL: "magnet:a", GUID: "a", Indexer: "idx", IndexerID: 1, Protocol: "torrent", Seeders: 9, Size: 12 << 30}
			svc, db, id := preflightSetup(t, []ports.Release{release}, client, bestProfile())
			if _, err := db.AddDownloadClient(ctx, ports.ClientConfig{Type: "qbittorrent", Name: "qb", URL: "http://qb", Enabled: true}); err != nil {
				t.Fatal(err)
			}
			onDiskWeb(t, db, id, 1080, nil)
			if _, err := db.W.ExecContext(ctx, `UPDATE media_items SET runtime=?`, tc.runtime); err != nil {
				t.Fatal(err)
			}
			if tc.file == "" {
				tc.file = tc.title
			}
			if _, err := svc.AutoSearchItem(ctx, id); err != nil {
				t.Fatal(err)
			}
			if len(client.added) != 1 {
				t.Fatalf("first search grabbed %v, want the release taken on its name", client.added)
			}
			payload := filepath.Join(t.TempDir(), "p")
			if err := os.MkdirAll(payload, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(payload, tc.file+".mkv"), corpusFile(t, wholeCorpus1080), 0o644); err != nil {
				t.Fatal(err)
			}
			client.statuses = []ports.DownloadStatus{{Handle: "h1", Name: tc.title, State: ports.StateCompleted, Progress: 1, SavePath: payload}}
			if err := svc.RefreshQueue(ctx); err != nil {
				t.Fatal(err)
			}
			client.statuses = nil
			// Neither the cap on failed grabs nor the payload still waiting is
			// what stops this: both are gone once the download is.
			if _, err := db.W.ExecContext(ctx, `DELETE FROM downloads`); err != nil {
				t.Fatal(err)
			}
			svc.InvalidateWanted()
			if _, err := svc.AutoSearchItem(ctx, id); err != nil {
				t.Fatal(err)
			}
			if err := svc.SyncRSS(ctx); err != nil {
				t.Fatal(err)
			}
			if len(client.added) != 1 {
				t.Fatalf("grabbed %v; the same release was taken again after its import gained nothing", client.added)
			}
			cands, err := svc.Search(ctx, id, 0, 0)
			if err != nil || len(cands) != 1 || cands[0].Accepted {
				t.Fatalf("interactive search = %+v, %v; want it shown as no upgrade", cands, err)
			}
			if tc.name != "claims BluRay, delivers WEB" {
				return
			}
			// The verdict holds for the file it was made against. With that
			// file gone the release is worth having again.
			if _, err := db.W.ExecContext(ctx, `DELETE FROM media_files`); err != nil {
				t.Fatal(err)
			}
			if cands, err = svc.Search(ctx, id, 0, 0); err != nil || len(cands) != 1 || !cands[0].Accepted {
				t.Fatalf("with nothing on disk: %+v, %v; want the release accepted", cands, err)
			}
		})
	}
}

// One pack can carry HDR and SDR episodes, so an import speaks for its own
// episode, ahead of a probe of the pack's first file; a season is known only
// when its episodes agree.
func TestReleaseMemoryKeepsEpisodesApart(t *testing.T) {
	svc, db, id := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	pack := ports.Release{Title: "Test.Show.S01.HDR.2160p.WEB.h265-GRP", GUID: "g", Indexer: "idx", Size: 9}
	svc.rememberProbe(ctx, id, pack, &ProbeEvidence{Status: ProbeMeasured, Tier: hdr.TierHDR10})
	svc.rememberProbe(ctx, id, pack, &ProbeEvidence{Status: ProbeFailed})
	dl := sqlite.Download{ReleaseTitle: "Test Show S01 HDR 2160p WEB h265-GRP", Indexer: "other"}
	sdr := mediainfo.Info{Container: mediainfo.ContainerMKV, ProberRevision: mediainfo.ProberRevision, Video: &mediainfo.VideoInfo{Codec: "hevc", Width: 3840, Height: 2160}}
	item, err := db.GetMediaItemFull(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	svc.rememberDelivery(ctx, item, 0, dl, bestProfile(), []delivery{{season: 1, episodes: []int{1}, info: sdr, placed: true}})
	m, err := svc.releaseMemory(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	p := parser.Parse(pack.Title)
	e1 := domain.EpisodeWantable{Item: id, Season: 1, Episode: 1}
	e2 := domain.EpisodeWantable{Item: id, Season: 1, Episode: 2}
	if got := m.judge(pack, p, e1).HDR; got != hdr.Measure(hdr.TierSDR) {
		t.Errorf("imported episode judged %+v, want measured SDR", got)
	}
	if got := m.judgeProbed(pack, p, e1, &ProbeEvidence{Status: ProbeMeasured, Tier: hdr.TierHDR10}).HDR.Tier; got != hdr.TierSDR {
		t.Errorf("a probe overrode the import: %s", got)
	}
	if got := m.judge(pack, p, e2).HDR; got != hdr.Measure(hdr.TierHDR10) {
		t.Errorf("other episode judged %+v, want the probe's HDR10", got)
	}
	other := pack
	other.GUID = "another post"
	if got := m.judge(other, p, e2).HDR; got.Measured {
		t.Errorf("a probe of one post spoke for another: %+v", got)
	}
	season := domain.SeasonWantable{Item: id, Season: 1, Episodes: []domain.EpisodeWantable{e1, e2}}
	if got := m.judge(pack, p, season).HDR.Tier; got != hdr.TierSDR {
		t.Errorf("season judged %s, want its imported episode", got)
	}
	m.facts[releaseMemoryKey{normalizeRelease(pack.Title), "", 1, 2}] = releaseFacts{tier: hdr.TierHDR10, resolution: 2160}
	if _, known := m.imported(pack.Title, season); known {
		t.Error("a mixed season was given one tier")
	}
	// Measured by a prober that could not read Dolby Vision: not read any more.
	if _, err := db.W.ExecContext(ctx, `UPDATE release_measurements SET prober=1`); err != nil {
		t.Fatal(err)
	}
	if m, err := svc.releaseMemory(ctx, id); err != nil || len(m.facts) != 0 {
		t.Errorf("stale measurements read: %v, %v", m, err)
	}
}

func TestUnprovenRejectionNamesTheClaim(t *testing.T) {
	for _, title := range []string{"Title.2021.HDR.2160p.WEB-DL-A", "Title.2021.2160p.WEB-DL-A"} {
		if r := unprovenRejection(parser.Parse(title)); r.Code != decision.CodeHDRUnmeasured || r.Reason == "" {
			t.Errorf("%s: %+v", title, r)
		}
	}
}

// A Runner delivery ends as "nothing placed" rather than failed when the
// library already holds as good a file, so only what it measured can stop the
// next grab. The delivery path remembers it like any other import.
func TestARunnerDeliveryIsRemembered(t *testing.T) {
	f := setupV2(t, nil)
	body := map[string]string{epOne + ".mkv": string(corpusFile(t, wholeCorpus1080))}
	for i, gen := range []string{"one", "two"} {
		dl := f.grab(1, epOne)
		if i == 1 {
			if _, err := f.db.W.ExecContext(f.ctx, `DELETE FROM release_measurements`); err != nil {
				t.Fatal(err)
			}
		}
		pub := f.publish("Test.Show.S01E01.job-10"+gen+".runner-"+gen, gen, body)
		f.completedAt(dl, pub.Path, gen)
		m, err := f.svc.releaseMemory(f.ctx, dl.MediaItemID)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := m.imported(epOne, domain.EpisodeWantable{Item: dl.MediaItemID, Season: 1, Episode: 1})
		if !ok || got != (releaseFacts{tier: hdr.TierSDR, resolution: 1080, source: quality.SourceWEBDL}) {
			t.Fatalf("delivery %s remembered %+v (%v), want SDR at 1080p", gen, got, ok)
		}
	}
}

// The verdict on a release belongs to the file held, the copy and the rules it
// was made under, and a pack is spent only when every episode is.
func TestAReleaseIsSpentOnlyForTheStateItWasTriedIn(t *testing.T) {
	const title = "Loop.Show.S02.1080p.BluRay.x264-GRP"
	rel := ports.Release{Title: title, Indexer: "idx", GUID: "g"}
	profile := bestProfile()
	have := quality.Quality{Source: quality.SourceWEBDL, Resolution: 1080}
	ep := func(n int) domain.EpisodeWantable {
		return domain.EpisodeWantable{Item: 1, Season: 2, Episode: n, Mon: true, Have: &have, Verified: true, HDR: hdr.TierSDR}
	}
	m := releaseMemory{outcomes: map[releaseOutcomeKey]string{
		{0, normalizeRelease(title), "", 2, 1}: standing(ep(1), profile)}}
	if !m.spent(rel, ep(1), profile) {
		t.Fatal("the tried episode is not spent")
	}
	renamed := profile
	renamed.Name, renamed.ID = "Other", 9
	if !m.spent(rel, ep(1), renamed) {
		t.Error("renaming the profile reopened the release")
	}
	stricter := profile
	stricter.Languages = []string{"eng"}
	better, copied := ep(1), ep(1)
	better.HDR, copied.Copy = hdr.TierHDR10, 4
	season := domain.SeasonWantable{Item: 1, Season: 2, Episodes: []domain.EpisodeWantable{ep(1), ep(2)}}
	for name, spent := range map[string]bool{
		"other rules":   m.spent(rel, ep(1), stricter),
		"another file":  m.spent(rel, better, profile),
		"another copy":  m.spent(rel, copied, profile),
		"other episode": m.spent(rel, ep(2), profile),
		"half a season": m.spent(rel, season, profile),
	} {
		if spent {
			t.Errorf("%s: still spent", name)
		}
	}
	m.outcomes[releaseOutcomeKey{0, normalizeRelease(title), "", 2, 2}] = standing(ep(2), profile)
	if !m.spent(rel, season, profile) {
		t.Error("a pack tried for every episode is not spent")
	}
}

// Extras beside the picture do not speak for the release.
func TestTheLargestFileSpeaksForTheRelease(t *testing.T) {
	svc, db, id := preflightSetup(t, nil, &probingClient{}, bestProfile())
	ctx := context.Background()
	item, err := db.GetMediaItemFull(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	video := func(w, h int, formats ...string) mediainfo.Info {
		return mediainfo.Info{Container: mediainfo.ContainerMKV, Video: &mediainfo.VideoInfo{Codec: "hevc", Width: w, Height: h, BitDepth: 10, HDR: formats}}
	}
	svc.rememberDelivery(ctx, item, 0, sqlite.Download{ReleaseTitle: "Title.2021.2160p-GRP", Indexer: "idx"}, bestProfile(), []delivery{
		{info: video(1920, 1080), size: 1, noGain: true}, {info: video(3840, 2160), size: 9, placed: true}, {info: video(1280, 720), size: 2, noGain: true}})
	m, err := svc.releaseMemory(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := m.imported("Title.2021.2160p-GRP", domain.MovieWantable{Item: id}); !ok || got.resolution != 2160 {
		t.Fatalf("remembered %+v (%v), want the 2160p picture", got, ok)
	}
}

// A post whose probe never answers is asked after the others, so it cannot
// hold the only slot from a release that would answer; and an answer already
// here takes no slot.
func TestProbeSlotsGoToReleasesThatMayAnswer(t *testing.T) {
	var c probeCache
	now := time.Now()
	rs := []ports.Release{{Title: "dead"}, {Title: "encrypted"}, {Title: "fresh"}}
	c.put(rs[0], &ProbeEvidence{Status: ProbeFailed}, now)
	c.put(rs[1], &ProbeEvidence{Status: ProbeUnavailable, Reason: ports.ProbeEncrypted}, now)
	order, answered, n := c.order(rs, 1, now)
	if fmt.Sprint(order) != "[1 2 0]" || answered != 1 || n != 2 {
		t.Fatalf("order %v, answered %d, picks %d", order, answered, n)
	}
	if order, _, _ = c.order(rs, 1, now.Add(2*probeCacheTTL)); fmt.Sprint(order) != "[0 1 2]" {
		t.Fatalf("a day later the order is %v", order)
	}
	// A head nobody could read is no answer worth a slot either.
	c.put(rs[2], &ProbeEvidence{Status: ProbeUnavailable, Reason: ports.ProbeUnreadable}, now)
	if order, _, _ = c.order(rs, 1, now); order[0] != 1 || len(c.failed) != 2 {
		t.Fatalf("order %v, failed %v; want the unreadable post among the last", order, c.failed)
	}
}

// One slot, a better-ranked post that never answers, and a real HDR10 one: the
// second search measures and takes the second.
func TestAPostThatNeverAnswersDoesNotStarveTheRest(t *testing.T) {
	ctx := context.Background()
	profile := bestProfile()
	profile.Preflight.Top = 1
	rel := func(group, source string) ports.Release {
		return ports.Release{Title: "Title.2021.HDR.2160p." + source + ".h265-" + group, DownloadURL: "nzb://" + group, GUID: group, Indexer: "idx", IndexerID: 1, Protocol: "usenet", Size: 12 << 30}
	}
	client := &probingClient{heads: map[string]string{"nzb://DEAD": "missing.mkv", "nzb://GOOD": hdr10Head}}
	svc, db, id := preflightSetup(t, []ports.Release{rel("DEAD", "WEB-DL"), rel("GOOD", "WEBRip")}, client, profile)
	onDiskWeb(t, db, id, 2160, nil)
	for range 2 {
		if _, err := svc.AutoSearchItem(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if len(client.added) != 1 || len(client.probed) != 2 {
		t.Fatalf("grabbed %v after probing %v", client.added, client.probed)
	}
}

// An automatic replacement waits for the measurement like any other grab.
func TestAReplacementWaitsForItsMeasurement(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		head  string
		grabs int
	}{{"missing.mkv", 0}, {hdr10Head, 1}} {
		release := ports.Release{Title: "Title.2021.HDR.2160p.WEB.h265-GRP", DownloadURL: "nzb://a", GUID: "a", Indexer: "idx", IndexerID: 1, Protocol: "usenet", Size: 12 << 30}
		client := &probingClient{heads: map[string]string{"nzb://a": tc.head}}
		svc, db, id := preflightSetup(t, []ports.Release{release}, client, bestProfile())
		onDiskWeb(t, db, id, 2160, nil)
		item, err := db.GetMediaItemFull(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		op, _, err := db.CreateReplacementOperation(ctx, sqlite.ReplacementOperation{ID: "op", RequestID: "op", Fingerprint: "op", Scope: "download",
			Intent: "replace_quality", MediaItemID: id, State: "searching"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.searchAndAdmitReplacement(ctx, op, item, 0, 0); err != nil {
			t.Fatal(err)
		}
		if len(client.added) != tc.grabs {
			t.Errorf("%s: grabbed %v, want %d", tc.head, client.added, tc.grabs)
		}
	}
}

// A runt placed where there was nothing leaves the title wanted, and its bytes
// place again without a refusal every time. That post is spent after one try;
// the same release from another post is not.
func TestARuntIsNotFetchedAgainButAnotherPostIs(t *testing.T) {
	ctx := context.Background()
	const title = "Title.2021.1080p.BluRay.x264-GRP"
	post := func(guid string) ports.Release {
		return ports.Release{Title: title, DownloadURL: "magnet:" + guid, GUID: guid, Indexer: "idx", IndexerID: 1, Protocol: "torrent", Seeders: 9, Size: 12 << 30}
	}
	client := &probingClient{}
	svc, db, id := preflightSetup(t, []ports.Release{post("a")}, client, bestProfile())
	if _, err := db.AddDownloadClient(ctx, ports.ClientConfig{Type: "qbittorrent", Name: "qb", URL: "http://qb", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.W.ExecContext(ctx, `UPDATE media_items SET runtime=120`); err != nil {
		t.Fatal(err)
	}
	payload := t.TempDir()
	round := func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(payload, title+".mkv"), corpusFile(t, wholeCorpus1080), 0o644); err != nil {
			t.Fatal(err)
		}
		svc.InvalidateWanted()
		if _, err := svc.AutoSearchItem(ctx, id); err != nil {
			t.Fatal(err)
		}
		client.statuses = []ports.DownloadStatus{{Handle: "h1", Name: title, State: ports.StateCompleted, Progress: 1, SavePath: payload}}
		if err := svc.RefreshQueue(ctx); err != nil {
			t.Fatal(err)
		}
		client.statuses = nil
	}
	round()
	round()
	if len(client.added) != 1 {
		t.Fatalf("grabbed %v; the runt was fetched again", client.added)
	}
	svc.newIndexer = func(ports.IndexerConfig) ports.Indexer {
		return fakeIndexer{releases: []ports.Release{post("a"), post("b")}}
	}
	round()
	if len(client.added) != 2 || client.added[1] != "magnet:b" {
		t.Fatalf("grabbed %v, want the other post tried", client.added)
	}
}

// A file nobody could read says nothing about the release, only about its post.
func TestAnUnreadableFileSpendsOnlyItsPost(t *testing.T) {
	svc, db, id := preflightSetup(t, nil, &probingClient{}, bestProfile())
	ctx := context.Background()
	item, err := db.GetMediaItemFull(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := db.GetProfile(ctx, item.QualityProfileID)
	if err != nil {
		t.Fatal(err)
	}
	const title = "Title.2021.2160p.WEB-DL-GRP"
	svc.rememberDelivery(ctx, item, 0, sqlite.Download{ReleaseTitle: title, Indexer: "idx", SourceGUID: "a"}, profile, []delivery{{noGain: true}})
	m, err := svc.releaseMemory(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	w, err := svc.targetCopy(ctx, item, 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	for guid, want := range map[string]bool{"a": true, "b": false} {
		if got := m.spent(ports.Release{Title: title, Indexer: "idx", GUID: guid}, w, profile); got != want {
			t.Errorf("post %s spent = %v, want %v", guid, got, want)
		}
	}
}

// The Devil's Hour report: one post advertised 2.2 GB of a 6.6 GB file, so it
// arrived cut short however often it was fetched, and the re-grab cap only
// paced it at three a day. One short delivery is tried again; a second leaves
// the post alone, and another post of the same release is still taken.
func TestAPostThatKeepsArrivingShortIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	const title = "Title.2021.1080p.BluRay.x264-GRP"
	post := func(guid string) ports.Release {
		return ports.Release{Title: title, DownloadURL: "magnet:" + guid, GUID: guid, Indexer: "idx", IndexerID: 1, Protocol: "torrent", Seeders: 9, Size: 12 << 30}
	}
	client := &probingClient{}
	svc, db, id := preflightSetup(t, []ports.Release{post("a")}, client, bestProfile())
	if _, err := db.AddDownloadClient(ctx, ports.ClientConfig{Type: "qbittorrent", Name: "qb", URL: "http://qb", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	payload := t.TempDir()
	if err := os.WriteFile(filepath.Join(payload, title+".mkv"), corpusFile(t, sdrHead), 0o644); err != nil {
		t.Fatal(err)
	}
	day := func() {
		t.Helper()
		// Yesterday's failures are outside the re-grab window.
		if _, err := db.W.ExecContext(ctx, `UPDATE downloads SET added_at=added_at-?`, (2 * reGrabWindow).Milliseconds()); err != nil {
			t.Fatal(err)
		}
		svc.InvalidateWanted()
		if _, err := svc.AutoSearchItem(ctx, id); err != nil {
			t.Fatal(err)
		}
		client.statuses = []ports.DownloadStatus{{Handle: "h1", Name: title, State: ports.StateCompleted, Progress: 1, SavePath: payload}}
		if err := svc.RefreshQueue(ctx); err != nil {
			t.Fatal(err)
		}
		client.statuses = nil
	}
	day()
	// Clearing the failed row gives its id to the next download.
	if _, err := db.W.ExecContext(ctx, `DELETE FROM downloads`); err != nil {
		t.Fatal(err)
	}
	day()
	if len(client.added) != 2 {
		t.Fatalf("grabbed %v; one short delivery must be tried again", client.added)
	}
	day()
	day()
	if len(client.added) != 2 {
		t.Fatalf("grabbed %v; the post keeps arriving short", client.added)
	}
	svc.newIndexer = func(ports.IndexerConfig) ports.Indexer {
		return fakeIndexer{releases: []ports.Release{post("a"), post("b")}}
	}
	day()
	if len(client.added) != 3 || client.added[2] != "magnet:b" {
		t.Fatalf("grabbed %v, want the other post tried", client.added)
	}
}

// A short delivery is counted once per download and per episode, against its
// own post, and forgotten when the post delivers the file whole.
func TestShortDeliveriesAreCountedPerPostAndEpisode(t *testing.T) {
	svc, db, id := loopSeason(t, &probingClient{}, sdrHead)
	ctx := context.Background()
	item, err := db.GetMediaItemFull(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	const title = "Loop.Show.S02.2160p.WEB.h265-GRP"
	wants := []string{fmt.Sprintf("season:%d:2", id)}
	deliver := func(download, guid string, files ...delivery) {
		svc.rememberDelivery(ctx, item, 0, sqlite.Download{GenerationKey: download, ReleaseTitle: title, Indexer: "idx", SourceGUID: guid, WantableIDs: wants}, bestProfile(), files)
	}
	short := func(indexer, guid string, episodes ...int) bool {
		t.Helper()
		m, err := svc.releaseMemory(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		pack := domain.SeasonWantable{Item: id, Season: 2}
		for _, n := range episodes {
			pack.Episodes = append(pack.Episodes, domain.EpisodeWantable{Item: id, Season: 2, Episode: n})
		}
		r := ports.Release{Title: title, Indexer: indexer, GUID: guid}
		if len(episodes) == 1 {
			return m.cutShort(r, pack.Episodes[0])
		}
		return m.cutShort(r, pack)
	}
	cut := delivery{season: 2, episodes: []int{1}, short: true}
	deliver("1", "a", cut)
	deliver("1", "a", cut) // the same payload, imported again
	if short("idx", "a", 1) {
		t.Fatal("one download counted twice")
	}
	deliver("2", "a", cut, delivery{season: 2, episodes: []int{2}})
	if !short("idx", "a", 1) {
		t.Fatal("two short downloads leave the post open")
	}
	if short("idx", "a", 2) || short("idx", "a", 1, 2) || short("idx", "b", 1) || short("other", "a", 1) {
		t.Fatal("another episode, the pack that still serves one, or another post was refused")
	}
	deliver("3", "a", delivery{season: 2, episodes: []int{1}, placed: true})
	if short("idx", "a", 1) {
		t.Fatal("the post delivered the whole file and is still refused")
	}
	// Posts without a GUID stand together on one indexer only.
	deliver("4", "", cut)
	deliver("5", "", cut)
	if !short("idx", "", 1) || short("other", "", 1) || short("idx", "b", 1) {
		t.Fatal("a post without a GUID must stand for its indexer's posts alone")
	}
	// A short file that names no episode counts for all the download was for
	// and did not deliver whole.
	nameless, whole := delivery{short: true}, delivery{season: 2, episodes: []int{2}}
	deliver("6", "n", nameless, whole)
	deliver("7", "n", nameless, whole)
	if !short("idx", "n", 1) || !short("idx", "n", 8) || short("idx", "n", 2) {
		t.Fatal("a season's nameless short file must count for every episode but the whole one")
	}
	wants = []string{fmt.Sprintf("episode:%d:2:3", id)}
	deliver("8", "o", nameless)
	deliver("9", "o", nameless)
	if !short("idx", "o", 3) || short("idx", "o", 4) {
		t.Fatal("an episode's nameless short file must count for that episode alone")
	}
}
