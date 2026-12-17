package dovi

import (
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// uhdRemuxSPS is the SPS of a real UHD Blu-ray remux muxed by mkvmerge 45
// without a Matroska Colour element: HDR10 only in the bitstream. It carries
// scaling lists and inter-predicted short-term RPS sets, the two parts of the
// syntax a parser most often gets wrong.
func uhdRemuxSPS(t testing.TB) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/uhd-remux-hdr10.sps.hex")
	if err != nil {
		t.Fatal(err)
	}
	sps, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return sps
}

// hvcc wraps NAL units in an HEVCDecoderConfigurationRecord, one array each.
func hvcc(nals ...[]byte) []byte {
	rec := make([]byte, 23)
	rec[0] = 1
	rec[21] = 0x03 // lengthSizeMinusOne = 3
	rec[22] = byte(len(nals))
	for _, n := range nals {
		rec = append(rec, 0x80|byte((n[0]>>1)&0x3F), 0, 1, byte(len(n)>>8), byte(len(n)))
		rec = append(rec, n...)
	}
	return rec
}

func TestSPSTransferReadsPQFromARealRemux(t *testing.T) {
	sps := uhdRemuxSPS(t)
	if tr, ok := SPSTransfer(sps); !ok || tr != 16 {
		t.Fatalf("SPSTransfer = %d, %v; want 16 (PQ)", tr, ok)
	}
	vps := []byte{32 << 1, 0x01, 0x0C, 0x01}
	if tr, ok := HVCCTransfer(hvcc(vps, sps)); !ok || tr != 16 {
		t.Fatalf("HVCCTransfer = %d, %v; want 16 (PQ) after skipping the VPS array", tr, ok)
	}
}

func TestSPSTransferRefusesWhatItCannotRead(t *testing.T) {
	sps := uhdRemuxSPS(t)
	if _, ok := HVCCTransfer(hvcc([]byte{32 << 1, 0x01, 0x0C})); ok {
		t.Error("a record with no SPS reported a transfer")
	}
	if _, ok := SPSTransfer(append([]byte{34 << 1, 0x01}, sps[2:]...)); ok {
		t.Error("a PPS was read as an SPS")
	}
	if _, ok := HVCCTransfer(nil); ok {
		t.Error("an empty record reported a transfer")
	}
	// Truncated anywhere before the colour description, it never guesses.
	full := hvcc(sps)
	for n := 0; n < len(full); n++ {
		if tr, ok := HVCCTransfer(full[:n]); ok && tr != 16 {
			t.Fatalf("prefix %d read transfer %d", n, tr)
		}
	}
	for n := 0; n < 40; n++ {
		if _, ok := SPSTransfer(sps[:n]); ok {
			t.Fatalf("an SPS cut at %d bytes reported a transfer", n)
		}
	}
}

func FuzzHVCCTransfer(f *testing.F) {
	f.Add(hvcc(uhdRemuxSPS(f)))
	f.Add(hvcc([]byte{33 << 1, 0x01, 0xFF, 0xFF, 0xFF}))
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = HVCCTransfer(b)
		_, _ = SPSTransfer(b)
	})
}
