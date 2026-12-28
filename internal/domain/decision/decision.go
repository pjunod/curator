// Package decision is the pure "grab this or not" engine (blueprint §4.3).
// Every rejection carries a machine-readable code surfaced in the UI —
// upstream's interactive-search rejection notes, kept structural.
package decision

import (
	"fmt"

	"github.com/pjunod/monarr/internal/domain"
	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/language"
	"github.com/pjunod/monarr/internal/domain/quality"
)

// Rejection codes. These surface only in monarr's own UI — the compat shim
// never carried them — so they follow the profile vocabulary of ADR 0014
// rather than the allowed-list one they replaced.
const (
	CodeUnmonitored    = "unmonitored"
	CodeQualityUnknown = "quality_unknown"
	CodeAboveTarget    = "above_target"
	// CodeSourceNotAllowed covers sources a profile refuses outright rather
	// than by rank: a cinema recording under any real target, or a format
	// from the wrong family (an M4B offered against an Ebook profile).
	CodeSourceNotAllowed = "source_not_allowed"
	CodeBelowFloor       = "below_floor"
	CodeNotAnUpgrade     = "not_an_upgrade"
	CodeTargetMet        = "target_met"
	CodeUpgradesOff      = "upgrades_disabled"
	// CodeUnverified is the state ADR 0013 §5 named: files are on disk but
	// their quality could not be measured. Automation declines rather than
	// guess, because guessing here means deleting a file that might be
	// perfect. Interactive search still lists the candidate with this reason
	// attached, and a manual grab is never gated at all.
	CodeUnverified = "on_disk_unverified"
	// CodeSizeImplausible is the release-side twin of ADR 0013's file checks:
	// the advertised size cannot hold what the name claims. Unlike every other
	// code here it says nothing about the profile — the release would be
	// perfectly acceptable if it were real.
	CodeSizeImplausible = "size_implausible"
	// CodeLanguageNotWanted is the release-side language rule (ADR 0022):
	// the name advertises soundtracks, none of which the profile requires.
	// A German-only release cannot fix a library that wants English, at any
	// resolution.
	CodeLanguageNotWanted = "language_not_wanted"
	// CodeHDRRejected is the profile's HDR refusal list (ADR 0031 §4): a
	// release measured, or named outright, as a tier the profile never takes.
	CodeHDRRejected = "hdr_rejected"
	// CodeHDRUnmeasured is an HDR-only upgrade the name can only suggest:
	// "DV" on a remux may be the FEL the profile prefers or a profile it
	// ranks below the file on disk. A guess never replaces a measurement
	// (ADR 0013 §5), so the release waits for the pre-flight probe; the
	// Decision is Measurable, and every grab path probes it before refusing.
	CodeHDRUnmeasured = "hdr_unmeasured"
)

