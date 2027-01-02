package sqlite

import (
	"testing"

	"github.com/pjunod/monarr/internal/domain/mediainfo"
)

// A measurement taken by an older prober is re-taken once the prober learns
// to read more (ADR 0031: Dolby Vision and HDR10+ reached files probed before
// it), whatever its source was taken from: the probe itself keeps a source a
// person stated.
func TestNeedsProbeAfterProberRevision(t *testing.T) {
	const size = 1 << 30
	rec := func(p mediainfo.Provenance, rev int) FileQuality {
		return FileQuality{Probed: true, Size: size, Provenance: p,
			Info: mediainfo.Info{Container: mediainfo.ContainerMKV, ProberRevision: rev,
				Video: &mediainfo.VideoInfo{Codec: "hevc", Width: 3840, Height: 2160}}}
	}
	h264 := rec(mediainfo.ProvenanceProbe, 1)
	h264.Info.Video = &mediainfo.VideoInfo{Codec: "h264", Width: 1920, Height: 1080}
	cases := []struct {
		name string
		f    FileQuality
		want bool
	}{
		{"current measurement", rec(mediainfo.ProvenanceProbe, mediainfo.ProberRevision), false},
		{"older measurement", rec(mediainfo.ProvenanceProbe, 2), true},
		{"pre-revision measurement", rec(mediainfo.ProvenanceProbe, 0), true},
		{"older implausible measurement", rec(mediainfo.ProvenanceImplausible, 0), true},
		{"older, source from the release", rec(mediainfo.ProvenanceRelease, 0), true},
		{"older, source from the file name", rec(mediainfo.ProvenanceFilename, 2), true},
		{"older, source stated by hand", rec(mediainfo.ProvenanceManual, 0), true},
		{"current, source from the release", rec(mediainfo.ProvenanceRelease, mediainfo.ProberRevision), false},
		// Revision 2 adds facts only for HEVC; an H.264 file is not re-read.
		{"older H.264 measurement", h264, false},
	}
	for _, tc := range cases {
		if got := tc.f.NeedsProbe(size); got != tc.want {
			t.Errorf("%s: NeedsProbe = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A file whose picture could not be measured gets no prober revision, so being
// behind the current one must not queue it on every scan.
func TestAnUnmeasuredRecordIsNotProbedForever(t *testing.T) {
	f := FileQuality{Probed: true, Size: 10, Provenance: mediainfo.ProvenanceFilename,
		Info: mediainfo.Info{Container: mediainfo.ContainerMKV, Video: &mediainfo.VideoInfo{Codec: "hevc"}}}
	if f.NeedsProbe(10) {
		t.Fatal("queued again although reading it changes nothing")
	}
	f.Info.Video.Width, f.Info.Video.Height = 3840, 2160
	if !f.NeedsProbe(10) {
		t.Fatal("a measured record from an old prober is not read again")
	}
}
