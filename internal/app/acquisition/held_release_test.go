package acquisition

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// holdFile puts a file in the library that an import placed from a release
// before Curator kept any memory of what releases deliver.
func holdFile(t *testing.T, db *sqlite.DB, itemID int64, release string, q quality.Quality, prov mediainfo.Provenance, info mediainfo.Info) {
	t.Helper()
	ctx := context.Background()
	id, err := db.UpsertFile(ctx, itemID, 0, filepath.Join(t.TempDir(), "Title.mkv"), 50<<30)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetFileMediaInfo(ctx, id, info, prov, mediainfo.ConfidenceHigh, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := db.SetFileQualityFrom(ctx, id, q, prov, mediainfo.ConfidenceHigh); err != nil {
		t.Fatal(err)
	}
	if err := db.SetFileSource(ctx, id, release, "idx"); err != nil {
		t.Fatal(err)
	}
}

func heldInfo(codec string, width, height, prober int) mediainfo.Info {
	return mediainfo.Info{Container: mediainfo.ContainerMKV, DurationMS: 95 * 60 * 1000, BitrateKbps: 60000, ProberRevision: prober,
		Video: &mediainfo.VideoInfo{Codec: codec, Width: width, Height: height, BitDepth: 10},
		Audio: []mediainfo.AudioInfo{{Codec: "truehd", Channels: 8, Language: "eng"}}}
}

// The library held a Dolby Vision remux that a prober from before Dolby Vision
// had measured. Read as SDR, it was "upgraded" with the release it came from.
func TestAStaleMeasurementNeverFetchesTheSameReleaseAgain(t *testing.T) {
	const name = "Title.2021.UHD.BluRay.2160p.TrueHD.Atmos.7.1.DV.HEVC.REMUX-GRP"
	for _, title := range []string{name, "Title.2021.2160p.BluRay.REMUX.DV.HDR.HEVC-OTHER"} {
		client := &probingClient{heads: map[string]string{"nzb://a": "mkv-64p-hevc-dv-p7-fel.mkv"}}
		svc, db, id := preflightSetup(t, []ports.Release{remux(title, "nzb://a")}, client, bestProfile())
		holdFile(t, db, id, name, quality.Quality{Source: quality.SourceRemux, Resolution: 2160},
			mediainfo.ProvenanceRelease, heldInfo("hevc", 3840, 2160, 1))
		if _, err := svc.AutoSearchItem(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		if err := svc.SyncRSS(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(client.added) != 0 {
			t.Errorf("%s: grabbed %v over a file nobody has measured for Dolby Vision", title, client.added)
		}
	}
}

// A release named above what it delivered is judged as the file it delivered,
// for as long as that file is here, though it was imported before deliveries
// were remembered. Another release of the same name's quality stays open, and
// so does this one once the file is gone or is not believed.
func TestAHeldFileSpeaksForItsRelease(t *testing.T) {
	const named = "Title.2021.1080p.BluRay.REMUX.AVC.DTS-HD.MA.5.1-GRP"
	bluray := quality.Quality{Source: quality.SourceBluray, Resolution: 1080}
	for _, tc := range []struct {
		name, held, offered string
		q                   quality.Quality
		prov                mediainfo.Provenance
		info                mediainfo.Info
		grabs               int
	}{
		{"an encode named REMUX", named, named, bluray, mediainfo.ProvenanceProbe, heldInfo("hevc", 1920, 1080, mediainfo.ProberRevision), 0},
		{"a 480p file named 1080p", named, named, quality.Quality{Source: quality.SourceBluray, Resolution: 480},
			mediainfo.ProvenanceRelease, heldInfo("h264", 720, 480, 1), 0},
		{"a real remux over the encode", "Title.2021.1080p.BluRay.REMUX.AVC-OLD", named, bluray, mediainfo.ProvenanceProbe,
			heldInfo("hevc", 1920, 1080, mediainfo.ProberRevision), 1},
		{"a file that refutes itself", named, named, quality.Quality{Source: quality.SourceUnknown, Resolution: 1080},
			mediainfo.ProvenanceImplausible, heldInfo("hevc", 1920, 1080, mediainfo.ProberRevision), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &probingClient{}
			p := bestProfile()
			p.HDROrder, p.HDRReject = nil, nil
			release := ports.Release{Title: tc.offered, DownloadURL: "nzb://a", GUID: "a", Indexer: "idx", Protocol: "usenet", Size: 30 << 30}
			svc, db, id := preflightSetup(t, []ports.Release{release}, client, p)
			holdFile(t, db, id, tc.held, tc.q, tc.prov, tc.info)
			if _, err := svc.AutoSearchItem(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			if len(client.added) != tc.grabs {
				t.Fatalf("grabbed %v, want %d", client.added, tc.grabs)
			}
		})
	}
}

// A show's runtime is not its episodes': a 28-minute episode of a show listed
// at 110 minutes is whole.
func TestAnEpisodeIsHeldToItsOwnRuntime(t *testing.T) {
	svc, db, _ := setup(t, nil, &fakeClient{})
	ctx := context.Background()
	id, err := db.CreateMediaItem(ctx, domain.MediaItem{Kind: domain.KindSeries, Title: "Long Show", SortTitle: "long show", Runtime: 110,
		IDs: domain.ExternalIDs{TMDB: 991}, QualityProfileID: 3, Seasons: []domain.Season{{Number: 1, Episodes: []domain.Episode{
			{SeasonNumber: 1, EpisodeNumber: 1, Runtime: 28}, {SeasonNumber: 1, EpisodeNumber: 2}}}}})
	if err != nil {
		t.Fatal(err)
	}
	item, err := db.GetMediaItemFull(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{28, 110} {
		e := item.Seasons[0].Episodes[i]
		if got := svc.runtimeOf(ctx, domain.EpisodeWantable{Item: id, EpisodeID: e.ID}); got != want {
			t.Errorf("episode %d: runtime %d, want %d", i+1, got, want)
		}
		if got := item.RuntimeOf(func(x domain.Episode) bool { return x.ID == e.ID }); got != want {
			t.Errorf("episode %d: RuntimeOf %d, want %d", i+1, got, want)
		}
	}
}
