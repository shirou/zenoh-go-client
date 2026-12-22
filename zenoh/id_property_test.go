package zenoh

import (
	"bytes"
	"math/big"
	"slices"
	"strings"
	"testing"

	"go.ymotongpoo.com/pbt"

	"github.com/shirou/zenoh-go-client/internal/wire"
)

// The properties in this file check the conversions of Id against
// math/big: an Id is a non-zero number below 2^128, its wire bytes are
// the number in little-endian order without zero high-order bytes, and
// its string is the lowercase hex zenoh-rust prints.

// genIDNumber draws a non-zero number below 2^128. Its bit length is
// drawn first, so that short and full-width ids both come up.
var genIDNumber = pbt.Custom("id number", func(t *pbt.T) *big.Int {
	bits := pbt.IntRange(1, 128).Draw(t, "bits")
	n := new(big.Int).SetBytes(pbt.BytesN(16, 16).Draw(t, "random bits"))
	n.Rsh(n, uint(128-bits))
	return n.SetBit(n, bits-1, 1)
})

// littleEndian returns n's bytes, least significant first, padded with
// pad zero high-order bytes.
func littleEndian(n *big.Int, pad int) []byte {
	b := n.Bytes()
	slices.Reverse(b)
	return append(b, make([]byte, pad)...)
}

func TestIdConversionsAgreeWithBigInt(t *testing.T) {
	pbt.Check(t, pbt.ForAll(genIDNumber, func(t *pbt.T, n *big.Int) {
		le := littleEndian(n, 0)
		pad := pbt.IntRange(0, 16-len(le)).Draw(t, "zero bytes")
		hexStr := n.Text(16)

		in := littleEndian(n, pad)
		id, err := NewIdFromBytes(in)
		if err != nil {
			t.Fatalf("NewIdFromBytes(% x): %v", in, err)
		}
		clear(in) // the Id must hold its own copy
		if !bytes.Equal(id.Bytes(), le) || id.Len() != len(le) || id.IsZero() {
			t.Fatalf("Bytes() = % x, Len() = %d, IsZero() = %v, want % x, %d, false", id.Bytes(), id.Len(), id.IsZero(), le, len(le))
		}
		if id.String() != hexStr {
			t.Fatalf("String() = %q, want %q", id.String(), hexStr)
		}

		// Rust's own spelling, and spellings Rust refuses but that name
		// the same number.
		spelled := hexStr
		if pbt.Bool().Draw(t, "upper case") {
			spelled = strings.ToUpper(spelled)
		}
		spelled = strings.Repeat("0", pbt.IntRange(0, 3).Draw(t, "leading zeros")) + spelled
		fromHex, err := NewIdFromHex(spelled)
		if err != nil {
			t.Fatalf("NewIdFromHex(%q): %v", spelled, err)
		}
		if !fromHex.Equal(id) {
			t.Fatalf("NewIdFromHex(%q) = %v, want %v", spelled, fromHex, id)
		}

		w := id.toWireID()
		if !w.IsValid() || !bytes.Equal(w.Bytes, le) {
			t.Fatalf("toWireID() = % x, want % x", w.Bytes, le)
		}
		padded := wire.ZenohID{Bytes: littleEndian(n, pad)}
		back := idFromWireID(padded)
		if !back.Equal(id) {
			t.Fatalf("idFromWireID(% x) = %v, want %v", padded.Bytes, back, id)
		}

		// Neither Id shares memory with the slices going in or out.
		clear(padded.Bytes)
		clear(w.Bytes)
		clear(id.Bytes())
		if id.String() != hexStr || back.String() != hexStr {
			t.Fatalf("after clearing the slices, the Ids read %v and %v, want %s", id, back, hexStr)
		}

		// An Id one bit away is a different Id.
		bit := pbt.IntRange(0, 127).Draw(t, "flipped bit")
		other := new(big.Int).Set(n)
		other.SetBit(other, bit, n.Bit(bit)^1)
		if other.Sign() != 0 {
			o, err := NewIdFromBytes(littleEndian(other, 0))
			if err != nil {
				t.Fatalf("NewIdFromBytes(%s): %v", other.Text(16), err)
			}
			if o.Equal(id) || id.Equal(o) {
				t.Fatalf("Id %s Equal Id %s", other.Text(16), hexStr)
			}
		}

		t.Cover(n.BitLen() > 120, 3, "full-width id")
		t.Cover(len(le) == 1, 3, "one-byte id")
		t.Cover(pad > 0, 30, "zero high-order bytes")
		t.Cover(len(hexStr)%2 == 1, 30, "odd number of hex digits")
	}), pbt.CheckCoverage())
}
