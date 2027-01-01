package mediainfo

import (
	"slices"
	"testing"

	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/mediainfo/dovi"
)

func TestAV1DolbyVision(t *testing.T) {
	for _, tc := range []struct {
		codec       string
		profile, id int
		label       string
		tier        hdr.Tier
	}{
		{"av1", 10, 0, "DV 10.0", hdr.TierDVP10NoBase},
		{"av1", 10, 1, "DV 10.1", hdr.TierDVP10},
		{"av1", 10, 2, "DV 10.2", hdr.TierDVP10},
		{"av1", 10, 4, "DV 10.4", hdr.TierDVP10},
		{"av1", 10, 6, "DV 10.6", hdr.TierDVP10},
		{"av1", 10, 9, "DV P10", hdr.TierDVP10},
		{"av1", 8, 1, "DV 8.1", hdr.TierDVP10},
		{"hevc", 10, 1, "DV 10.1", hdr.TierDV},
	} {
		v := VideoInfo{Codec: tc.codec, Width: 64, Height: 64}
		v.ApplyDolbyVision(&dovi.Config{Profile: tc.profile, BLCompatID: tc.id}, nil, false)
		i := Info{Video: &v}
		if v.DoVi.Label() != tc.label || i.HDRTier() != tc.tier || v.DoVi.RPUBase != "" {
			t.Errorf("%+v: %+v %v", tc, v.DoVi, i.HDRTier())
		}
	}
}

func TestAV1RPUOnly(t *testing.T) {
	for _, tc := range []struct {
		profile     int
		base, label string
		tier        hdr.Tier
	}{
		{5, "none", "DV 10.0", hdr.TierDVP10NoBase}, {8, "compatible", "DV P10", hdr.TierDVP10}, {7, "compatible", "DV P10", hdr.TierDVP10},
	} {
		for _, plus := range []bool{false, true} {
			v := VideoInfo{Codec: "av1", Width: 64, Height: 64}
			applyFrameFacts(&v, nil, frameFacts{rpu: &dovi.RPU{Profile: tc.profile, ELType: dovi.ELFEL}, hdr10Plus: plus})
			d := v.DoVi
			if d.Profile != 10 || d.Label() != tc.label || !d.RPU || d.RPUBase != tc.base || d.BLCompatID != 0 || d.ELType != "none" || (Info{Video: &v}).HDRTier() != tc.tier || slices.Contains(v.HDR, HDR10Plus) != plus {
				t.Errorf("%+v: %+v %v", tc, d, v.HDR)
			}
		}
	}
}

func TestRevision4(t *testing.T) {
	for _, formats := range [][]string{nil, {HDR10}} {
		for _, codec := range []string{"av1", "hevc", "h264"} {
			i := Info{ProberRevision: 3, Video: &VideoInfo{Codec: codec, HDR: formats}}
			if i.Outdated() != (codec == "av1") {
				t.Errorf("%+v", i.Video)
			}
			i.ProberRevision = 4
			if i.Outdated() {
				t.Fatal(codec)
			}
		}
	}
}
