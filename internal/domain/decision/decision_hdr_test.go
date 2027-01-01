package decision_test

import (
	"testing"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/decision"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/parser"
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

// A file measured SDR under a profile that asks for HDR is left for a measured
// HDR release at the same resolution, whatever its source; the name alone only
// earns a probe, a lower resolution never wins, and a refusal names the
// comparison that decided it rather than blaming the HDR order for a
// downgrade it never judged.
func TestLeavingSDRAtTheSameResolution(t *testing.T) {
	remux := quality.Quality{Source: quality.SourceRemux, Resolution: 2160}
	encode := quality.Quality{Source: quality.SourceBluray, Resolution: 2160}
	web := quality.Quality{Source: quality.SourceWEBDL, Resolution: 2160}
	web1080 := quality.Quality{Source: quality.SourceWEBDL, Resolution: 1080}
	profile := quality.Profile{Name: "Best", UpgradesAllowed: true,
		Target:   quality.Quality{Source: quality.SourceRemux, Resolution: 2160},
		HDROrder: []hdr.Tier{hdr.TierDVP7FEL, hdr.TierDVP7MEL, hdr.TierDVP8, hdr.TierHDR10Plus, hdr.TierHDR10}}
	episode := domain.EpisodeWantable{Item: 1, Profile: 1, Mon: true, Files: true, Have: &remux, Verified: true,
		HDR: hdr.TierSDR, Season: 1, Episode: 1}
	season := domain.SeasonWantable{Item: 1, Profile: 1, Mon: true, Season: 1, Episodes: []domain.EpisodeWantable{episode}}
	named := hdr.Evidence{Tier: hdr.TierDVP8, Confidence: hdr.ConfidenceMedium}
	stated := hdr.Evidence{Tier: hdr.TierDVP8, Confidence: hdr.ConfidenceHigh}

	for _, tc := range []struct {
		name       string
		r          decision.Release
		accepted   bool
		measurable bool
		reason     string
	}{
		{"named DV P8 encode waits for a probe", decision.Release{Quality: encode, HDR: named}, false, true,
			"Bluray 2160p (DV P8) may improve on SDR; only a measurement can say"},
		{"a name stating P8 still waits for a probe", decision.Release{Quality: web, HDR: stated}, false, true, ""},
		{"measured DV P8 encode leaves SDR", decision.Release{Quality: encode, HDR: hdr.Measure(hdr.TierDVP8)}, true, false, ""},
		{"measured HDR10 WEB-DL leaves SDR", decision.Release{Quality: web, HDR: hdr.Measure(hdr.TierHDR10)}, true, false, ""},
		{"measured SDR encode does not", decision.Release{Quality: encode, HDR: hdr.Measure(hdr.TierSDR)}, false, false,
			"Bluray 2160p (SDR) is below the Remux 2160p (SDR) already here"},
		{"a lower resolution never wins", decision.Release{Quality: web1080, HDR: hdr.Measure(hdr.TierDVP8)}, false, false,
			"WEB-DL 1080p (DV P8) is below the Remux 2160p (SDR) already here; better HDR never makes up for a lower resolution"},
	} {
		d := decision.Decide(tc.r, season, profile)
		reason := ""
		if len(d.Rejections) > 0 {
			reason = d.Rejections[0].Reason
		}
		if d.Accepted != tc.accepted || d.Measurable != tc.measurable || (tc.reason != "" && reason != tc.reason) {
			t.Errorf("%s: accepted=%v measurable=%v reason=%q, want %v/%v/%q",
				tc.name, d.Accepted, d.Measurable, reason, tc.accepted, tc.measurable, tc.reason)
		}
	}
}

// Between HDR tiers source still decides first, and the refusal says so.
func TestHDRTiersStillYieldToSource(t *testing.T) {
	remux := quality.Quality{Source: quality.SourceRemux, Resolution: 2160}
	encode := quality.Quality{Source: quality.SourceBluray, Resolution: 2160}
	profile := quality.Profile{Name: "Best", UpgradesAllowed: true,
		Target:   quality.Quality{Source: quality.SourceRemux, Resolution: 2160},
		HDROrder: []hdr.Tier{hdr.TierDVP7FEL, hdr.TierDVP7MEL, hdr.TierDVP8, hdr.TierHDR10Plus, hdr.TierHDR10}}
	onDisk := domain.MovieWantable{Item: 1, Profile: 1, Mon: true, Files: true, Have: &remux, Verified: true, HDR: hdr.TierHDR10}
	d := decision.Decide(decision.Release{Quality: encode, HDR: hdr.Measure(hdr.TierDVP8)}, onDisk, profile)
	want := "Bluray 2160p (DV P8) is below the Remux 2160p (HDR10) already here; between HDR formats the source decides first"
	if d.Accepted || len(d.Rejections) == 0 || d.Rejections[0].Reason != want {
		t.Fatalf("got %+v, want refusal %q", d, want)
	}
}

// An equal-quality DV release over an SDR file is probed even while the
// quality target is unmet; it used to be refused unprobed.
func TestHDRProbeDoesNotWaitForTheQualityTarget(t *testing.T) {
	encode := quality.Quality{Source: quality.SourceBluray, Resolution: 2160}
	profile := quality.Profile{Name: "Best", UpgradesAllowed: true,
		Target:   quality.Quality{Source: quality.SourceRemux, Resolution: 2160},
		HDROrder: []hdr.Tier{hdr.TierDVP7FEL, hdr.TierDVP7MEL, hdr.TierDVP8, hdr.TierHDR10Plus, hdr.TierHDR10}}
	onDisk := domain.MovieWantable{Item: 1, Profile: 1, Mon: true, Files: true, Have: &encode, Verified: true, HDR: hdr.TierSDR}
	d := decision.Decide(decision.Release{Quality: encode, HDR: hdr.Evidence{Tier: hdr.TierDVP8, Confidence: hdr.ConfidenceMedium}}, onDisk, profile)
	if !d.Measurable {
		t.Fatalf("got %+v, want a Measurable refusal", d)
	}
}

// An upgrade that would vanish if the release turned out SDR is marked, so a
// grab path measures it first; one that stands whatever it measures is not.
func TestUpgradeRestingOnUnmeasuredHDRIsMarked(t *testing.T) {
	web := quality.Quality{Source: quality.SourceWEBDL, Resolution: 2160}
	low := quality.Quality{Source: quality.SourceWEBDL, Resolution: 1080}
	bluray := quality.Quality{Source: quality.SourceBluray, Resolution: 2160}
	profile := quality.Profile{Name: "Best", UpgradesAllowed: true, Target: bluray,
		HDROrder: []hdr.Tier{hdr.TierDVP8, hdr.TierHDR10}}
	named := hdr.Claimed(hdr.Claim{Formats: []string{hdr.FormatHDR10}})
	for _, tc := range []struct {
		name     string
		release  decision.Release
		have     quality.Quality
		held     hdr.Tier
		unproven bool
	}{
		{"named HDR10 over the same quality in SDR", decision.Release{Quality: web, HDR: named}, web, hdr.TierSDR, true},
		{"measured HDR10 over SDR", decision.Release{Quality: web, HDR: hdr.Measure(hdr.TierHDR10)}, web, hdr.TierSDR, false},
		{"better source, silent name, over HDR10", decision.Release{Quality: bluray}, web, hdr.TierHDR10, true},
		{"better resolution over SDR", decision.Release{Quality: web, HDR: named}, low, hdr.TierSDR, false},
	} {
		have := tc.have
		w := domain.MovieWantable{Item: 1, Profile: 1, Mon: true, Files: true, Have: &have, Verified: true, HDR: tc.held}
		d := decision.Decide(tc.release, w, profile)
		if !d.Accepted || d.HDRUnproven != tc.unproven {
			t.Errorf("%s: %+v, want accepted with unproven=%v", tc.name, d, tc.unproven)
		}
	}
}

func TestHeldAV1DV(t *testing.T) {
	web := quality.Quality{Resolution: 2160, Source: quality.SourceWEBDL}
	remux := quality.Quality{Resolution: 2160, Source: quality.SourceRemux}
	p := quality.Profile{UpgradesAllowed: true, Target: remux, HDROrder: []hdr.Tier{hdr.TierDVP7FEL, hdr.TierDVP7MEL, hdr.TierDVP8, hdr.TierHDR10Plus, hdr.TierHDR10}}
	w := domain.MovieWantable{Mon: true, Files: true, Have: &web, Verified: true}
	for _, w.HDR = range []hdr.Tier{hdr.TierDVP10, hdr.TierDVP10Any, hdr.TierDVP10NoBase} {
		for _, tier := range []hdr.Tier{hdr.TierHDR10, hdr.TierDVP8, hdr.TierDVP7FEL, hdr.TierSDR} {
			r := decision.Release{Quality: web, HDR: hdr.Measure(tier)}
			if tier == hdr.TierSDR {
				r.Quality = remux
			}
			if d := decision.Decide(r, w, p); d.Accepted || d.Measurable {
				t.Errorf("%s replaces %s", tier, w.HDR)
			}
		}
	}
	p.HDROrder = append([]hdr.Tier{hdr.TierDVP10}, p.HDROrder...)
	if d := decision.Decide(decision.Release{Quality: web, HDR: hdr.Measure(hdr.TierDVP10)}, w, p); !d.Accepted {
		t.Fatal(d)
	}
}

func TestProfile10NameRefusal(t *testing.T) {
	q := quality.Quality{Source: quality.SourceWEBDL, Resolution: 2160}
	w := domain.MovieWantable{Mon: true, Files: true, Have: &q, Verified: true, HDR: hdr.TierHDR10}
	for _, tag := range []string{"DV.HDR10.AV1", "DV.AV1"} {
		p := quality.Profile{Target: q, UpgradesAllowed: true, HDROrder: []hdr.Tier{hdr.TierDVP10, hdr.TierHDR10}, HDRReject: []hdr.Tier{hdr.TierDVP10NoBase}}
		r := decision.Release{Quality: q, HDR: hdr.Claimed(parser.Parse("Title.2021.2160p.WEB-DL." + tag + "-GRP").HDR)}
		if d := decision.Decide(r, w, p); !d.Measurable {
			t.Fatal(tag, d)
		}
		p.HDRReject = append(p.HDRReject, hdr.TierDVP10)
		if d := decision.Decide(r, w, p); d.Measurable || len(d.Rejections) == 0 || d.Rejections[0].Code != decision.CodeHDRRejected {
			t.Fatal(tag, d)
		}
	}
}
