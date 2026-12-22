package codec

import (
	"bytes"
	"errors"
	"math"
	"testing"
)

// Golden vectors matching the reference codec (zenoh-codec/src/core/zint.rs):
// LEB128 capped at 9 bytes, with the 9th byte carrying 8 raw payload bits.
var vleGolden = []struct {
	v        uint64
	expected []byte
}{
	{0, []byte{0x00}},
	{1, []byte{0x01}},
	{127, []byte{0x7F}},
	{128, []byte{0x80, 0x01}},
	{300, []byte{0xAC, 0x02}},
	{16383, []byte{0xFF, 0x7F}},
	{16384, []byte{0x80, 0x80, 0x01}},
	{0xFFFFFFFF, []byte{0xFF, 0xFF, 0xFF, 0xFF, 0x0F}},
	// 2^56-1: largest value that fits in 8 bytes.
	{0x00FFFFFFFFFFFFFF, []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x7F}},
	// 2^56: first value needing the 9th byte.
	{0x0100000000000000, []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01}},
	// 2^63-1: bit 7 of the 9th byte still clear.
	{0x7FFFFFFFFFFFFFFF, []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x7F}},
	// 2^63: bit 7 of the 9th byte is payload (bit 63), not continuation.
	{0x8000000000000000, []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80}},
	// An NTP64 timestamp (seconds since 1900 in the upper 32 bits) always
	// has bit 63 set in the current era; this shape must round-trip.
	{0xEDA1C2B300000000, []byte{0x80, 0x80, 0x80, 0x80, 0xB0, 0xD6, 0xF0, 0xD0, 0xED}},
	{0xFFFFFFFFFFFFFFFF, []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}},
}

func TestEncodeZ64Golden(t *testing.T) {
	for _, g := range vleGolden {
		w := NewWriter(10)
		w.EncodeZ64(g.v)
		if !bytes.Equal(w.Bytes(), g.expected) {
			t.Errorf("EncodeZ64(%d) = % x, want % x", g.v, w.Bytes(), g.expected)
		}
	}
}

// TestDecodeZ64Golden appends one byte to each vector: it belongs to the
// next field, even after a 9th byte that has bit 7 set.
func TestDecodeZ64Golden(t *testing.T) {
	for _, g := range vleGolden {
		r := NewReader(append(bytes.Clone(g.expected), 0x01))
		got, err := r.DecodeZ64()
		if err != nil {
			t.Fatalf("DecodeZ64(% x): %v", g.expected, err)
		}
		if got != g.v {
			t.Errorf("DecodeZ64(% x) = %d, want %d", g.expected, got, g.v)
		}
		if r.Len() != 1 {
			t.Errorf("DecodeZ64(% x) left %d bytes unread, want the 1 appended", g.expected, r.Len())
		}
	}
}

func TestSizeZ64(t *testing.T) {
	for _, g := range vleGolden {
		if got := SizeZ64(g.v); got != len(g.expected) {
			t.Errorf("SizeZ64(%d) = %d, want %d", g.v, got, len(g.expected))
		}
	}
}

func TestDecodeZ32Overflow(t *testing.T) {
	// Encoding of 2^32 requires 5 bytes with the 5th byte still having bit 7 set
	// or value > 32 bits. Use raw bytes to force overflow.
	// 2^32 = 0x1_0000_0000 → VLE: 0x80 0x80 0x80 0x80 0x10
	r := NewReader([]byte{0x80, 0x80, 0x80, 0x80, 0x10})
	if _, err := r.DecodeZ32(); !errors.Is(err, ErrOverflow) {
		t.Errorf("expected ErrOverflow, got %v", err)
	}
}

func TestDecodeZ16Overflow(t *testing.T) {
	// 65536 = 0x10000 → VLE: 0x80 0x80 0x04
	r := NewReader([]byte{0x80, 0x80, 0x04})
	if _, err := r.DecodeZ16(); !errors.Is(err, ErrOverflow) {
		t.Errorf("expected ErrOverflow, got %v", err)
	}
}

// TestDecodeMaxValues: the largest value of each narrower type is not an
// overflow.
func TestDecodeMaxValues(t *testing.T) {
	w := NewWriter(8)
	w.EncodeZ32(math.MaxUint32)
	w.EncodeZ16(math.MaxUint16)
	r := NewReader(w.Bytes())
	if v, err := r.DecodeZ32(); err != nil || v != math.MaxUint32 {
		t.Errorf("DecodeZ32 = %#x, %v; want %#x", v, err, uint32(math.MaxUint32))
	}
	if v, err := r.DecodeZ16(); err != nil || v != math.MaxUint16 {
		t.Errorf("DecodeZ16 = %#x, %v; want %#x", v, err, math.MaxUint16)
	}
}

func TestDecodeZ64Truncated(t *testing.T) {
	r := NewReader([]byte{0x80}) // continuation bit set but no follow-up
	if _, err := r.DecodeZ64(); !errors.Is(err, ErrUnexpectedEOF) {
		t.Errorf("expected ErrUnexpectedEOF, got %v", err)
	}
}

func FuzzDecodeZ64(f *testing.F) {
	for _, g := range vleGolden {
		f.Add(g.expected)
	}
	f.Fuzz(func(t *testing.T, input []byte) {
		r := NewReader(input)
		_, _ = r.DecodeZ64() // must not panic
	})
}
