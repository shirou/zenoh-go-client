package transport

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/link"
)

// queueLink hands every written batch back to the next ReadBatch, so a
// compressedLink can be read from what it wrote.
type queueLink struct {
	link.Link
	batches [][]byte
}

func (q *queueLink) WriteBatch(b []byte) error {
	q.batches = append(q.batches, bytes.Clone(b))
	return nil
}

func (q *queueLink) ReadBatch(buf []byte) (int, error) {
	if len(q.batches) == 0 {
		return 0, io.EOF
	}
	b := q.batches[0]
	q.batches = q.batches[1:]
	return copy(buf, b), nil
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCompressedLinkRoundtrip(t *testing.T) {
	for _, tc := range []struct {
		name       string
		batch      []byte
		compressed bool
	}{
		{"compressible", bytes.Repeat([]byte(`{"temp":21.5,"unit":"C"}`), 200), true},
		{"incompressible", randomBytes(t, 1000), false},
		{"one byte", []byte{0x42}, false},
		// The batcher keeps batches CompressionOverhead below the batch
		// size, so the largest one still fits with its header.
		{"largest incompressible", randomBytes(t, codec.MaxBatchSize-CompressionOverhead), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := &queueLink{}
			l := NewCompressedLink(q)
			if err := l.WriteBatch(tc.batch); err != nil {
				t.Fatal(err)
			}
			sent := q.batches[0]
			if got := sent[0] == batchHeaderCompressed; got != tc.compressed {
				t.Errorf("header = %#x, want compressed = %v", sent[0], tc.compressed)
			}
			if tc.compressed && len(sent) >= len(tc.batch) {
				t.Errorf("compressed batch is %d bytes, original %d", len(sent), len(tc.batch))
			}
			if !tc.compressed && !bytes.Equal(sent[CompressionOverhead:], tc.batch) {
				t.Error("uncompressed batch was altered")
			}
			buf := make([]byte, codec.MaxBatchSize)
			n, err := l.ReadBatch(buf)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(buf[:n], tc.batch) {
				t.Errorf("read back %d bytes, want the %d written", n, len(tc.batch))
			}
		})
	}
}

func TestCompressedLinkRejectsUnwritableBatches(t *testing.T) {
	l := NewCompressedLink(&queueLink{})
	if err := l.WriteBatch(nil); err == nil {
		t.Error("empty batch was written")
	}
	if err := l.WriteBatch(randomBytes(t, codec.MaxBatchSize)); err == nil {
		t.Error("batch with no room for the header was written")
	}
}

func TestCompressedLinkRejectsMalformedBatches(t *testing.T) {
	big := bytes.Repeat([]byte{'a'}, 5000)
	q := &queueLink{}
	if err := NewCompressedLink(q).WriteBatch(big); err != nil {
		t.Fatal(err)
	}
	for name, batch := range map[string][]byte{
		"empty":            {},
		"corrupt LZ4":      {batchHeaderCompressed, 0xff, 0xff, 0xff},
		"expands too much": q.batches[0], // read below into a buffer too small for it
	} {
		t.Run(name, func(t *testing.T) {
			l := NewCompressedLink(&queueLink{batches: [][]byte{batch}})
			if _, err := l.ReadBatch(make([]byte, 1000)); !errors.Is(err, ErrBadCompressedBatch) {
				t.Errorf("ReadBatch = %v, want ErrBadCompressedBatch", err)
			}
		})
	}
}
