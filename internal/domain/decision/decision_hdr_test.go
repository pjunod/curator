package decision_test

import (
	"testing"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/decision"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/quality"
)

// An HDR-only upgrade the name can only suggest is Measurable, not refused
// outright; a measurement decides it either way, and a name that could not be
// an upgrade whatever it measures is refused as before.
func TestHDROnlyUpgradeWaitsForAMeasurement(t *testing.T) {
	remux := quality.Quality{Source: quality.SourceRemux, Resolution: 2160}
	encode := quality.Quality{Source: quality.SourceBluray, Resolution: 2160}
	profile := quality.Profile{Name: "Best", UpgradesAllowed: true,
		Target:   quality.Quality{Source: quality.SourceBluray, Resolution: 2160},
		HDROrder: []hdr.Tier{hdr.TierDVP7FEL, hdr.TierDVP7MEL, hdr.TierDVP8, hdr.TierHDR10Plus, hdr.TierHDR10}}
	onDisk := domain.MovieWantable{Item: 1, Profile: 1, Mon: true, Files: true, Have: &remux, HDR: hdr.TierHDR10}

	dvP7 := hdr.Evidence{Tier: hdr.TierDVP7, Confidence: hdr.ConfidenceMedium}
	for _, tc := range []struct {
		name       string
		r          decision.Release
		accepted   bool
		measurable bool
		code       string
	}{
		{"named DV P7 remux waits for a probe", decision.Release{Quality: remux, HDR: dvP7}, false, true, decision.CodeHDRUnmeasured},
		{"measured FEL remux is an upgrade", decision.Release{Quality: remux, HDR: hdr.Measure(hdr.TierDVP7FEL)}, true, false, ""},
		{"measured HDR10 remux is not", decision.Release{Quality: remux, HDR: hdr.Measure(hdr.TierHDR10)}, false, false, decision.CodeNotAnUpgrade},
		{"a DV encode never trades quality away", decision.Release{Quality: encode, HDR: dvP7}, false, false, decision.CodeNotAnUpgrade},
		{"a name silent on HDR is not probed for it", decision.Release{Quality: remux}, false, false, decision.CodeNotAnUpgrade},
	} {
		d := decision.Decide(tc.r, onDisk, profile)
		code := ""
		if len(d.Rejections) > 0 {
			code = d.Rejections[0].Code
		}
		if d.Accepted != tc.accepted || d.Measurable != tc.measurable || code != tc.code {
			t.Errorf("%s: accepted=%v measurable=%v code=%q, want %v/%v/%q", tc.name, d.Accepted, d.Measurable, code, tc.accepted, tc.measurable, tc.code)
		}
	}
}
