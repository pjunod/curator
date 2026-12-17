package mediainfo_test

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pjunod/monarr/internal/domain/hdr"
	"github.com/pjunod/monarr/internal/domain/mediainfo"
)

// pqHVCC is an HEVCDecoderConfigurationRecord holding the SPS of a real UHD
// Blu-ray remux whose VUI says PQ (see dovi/sps_test.go).
func pqHVCC(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("dovi", "testdata", "uhd-remux-hdr10.sps.hex"))
	if err != nil {
		t.Fatal(err)
	}
	sps, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	rec := make([]byte, 23)
	rec[0], rec[17], rec[21], rec[22] = 1, 0x02, 0x03, 1 // 10-bit luma, 4-byte NAL lengths, one array
	rec = append(rec, 0x80|33, 0, 1, byte(len(sps)>>8), byte(len(sps)))
	return append(rec, sps...)
}

// HDR10 that only the bitstream states. mkvmerge writes no Colour element
// unless told to, so a UHD remux muxed that way measured as SDR and a profile
// preferring Dolby Vision saw nothing to improve on. The container still
// wins when it states a transfer of its own.
func TestHEVCStreamTransferWhenTheContainerStatesNone(t *testing.T) {
	colour := func(transfer uint64) []byte {
		return ebml(0x55B0, ebml(0x55BA, be(transfer)))
	}
	mkv := func(colourEl []byte) []byte {
		video := ebml(0xE0, ebml(0xB0, be(3840)), ebml(0xBA, be(2160)), colourEl)
		track := ebml(0xAE,
			ebml(0x83, be(1)),
			ebml(0x86, []byte("V_MPEGH/ISO/HEVC")),
			ebml(0x63A2, pqHVCC(t)), // CodecPrivate
			video,
		)
		return buildMatroska(
			ebml(0x1549A966, ebml(0x2AD7B1, be(1000000)), ebml(0x4489, f64(7200000))),
			ebml(0x1654AE6B, track),
		)
	}
	colr := func(transfer uint16) []byte {
		body := make([]byte, 11)
		copy(body, "nclx")
		binary.BigEndian.PutUint16(body[6:], transfer)
		return box("colr", body)
	}
	mp4 := func(after ...[]byte) []byte {
		sub := append([][]byte{box("hvcC", pqHVCC(t))}, after...)
		return buildMP4(mvhd(1000, 60_000), trak("vide", box("stsd", stsd(visualEntry("hvc1", 3840, 2160, sub...)))))
	}

	for _, tc := range []struct {
		name string
		file []byte
		want hdr.Tier
	}{
		{"MKV without Colour reads the VUI", mkv(nil), hdr.TierHDR10},
		{"MKV Colour unspecified defers to the VUI", mkv(colour(2)), hdr.TierHDR10},
		{"MKV Colour stating BT.709 wins", mkv(colour(1)), hdr.TierSDR},
		{"MKV Colour stating PQ", mkv(colour(16)), hdr.TierHDR10},
		{"MP4 without colr reads the VUI", mp4(), hdr.TierHDR10},
		{"MP4 colr after hvcC still wins", mp4(colr(1)), hdr.TierSDR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info, err := mediainfo.Probe(bytes.NewReader(tc.file), int64(len(tc.file)))
			if err != nil {
				t.Fatalf("Probe: %v", err)
			}
			if info.Video == nil {
				t.Fatal("no video track")
			}
			if got := info.HDRTier(); got != tc.want {
				t.Errorf("tier = %q (HDR %v), want %q", got, info.Video.HDR, tc.want)
			}
		})
	}
}

// Revision 3 re-reads only the HEVC records it can change: those that found
// no HDR10 or HLG transfer.
func TestRevision3RereadsHEVCWithoutATransfer(t *testing.T) {
	rec := func(rev int, codec string, hdrs ...string) mediainfo.Info {
		return mediainfo.Info{ProberRevision: rev, Video: &mediainfo.VideoInfo{Codec: codec, Width: 3840, Height: 2160, HDR: hdrs}}
	}
	for _, tc := range []struct {
		name string
		info mediainfo.Info
		want bool
	}{
		{"rev 2 HEVC measured SDR", rec(2, "hevc"), true},
		{"rev 2 HEVC with DV but no base transfer", rec(2, "hevc", mediainfo.DV), true},
		{"rev 2 HEVC already HDR10", rec(2, "hevc", mediainfo.HDR10), false},
		{"rev 2 HEVC already HLG", rec(2, "hevc", mediainfo.HLG), false},
		{"rev 1 HEVC HDR10 still needs the RPU read", rec(1, "hevc", mediainfo.HDR10), true},
		{"rev 2 H.264", rec(2, "h264"), false},
		{"current revision", rec(mediainfo.ProberRevision, "hevc"), false},
	} {
		if got := tc.info.Outdated(); got != tc.want {
			t.Errorf("%s: Outdated = %v, want %v", tc.name, got, tc.want)
		}
	}
}
