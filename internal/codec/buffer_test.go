package codec

import (
	"bytes"
	"testing"
)

// repeated encodes as n times the byte b.
type repeated struct {
	n int
	b byte
}

func (m repeated) EncodeTo(w *Writer) error {
	for range m.n {
		w.AppendByte(m.b)
	}
	return nil
}

// The caller owns what EncodeToBytes returns, so later calls, which reuse
// the scratch buffer, must not change it.
func TestEncodeToBytesResultIsOwned(t *testing.T) {
	for _, n := range []int{1, scratchSize, scratchSize + 1} {
		want := bytes.Repeat([]byte{1}, n)
		got, err := EncodeToBytes(repeated{n, 1})
		if err != nil {
			t.Fatal(err)
		}
		// Several calls, as the pool need not hand out the same buffer.
		for range 64 {
			if _, err := EncodeToBytes(repeated{n, 2}); err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(got, want) {
			t.Errorf("the encoding of %d bytes changed or was wrong", n)
		}
	}
}
