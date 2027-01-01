package mediainfo

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"
)

func obu(typ byte, b []byte) []byte {
	return append(binary.AppendUvarint([]byte{typ<<3 | 2}, uint64(len(b))), b...)
}

func TestTemporalUnit(t *testing.T) {
	r, err := os.ReadFile("dovi/testdata/av1/p84-01.bin")
	if err != nil {
		t.Fatal(err)
	}
	dv := obu(5, append([]byte{4, 0xb5}, r...))
	plus := []byte{4, 0xb5, 0, 0x3c, 0, 1, 4}
	for _, tc := range []struct {
		name     string
		b        []byte
		dv, plus bool
	}{
		{"skip frame", bytes.Join([][]byte{obu(1, []byte{1}), dv, obu(6, make([]byte, 2<<20)), obu(5, plus)}, nil), true, true},
		{"unsized extension", append([]byte{44, 0}, plus...), false, true},
		{"forbidden", append([]byte{128}, dv...), false, false},
		{"overflow", append([]byte{42, 128, 128, 128, 128, 16}, dv...), false, false},
		{"oversize", append(obu(5, append(plus, make([]byte, maxNALBody)...)), dv...), true, false},
		{"truncated", append(obu(5, plus), dv[:len(dv)-1]...), false, true},
		{"limit", append(bytes.Repeat([]byte{10, 0}, maxAUNALs), dv...), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCursor(bytes.NewReader(tc.b), int64(len(tc.b)), 4096)
			f := scanTemporalUnit(c, 0, c.size)
			if (f.rpu != nil) != tc.dv || f.hdr10Plus != tc.plus || c.spent > 2048 {
				t.Fatalf("%+v spent %d", f, c.spent)
			}
		})
	}
}
func FuzzTemporalUnit(f *testing.F) {
	f.Add(obu(5, []byte{4, 0xb5, 0, 0x3c, 0, 1, 4}))
	f.Fuzz(func(t *testing.T, b []byte) {
		c := newCursor(bytes.NewReader(b), int64(len(b)), 4096)
		scanTemporalUnit(c, 0, c.size)
		if c.spent > c.budget {
			t.Fatal(c.spent)
		}
	})
}
