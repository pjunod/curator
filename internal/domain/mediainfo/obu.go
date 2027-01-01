package mediainfo

import (
	"math"

	"github.com/pjunod/monarr/internal/domain/mediainfo/dovi"
)

// AV1 allows non-minimal leb128 encodings up to eight bytes, but values
// must fit in 32 bits. Never borrow bytes from the next OBU or sample.
func readLEB128(c *cursor, end int64) (int64, bool) {
	var v int64
	for i := 0; i < 8 && c.pos < end; i++ {
		b, err := c.read(1)
		if err != nil {
			return 0, false
		}
		v |= int64(b[0]&127) << (7 * i)
		if b[0]&128 == 0 {
			return v, v <= math.MaxUint32
		}
	}
	return 0, false
}

// scanTemporalUnit steps over AV1 frame data by size. Only small metadata
// OBUs spend body bytes from the same budget as the container walker.
func scanTemporalUnit(c *cursor, start, end int64) frameFacts {
	var f frameFacts
	if end > c.size || c.seek(start) != nil {
		return f
	}
	for n := 0; n < maxAUNALs && c.pos < end; n++ {
		h, err := c.read(1)
		if err != nil || h[0]&0x80 != 0 {
			return f
		}
		if h[0]&4 != 0 && (c.pos >= end || c.skip(1) != nil) {
			return f
		}
		next := end
		if h[0]&2 != 0 {
			size, ok := readLEB128(c, end)
			if !ok || size > end-c.pos {
				return f
			}
			next = c.pos + size
		}
		if (h[0]>>3)&15 == 5 && next-c.pos <= maxNALBody {
			if typ, ok := readLEB128(c, next); ok && typ == 4 {
				b, err := c.read(next - c.pos)
				if err != nil {
					return f
				}
				// The OBU must include a country code, even though ParseT35
				// also supports demuxers which strip it.
				if len(b) > 0 && b[0] == 0xb5 {
					if dovi.IsHDR10PlusT35(b) {
						f.hdr10Plus = true
					} else if f.rpu == nil {
						if r, err := dovi.ParseT35(b); err == nil {
							f.rpu = &r
						}
					}
				}
			}
		}
		if c.seek(next) != nil || (f.rpu != nil && f.hdr10Plus) {
			break
		}
	}
	return f
}
