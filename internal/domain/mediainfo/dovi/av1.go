package dovi

import "bytes"

// ParseT35 unwraps the EMDF container in AV1 Dolby Vision metadata. Ported
// from quietvoid/dovi_tool, dolby_vision/src/av1 (MIT). Some demuxers
// consume the country code themselves.
func ParseT35(b []byte) (RPU, error) {
	b = bytes.TrimPrefix(b, []byte{0xb5})
	provider := []byte{0, 0x3b, 0, 0, 8, 0}
	if !bytes.HasPrefix(b, provider) {
		return RPU{}, ErrNotRPU
	}
	r := newBitReader(b[len(provider):])
	// Version, key, payload ID and extension, four absent options, discard flag.
	if r.bits(2) != 0 || r.bits(3) != 6 || r.bits(5) != 31 || emdfValue(r, 5) != 225 || r.bits(5) != 1 {
		return RPU{}, ErrNotRPU
	}
	n := emdfValue(r, 8)
	if n < 6 || n > 4096 || n > r.left()/8 {
		return RPU{}, ErrNotRPU
	}
	// The payload is unaligned and already unescaped. Its CRC protects
	// the facts we read, independently of the outer EMDF footer.
	raw := make([]byte, n+1)
	raw[0] = 0x19
	for i := 1; i <= n; i++ {
		raw[i] = byte(r.bits(8))
	}
	return parseUnescapedRPU(raw)
}

// emdfValue decodes variable_bits. Bound each step before shifting
// (width is 5 or 8), since neither field may exceed 4096.
func emdfValue(r *bitReader, width int) int {
	v := 0
	for {
		v += int(r.bits(width))
		more := r.flag()
		if !r.ok() || v > 4096 {
			return -1
		}
		if !more {
			return v
		}
		v = (v + 1) << width
	}
}

// IsHDR10PlusT35 recognises the registered Samsung ST 2094-40 prefix.
func IsHDR10PlusT35(b []byte) bool {
	return bytes.HasPrefix(b, []byte{0xb5, 0, 0x3c, 0, 1, 4})
}
