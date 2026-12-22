package codec

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"testing"

	"go.ymotongpoo.com/pbt"
)

// bitLengths is 0..64, for drawing a bit length uniformly: IntRange
// favours small values and would leave values over 32 bits rare.
var bitLengths = func() []int {
	l := make([]int, 65)
	for i := range l {
		l[i] = i
	}
	return l
}()

// genVLEValue draws a uint64 whose bit length is uniform over 0..64, so
// every encoded length from 1 to 9 bytes, and every width boundary, comes
// up often. A plain uniform uint64 would almost always need 9 bytes.
var genVLEValue = pbt.Bind(pbt.SampledFrom(bitLengths), func(bitLen int) pbt.Gen[uint64] {
	if bitLen == 0 {
		return pbt.Just[uint64](0)
	}
	lo := uint64(1) << (bitLen - 1)
	hi := uint64(math.MaxUint64) >> (64 - bitLen)
	return pbt.Uint64Range(lo, hi)
})

// TestVLERoundtrip checks that DecodeZ64 reads back what EncodeZ64 wrote,
// stops at the end of the encoding, and that the encoding is the shortest
// one: every byte except the last carries a continuation bit, the last
// clears it unless it is the 9th byte, whose top bit is payload, and the
// last is not a redundant zero.
func TestVLERoundtrip(t *testing.T) {
	pbt.Check(t, func(t *pbt.T) {
		v := genVLEValue.Draw(t, "v")
		trailer := pbt.BytesN(0, 3).Draw(t, "trailer")
		for n := 1; n <= maxZ64Bytes; n++ {
			t.Cover(SizeZ64(v) == n, 3, fmt.Sprintf("%d-byte encoding", n))
		}
		t.Cover(v >= 1<<63, 0.5, "9th byte carries bit 63")
		checkVLERoundtrip(t, v, trailer)
		// Bit 63 comes up in 1 case of 65, close enough to 0.5% that
		// deciding the coverage can take more than the 2,000 cases the
		// default 100 checks allow.
	}, pbt.CheckCoverage(), pbt.Checks(400))
}

func checkVLERoundtrip(t pbt.TB, v uint64, trailer []byte) {
	t.Helper()
	w := NewWriter(16)
	w.EncodeZ64(v)
	enc := bytes.Clone(w.Bytes())
	if len(enc) != SizeZ64(v) {
		t.Errorf("EncodeZ64(%#x) wrote %d bytes, SizeZ64 says %d", v, len(enc), SizeZ64(v))
		return
	}
	for i, b := range enc[:len(enc)-1] {
		if b&0x80 == 0 {
			t.Errorf("EncodeZ64(%#x) = % x: byte %d lacks the continuation bit", v, enc, i)
			return
		}
	}
	if last := enc[len(enc)-1]; len(enc) < maxZ64Bytes && last&0x80 != 0 {
		t.Errorf("EncodeZ64(%#x) = % x: last byte has the continuation bit", v, enc)
		return
	}
	if len(enc) > 1 && enc[len(enc)-1] == 0 {
		t.Errorf("EncodeZ64(%#x) = % x: overlong, the last byte is zero", v, enc)
		return
	}

	w.AppendBytes(trailer)
	r := NewReader(w.Bytes())
	got, err := r.DecodeZ64()
	if err != nil {
		t.Errorf("DecodeZ64(% x): %v", w.Bytes(), err)
		return
	}
	if got != v {
		t.Errorf("DecodeZ64(EncodeZ64(%#x)) = %#x", v, got)
		return
	}
	if r.Len() != len(trailer) {
		t.Errorf("DecodeZ64 of %#x left %d bytes, want the %d-byte trailer", v, r.Len(), len(trailer))
	}
}

// TestVLENarrowDecodersAgreeWithZ64 checks DecodeZ8, DecodeZ16 and
// DecodeZ32 on what EncodeZ64 wrote, which TestVLERoundtrip shows
// DecodeZ64 reads back: a value that fits the width decodes to itself,
// and one that does not fails with ErrOverflow.
func TestVLENarrowDecodersAgreeWithZ64(t *testing.T) {
	pbt.Check(t, func(t *pbt.T) {
		v := genVLEValue.Draw(t, "v")
		t.Cover(v <= math.MaxUint8, 5, "fits z8")
		t.Cover(v > math.MaxUint32, 20, "fits only z64")
		checkVLENarrow(t, v)
	}, pbt.CheckCoverage())
}

func checkVLENarrow(t pbt.TB, v uint64) {
	t.Helper()
	w := NewWriter(16)
	w.EncodeZ64(v)
	enc := w.Bytes()

	widths := []struct {
		name   string
		max    uint64
		decode func(*Reader) (uint64, error)
	}{
		{"DecodeZ8", math.MaxUint8, func(r *Reader) (uint64, error) { x, err := r.DecodeZ8(); return uint64(x), err }},
		{"DecodeZ16", math.MaxUint16, func(r *Reader) (uint64, error) { x, err := r.DecodeZ16(); return uint64(x), err }},
		{"DecodeZ32", math.MaxUint32, func(r *Reader) (uint64, error) { x, err := r.DecodeZ32(); return uint64(x), err }},
	}
	for _, wd := range widths {
		got, err := wd.decode(NewReader(enc))
		if v <= wd.max {
			if err != nil || got != v {
				t.Errorf("%s(% x) = %#x, %v; want %#x", wd.name, enc, got, err, v)
				return
			}
			continue
		}
		if !errors.Is(err, ErrOverflow) {
			t.Errorf("%s(% x) = %#x, %v; want ErrOverflow for %#x", wd.name, enc, got, err, v)
			return
		}
	}
}
