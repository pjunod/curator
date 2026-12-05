package acquisition

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/decision"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/infra/sqlite"
	"github.com/pjunod/monarr/internal/ports"
)

// hdr10Remux puts a measured HDR10 Remux 2160p on the movie whose source is
// a medium-confidence inference — the shape of a UHD Blu-ray remux adopted
// from disk, where nothing but the size and the audio says "remux".
func hdr10Remux(t *testing.T, db *sqlite.DB, movieID int64) {
	t.Helper()
	ctx := context.Background()
	item, err := db.GetMediaItemFull(ctx, movieID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(item.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(item.Path, "Title.mkv")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fileID, err := db.UpsertFile(ctx, movieID, 0, path, 50<<30)
	if err != nil {
		t.Fatal(err)
	}
	info := mediainfo.Info{
		Container:  mediainfo.ContainerMKV,
		Video:      &mediainfo.VideoInfo{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: []string{mediainfo.HDR10}},
		Audio:      []mediainfo.AudioInfo{{Codec: "dts", Channels: 8, Language: "eng"}},
		DurationMS: 124 * 60 * 1000, BitrateKbps: 54000,
	}
	if err := db.SetFileMediaInfo(ctx, fileID, info, mediainfo.ProvenanceProbe, mediainfo.ConfidenceMedium, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := db.SetFileQualityFrom(ctx, fileID, quality.Quality{Source: quality.SourceRemux, Resolution: 2160},
		mediainfo.ProvenanceProbe, mediainfo.ConfidenceMedium); err != nil {
		t.Fatal(err)
	}
}

// The Bad Boys for Life report: an HDR10 remux on disk under a profile that
// prefers Dolby Vision. Every search path builds its wantable in targetCopy,
// which used to leave the HDR tier out; the decision then read HDR as
// unknown, unknown counts as met, and every DV remux was refused as "already
// at the target resolution". The movie must be wanted, and a remux measured
// as DV P7 FEL must be offered as an upgrade.
func TestHDR10RemuxIsUpgradedToMeasuredDolbyVision(t *testing.T) {
	ctx := context.Background()
	client := &probingClient{heads: map[string]string{"nzb://a": "mkv-64p-hevc-dv-p7-fel.mkv"}}
	svc, db, itemID := preflightSetup(t,
		[]ports.Release{remux("Title.2021.2160p.BluRay.REMUX.DV.HDR.HEVC-A", "nzb://a")}, client, fel())
	hdr10Remux(t, db, itemID)

	item, err := db.GetMediaItemFull(ctx, itemID)
	if err != nil {
		t.Fatal(err)
	}
	w, err := svc.target(ctx, item, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := w.CurrentHDR(); got != hdr.TierHDR10 {
		t.Fatalf("targetCopy CurrentHDR = %q, want hdr10", got)
	}

	wanted, err := svc.Wanted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(wanted) != 1 || wanted[0].MediaItemID() != itemID {
		t.Fatalf("wanted = %+v, want the HDR10 movie (HDR below the profile's top)", wanted)
	}

	cands, err := svc.Search(ctx, itemID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) != 1 {
		t.Fatalf("got %d candidates", len(cands))
	}
	c := cands[0]
	if !c.Accepted || !c.IsUpgrade {
		t.Fatalf("DV P7 FEL remux accepted=%v upgrade=%v rejections=%+v, want an HDR upgrade", c.Accepted, c.IsUpgrade, c.Rejections)
	}
	for _, r := range c.Rejections {
		if r.Code == decision.CodeTargetMet {
			t.Errorf("refused as target met: %s", r.Reason)
		}
	}
}

// Every axis of the measured disk state reaches the wantable. The field
// counts pin the state structs: an axis added to either must be carried by
// onEpisode / movieOnDisk and asserted here, which is the omission that hid
// ADR 0031's HDR tier from every movie decision.
func TestDiskStateReachesEveryWantable(t *testing.T) {
	have := quality.Quality{Source: quality.SourceRemux, Resolution: 2160}
	audio := quality.Audio{Languages: []string{"en"}, Known: true}

	if n := reflect.TypeOf(episodeState{}).NumField(); n != 5 {
		t.Fatalf("episodeState has %d fields; carry the new one in onEpisode and assert it here", n)
	}
	ep := episodeState{HasFile: true, Have: &have, Verified: true, Audio: audio, HDR: hdr.TierHDR10}.
		onEpisode(domain.EpisodeWantable{})
	if q, ok := ep.CurrentQuality(); !ok || q != have || !ep.OnDisk() || !ep.SourceVerified() ||
		!reflect.DeepEqual(ep.AudioLanguages(), audio) || ep.CurrentHDR() != hdr.TierHDR10 {
		t.Errorf("episode wantable = %+v", ep)
	}

	if n := reflect.TypeOf(sqlite.CopyDiskState{}).NumField(); n != 5 {
		t.Fatalf("CopyDiskState has %d fields; carry the new one in movieOnDisk and assert it here", n)
	}
	mv := movieOnDisk(sqlite.CopyDiskState{HasFiles: true, Best: &have, SourceVerified: true, Audio: audio, HDR: hdr.TierHDR10},
		domain.MovieWantable{})
	if q, ok := mv.CurrentQuality(); !ok || q != have || !mv.OnDisk() || !mv.SourceVerified() ||
		!reflect.DeepEqual(mv.AudioLanguages(), audio) || mv.CurrentHDR() != hdr.TierHDR10 {
		t.Errorf("movie wantable = %+v", mv)
	}
}

// Automatic search takes the same path: a DV remux whose name can only
// suggest an upgrade is measured before it is refused, grabbed when the
// measurement is better than the HDR10 on disk, and never grabbed on its
// name alone when the probe cannot read it.
func TestAutoSearchGrabsDolbyVisionOnlyOnAMeasurement(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		client  *probingClient
		grabbed int
	}{
		{"measured FEL is grabbed", &probingClient{heads: map[string]string{"nzb://a": "mkv-64p-hevc-dv-p7-fel.mkv"}}, 1},
		{"measured P8 still ranks above HDR10", &probingClient{heads: map[string]string{"nzb://a": "mp4-64p-hevc-dv-p81.mp4"}}, 1},
		{"unreadable release keeps its refusal", &probingClient{refusals: map[string]string{"nzb://a": ports.ProbeEncrypted}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db, itemID := preflightSetup(t,
				[]ports.Release{remux("Title.2021.2160p.BluRay.REMUX.DV.HDR.HEVC-A", "nzb://a")}, tc.client, fel())
			hdr10Remux(t, db, itemID)
			out, err := svc.AutoSearchItem(ctx, itemID)
			if err != nil {
				t.Fatal(err)
			}
			if out.Grabbed != tc.grabbed {
				t.Fatalf("grabbed %d, want %d (targets %+v)", out.Grabbed, tc.grabbed, out.Targets)
			}
			if len(tc.client.probed) != 1 {
				t.Errorf("probed %v, want the DV remux measured", tc.client.probed)
			}
		})
	}
}
