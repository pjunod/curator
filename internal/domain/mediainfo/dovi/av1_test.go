package dovi

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// testdata/av1 comes from quietvoid/dovi_tool assets/av1-rpu (MIT).
func vector(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestT35(t *testing.T) {
	for _, name := range []string{"p5-01", "p84-01", "fel_orig"} {
		path := "testdata/av1/" + name
		b := vector(t, path+".bin")
		for _, data := range [][]byte{b, append([]byte{0xb5}, b...)} {
			got, err := ParseT35(data)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if name == "fel_orig" {
				if got.ELType != ELFEL {
					t.Fatal(got)
				}
				continue
			}
			want, err := ParseRPU(vector(t, path+"-ref.bin"))
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: %+v want %+v (%v)", name, got, want, err)
			}
		}
	}
}

// Inverse of libdovi's EMDF reader for regular RPUs up to 4097 bytes.
func wrapAV1(payload []byte) []byte {
	w := bitWriter{}
	w.put(6, 5)
	w.put(31, 5)
	w.put(6, 5)
	w.flag(true)
	w.put(1, 5)
	w.flag(false)
	w.put(1, 5)
	n := uint64(len(payload))
	if n >= 256 {
		w.put((n>>8)-1, 8)
		w.flag(true)
	}
	w.put(n&255, 8)
	w.flag(false)
	for _, x := range payload {
		w.put(uint64(x), 8)
	}
	w.put(0x400, 17)
	w.align()
	return append([]byte{0, 0x3b, 0, 0, 8, 0}, w.b...)
}

func TestT35RoundTrip(t *testing.T) {
	files, _ := filepath.Glob("testdata/*.bin")
	for _, file := range files {
		b := vector(t, file)
		want, err := ParseRPU(b)
		if err != nil {
			t.Fatal(err)
		}
		raw := unescape(trimStartCode(b))
		got, err := ParseT35(wrapAV1(raw[1:]))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: %+v want %+v (%v)", file, got, want, err)
		}
	}
}

func TestT35Invalid(t *testing.T) {
	b := vector(t, "testdata/av1/p5-01.bin")
	bad := append([]byte(nil), b...)
	bad[len(bad)-6] ^= 1
	for _, data := range [][]byte{bad, b[1:], b[:len(b)/2], wrapAV1(make([]byte, 4097))} {
		if _, err := ParseT35(data); !errors.Is(err, ErrNotRPU) {
			t.Fatal(err)
		}
	}
}