// Rejection is one machine-readable reason a release was declined.
type Rejection struct {
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// Decision is the engine's verdict for one release against one wantable.
type Decision struct {
	Accepted   bool        `json:"accepted"`
	IsUpgrade  bool        `json:"isUpgrade"`
	Rejections []Rejection `json:"rejections"`
	// Measurable marks a refusal a pre-flight measurement could overturn
	// (CodeHDRUnmeasured): the release is refused on its name, and a grab
	// path that can probe measures it and decides again on what it is.
	Measurable bool `json:"measurable,omitempty"`
	// HDRUnproven marks an upgrade that stands only while the release is not
	// SDR, on a release nobody has measured: a name stating HDR10 over an SDR
	// file, or a better source over an HDR one. If the name is wrong the
	// import gains nothing and the release looks like an upgrade again, so a
	// grab path that can probe measures it first.
	HDRUnproven bool `json:"hdrUnproven,omitempty"`
}

func rejected(code, format string, args ...any) Decision {
	return Decision{Rejections: []Rejection{{Code: code, Reason: fmt.Sprintf(format, args...)}}}
}

// Release is what the engine knows about a candidate: the quality its name
// claims, the languages its name advertises (ADR 0022), and its HDR (ADR
// 0031) — the name's claim, or a pre-flight probe's measurement of the
// release's first bytes when there is one.
type Release struct {
	Quality   quality.Quality
	Languages []string
	HDR       hdr.Evidence
}

// Decide evaluates a release against a wantable's profile and what is
// already on disk. Pure: no I/O, no clock.
//
// The order of the checks is the order of the questions: is this thing wanted
// at all, do we know what the release is, would this profile ever take it,
// and only then — is it better than what is already there.
func Decide(r Release, w domain.Wantable, profile quality.Profile) Decision {
	q := r.Quality
	if !w.Monitored() {
		return rejected(CodeUnmonitored, "not monitored")
	}
	if (q.Source == quality.SourceUnknown || q.Source == "") && q.Resolution == 0 {
		return rejected(CodeQualityUnknown, "could not determine quality from the release name")
	}
	if !profile.Acceptable(q) {
		switch {
		case quality.IsScreenCapture(q.Source) && !quality.IsScreenCapture(profile.Target.Source):
			return rejected(CodeSourceNotAllowed,
				"%s is not allowed by profile %q: a recording of a screening is not a copy of the film",
				q.Display(), profile.Name)
		case !sameFamily(q, profile.Target):
			return rejected(CodeSourceNotAllowed, "%s is not allowed by profile %q, which targets %s",
				q.Display(), profile.Name, profile.Target.Display())
		case profile.Floor != nil && quality.Rank(q) < quality.Rank(*profile.Floor):
			return rejected(CodeBelowFloor, "%s is below the floor (%s) of profile %q",
				q.Display(), profile.Floor.Display(), profile.Name)
		default:
			return rejected(CodeAboveTarget, "%s is above the target (%s) of profile %q",
				q.Display(), profile.Target.Display(), profile.Name)
		}
	}

	if !profile.LanguageAcceptable(r.Languages) {
		return rejected(CodeLanguageNotWanted, "%s audio; profile %q requires %s",
			language.DisplayList(r.Languages), profile.Name, language.DisplayList(profile.Languages))
	}

	if !profile.HDRAcceptable(r.HDR) {
		how := "named"
		if r.HDR.Measured {
			how = "measured"
		}
		return rejected(CodeHDRRejected, "%s %s; profile %q never takes it", how, r.HDR.Tier.Label(), profile.Name)
	}

	current, have := w.CurrentQuality()
	if !have {
		// Nothing KNOWN on disk. That is two different situations, and
		// conflating them is the bug ADR 0013 exists to fix: a missing item
		// should be hunted, and an item whose files exist but could not be
		// measured must not be — replacing a file we cannot read means
		// deleting something that might already be perfect.
		if w.OnDisk() {
			return rejected(CodeUnverified,
				"files are on disk but their quality could not be determined")
		}
		return Decision{Accepted: true}
	}

	verified := w.SourceVerified()
	audio := w.AudioLanguages()
	currentHDR := w.CurrentHDR()
	languageMet := profile.LanguageMet(audio)
	if profile.Met(current, verified) && languageMet && profile.HDRMet(currentHDR) {
		if !verified {
			return rejected(CodeTargetMet,
				"already at the target resolution with %s (source unverified)", current.Display())
		}
		return rejected(CodeTargetMet, "target already met with %s", current.Display())
	}
	if !profile.UpgradesAllowed {
		return rejected(CodeUpgradesOff, "already have %s and upgrades are disabled", current.Display())
	}
	if !profile.Upgrade(q, r.Languages, r.HDR, current, verified, audio, currentHDR) {
		// A release whose HDR is not measured, but could measure as a tier
		// that would upgrade, waits for a measurement. That holds whether or
		// not the quality target is met, and for a name stating its tier
		// outright too: leaving SDR for HDR at a lower source takes a
		// measurement, never a name.
		if !r.HDR.Measured {
			for _, t := range r.HDR.Tier.Possible() {
				if profile.Upgrade(q, r.Languages, hdr.Measure(t), current, verified, audio, currentHDR) {
					d := rejected(CodeHDRUnmeasured, "%s (%s) may improve on %s; only a measurement can say",
						q.Display(), r.HDR.Tier.Label(), currentHDR.Label())
					d.Measurable = true
					return d
				}
			}
		}
		return rejected(CodeNotAnUpgrade, "%s", notAnUpgrade(q, r.HDR.Tier, current, currentHDR, profile))
	}
	unproven := !r.HDR.Measured &&
		!profile.Upgrade(q, r.Languages, hdr.Measure(hdr.TierSDR), current, verified, audio, currentHDR)
	return Decision{Accepted: true, IsUpgrade: true, HDRUnproven: unproven}
}

// notAnUpgrade says why a release does not improve on what is on disk, naming
// the comparison that actually decided it. Resolution and source come before
// the HDR order (ADR 0031 §4; leaving SDR is the one exception, and never
// across resolutions), so a release below the file's quality is refused for
// that — reading "DV P8 does not improve on SDR" there blames the HDR order
// for a downgrade it never got to judge.
func notAnUpgrade(q quality.Quality, release hdr.Tier, current quality.Quality, currentHDR hdr.Tier,
	profile quality.Profile) string {
	name := q.Display()
	if release != hdr.TierUnknown {
		name += " (" + release.Label() + ")"
	}
	have := current.Display()
	if currentHDR != hdr.TierUnknown {
		have += " (" + currentHDR.Label() + ")"
	}
	hdrBetter := profile.HDRImproves(release, currentHDR)
	switch {
	case quality.ResolutionBelow(q, current) && hdrBetter:
		return fmt.Sprintf("%s is below the %s already here; better HDR never makes up for a lower resolution",
			name, have)
	case quality.Rank(q) < quality.Rank(current) && hdrBetter:
		return fmt.Sprintf("%s is below the %s already here; between HDR formats the source decides first",
			name, have)
	case quality.Rank(q) < quality.Rank(current):
		return fmt.Sprintf("%s is below the %s already here", name, have)
	case release == hdr.TierSDR && profile.HeldAboveSDR(currentHDR):
		return fmt.Sprintf("%s would replace the %s already here with SDR; a better source never makes up for losing HDR",
			name, have)
	case len(profile.HDROrder) > 0 && release != hdr.TierUnknown && currentHDR != hdr.TierUnknown && !hdrBetter:
		return fmt.Sprintf("%s does not improve on %s: profile %q ranks %s no higher than %s",
			name, have, profile.Name, release.Label(), currentHDR.Label())
	}
	return fmt.Sprintf("%s does not improve on %s", name, have)
}

// sameFamily reports whether two qualities are even comparable: video with
// video, ebooks with ebooks, audiobooks with audiobooks.
func sameFamily(a, b quality.Quality) bool {
	if quality.IsEbookFormat(a.Source) != quality.IsEbookFormat(b.Source) {
		return false
	}
	return quality.IsAudiobookFormat(a.Source) == quality.IsAudiobookFormat(b.Source)
}
