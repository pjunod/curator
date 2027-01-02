package library

import (
	"context"
	"testing"
	"time"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
	"github.com/pjunod/monarr/internal/domain/quality"
	"github.com/pjunod/monarr/internal/ports"
)

// The item page and the grid grade the HDR axis with one rule: an HDR10
// remux under a profile that puts Dolby Vision first is still sought. The
// item page used to leave HDR out and call it "met" beside a grid saying
// "seeking".
func TestItemDetailAndListAgreeOnTheHDRAxis(t *testing.T) {
	svc, _, _ := newService(t)
	svc.meta = adoptProvider{movies: []ports.SearchResult{movie(1, "Remux", 2020)}}
	ctx := context.Background()

	profile := quality.Profile{ID: 3, Name: "Best", UpgradesAllowed: true,
		Target:   quality.Quality{Source: quality.SourceBluray, Resolution: 2160},
		HDROrder: []hdr.Tier{hdr.TierDVP7FEL, hdr.TierDVP7MEL, hdr.TierDVP8, hdr.TierHDR10Plus, hdr.TierHDR10}}
	if err := svc.db.UpdateProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	remux := quality.Quality{Source: quality.SourceRemux, Resolution: 2160}
	item := seedMovie(t, svc, 1, "Remux", 3)
	fileID, err := svc.db.UpsertFile(ctx, item.ID, 0, "Remux.mkv", 1)
	if err != nil {
		t.Fatal(err)
	}
	info := mediainfo.Info{Container: mediainfo.ContainerMKV, ProberRevision: mediainfo.ProberRevision,
		Video: &mediainfo.VideoInfo{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, HDR: []string{mediainfo.HDR10}}}
	if err := svc.db.SetFileMediaInfo(ctx, fileID, info, mediainfo.ProvenanceProbe, mediainfo.ConfidenceMedium, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := svc.db.SetFileQualityFrom(ctx, fileID, remux, mediainfo.ProvenanceProbe, mediainfo.ConfidenceMedium); err != nil {
		t.Fatal(err)
	}

	got, err := svc.Get(ctx, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.HDR != hdr.TierHDR10 || got.Upgrade != domain.UpgradeSeeking {
		t.Errorf("detail: HDR %q upgrade %q, want hdr10 / seeking", got.HDR, got.Upgrade)
	}
	list, err := svc.List(ctx, domain.KindMovie)
	if err != nil {
		t.Fatal(err)
	}
	if row := byTitle(list, "Remux"); row.HDR != got.HDR || row.Upgrade != got.Upgrade || row.Quality != got.Quality {
		t.Errorf("list %q/%q/%v disagrees with detail %q/%q/%v", row.HDR, row.Upgrade, row.Quality, got.HDR, got.Upgrade, got.Quality)
	}
}
