package acquisition

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/acquisitionplan"
	"github.com/pjunod/monarr/internal/domain/decision"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/parser"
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
	info := mediainfo.Info{ProberRevision: mediainfo.ProberRevision,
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

// Season plans admit a release for an episode it can only suggest an HDR
// upgrade for, and keep that episode only on a measurement: a DV remux
// measured as FEL stays eligible for the HDR10 episode, one the probe cannot
// read and one that cannot be probed (a torrent) lose it, and an episode the
// name already accepted is never taken away.
func TestSeasonPlanKeepsUnsureEpisodesOnlyOnAMeasurement(t *testing.T) {
	client := &probingClient{
		heads:    map[string]string{"nzb://fel": "mkv-64p-hevc-dv-p7-fel.mkv"},
		refusals: map[string]string{"nzb://enc": ports.ProbeEncrypted},
	}
	svc, db, itemID := preflightSetup(t, nil, client, fel())
	profile, err := db.GetProfile(context.Background(), 3)
	if err != nil {
		t.Fatal(err)
	}
	remuxQ := quality.Quality{Source: quality.SourceRemux, Resolution: 2160}
	ep := func(id int64, tier hdr.Tier) domain.EpisodeWantable {
		return domain.EpisodeWantable{Item: itemID, EpisodeID: id, Profile: 3, Mon: true, Season: 1, Episode: int(id),
			Files: true, Have: &remuxQ, HDR: tier}
	}
	byEp := map[acquisitionplan.EpisodeKey]domain.EpisodeWantable{1: ep(1, hdr.TierHDR10), 2: ep(2, hdr.TierHDR10)}
	torrent := remux("Show.S01E01.2160p.BluRay.REMUX.DV.HEVC-T", "magnet:t")
	torrent.Protocol = "torrent"
	rels := map[acquisitionplan.CandidateKey]ports.Release{
		"fel":     remux("Show.S01E01.2160p.BluRay.REMUX.DV.HEVC-A", "nzb://fel"),
		"enc":     remux("Show.S01E01.2160p.BluRay.REMUX.DV.HEVC-B", "nzb://enc"),
		"torrent": torrent,
		"pack":    remux("Show.S01.2160p.BluRay.REMUX.DV.HEVC-P", "nzb://pack-unprobed"),
	}
	parsed := map[acquisitionplan.CandidateKey]parser.Parsed{}
	wants := map[acquisitionplan.CandidateKey]domain.Wantable{}
	unsure := map[acquisitionplan.CandidateKey][]acquisitionplan.EpisodeKey{
		"fel": {1}, "enc": {1}, "torrent": {1}, "pack": {1},
	}
	var cands []acquisitionplan.Candidate
	for _, k := range []acquisitionplan.CandidateKey{"fel", "enc", "torrent", "pack"} {
		p := parser.Parse(rels[k].Title)
		parsed[k], wants[k] = p, byEp[1]
		eligible := []acquisitionplan.EpisodeKey{1}
		if k == "pack" {
			eligible = []acquisitionplan.EpisodeKey{1, 2} // episode 2 accepted on the name
		}
		cands = append(cands, acquisitionplan.Candidate{Key: k, Eligible: eligible, Pref: acquisitionplan.Preference{
			Class: quality.Rank(p.Quality), QualityRank: quality.Rank(p.Quality), HDRRank: profile.HDRRank(p.HDR.Tier()),
		}})
	}
	// The pack has no head to read: the probe client answers nothing for it.
	out := svc.preflightPlan(context.Background(), profile, cands, rels, parsed, wants, unsure, nil, releaseMemory{}, byEp, itemID)
	got := map[acquisitionplan.CandidateKey][]acquisitionplan.EpisodeKey{}
	for _, c := range out {
		got[c.Key] = c.Eligible
	}
	if e := got["fel"]; len(e) != 1 || e[0] != 1 {
		t.Errorf("measured FEL eligible = %v, want episode 1", e)
	}
	if _, ok := got["enc"]; ok {
		t.Error("an unreadable release kept an episode its name could only suggest")
	}
	if _, ok := got["torrent"]; ok {
		t.Error("a release that cannot be probed kept an episode its name could only suggest")
	}
	if e := got["pack"]; len(e) != 1 || e[0] != 2 {
		t.Errorf("unmeasured pack eligible = %v, want only episode 2 (accepted on the name)", e)
	}
}

// Probe slots go to releases accepted on their name first. With one slot,
// the HDR10+ remux (a sure upgrade by name) is measured, not the DV remux
// that sorts above it but could only be an upgrade on a measurement; under a
// profile that skips unreadable releases the encrypted HDR10+ is refused and
// the unmeasured DV keeps its refusal, so nothing is grabbed unmeasured.
func TestAcceptedReleasesTakeTheProbeSlotsFirst(t *testing.T) {
	client := &probingClient{refusals: map[string]string{"nzb://plus": ports.ProbeEncrypted}}
	p := fel()
	p.Preflight.Top, p.Preflight.SkipUnreadable = 1, true
	svc, db, itemID := preflightSetup(t, []ports.Release{
		remux("Title.2021.2160p.BluRay.REMUX.DV.HEVC-A", "nzb://dv"),
		remux("Title.2021.2160p.BluRay.REMUX.HDR10+.HEVC-B", "nzb://plus"),
	}, client, p)
	hdr10Remux(t, db, itemID)
	out, err := svc.AutoSearchItem(context.Background(), itemID)
	if err != nil {
		t.Fatal(err)
	}
	if out.Grabbed != 0 {
		t.Errorf("grabbed %d, want nothing", out.Grabbed)
	}
	if len(client.probed) != 1 || client.probed[0] != "nzb://plus" {
		t.Errorf("probed %v, want only the release accepted on its name", client.probed)
	}
}
