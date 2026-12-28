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
			DownloadURL: url, GUID: url, Indexer: "idx", IndexerID: 1, Protocol: "usenet", Size: 7 << 30})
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
	rels := []ports.Release{{Title: "Loop.Show.S02E01.DV.HDR.2160p.WEB.h265-DVG", DownloadURL: "nzb://1", GUID: "dv", Indexer: "idx", IndexerID: 1, Protocol: "usenet", Size: 7 << 30}}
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
	for _, tc := range []struct{ name, title string }{
		{"claims HDR, delivers SDR", "Title.2021.HDR.1080p.WEB.h265-GRP"},
		{"claims 2160p, delivers 1080p", "Title.2021.2160p.WEB.h265-GRP"},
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
			if err := os.WriteFile(filepath.Join(payload, tc.title+".mkv"), corpusFile(t, wholeCorpus1080), 0o644); err != nil {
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
	sdr := mediainfo.Info{Container: mediainfo.ContainerMKV, Video: &mediainfo.VideoInfo{Codec: "hevc", Width: 3840, Height: 2160}}
	item, err := db.GetMediaItemFull(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	svc.rememberImport(ctx, item, dl, parser.Parsed{Season: 1, Episodes: []int{1}}, sdr)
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
	m[releaseMemoryKey{normalizeRelease(pack.Title), "", 1, 2}] = releaseFacts{tier: hdr.TierHDR10, resolution: 2160}
	if _, known := m.imported(pack.Title, season); known {
		t.Error("a mixed season was given one tier")
	}
	// Measured by an older prober: not read any more.
	if _, err := db.W.ExecContext(ctx, `UPDATE release_measurements SET prober=prober-1`); err != nil {
		t.Fatal(err)
	}
	if m, err := svc.releaseMemory(ctx, id); err != nil || len(m) != 0 {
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
		if !ok || got != (releaseFacts{tier: hdr.TierSDR, resolution: 1080}) {
			t.Fatalf("delivery %s remembered %+v (%v), want SDR at 1080p", gen, got, ok)
		}
	}
}
