package transport

import (
	"errors"
	"fmt"

	"github.com/pierrec/lz4/v4"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/link"
)

// batchHeaderCompressed is bit 0 of the one-byte batch header that zenoh
// puts in front of every batch once compression is negotiated. When set,
// the rest of the batch is an LZ4 block.
const batchHeaderCompressed = 0x01

// CompressionOverhead is the number of bytes the batch header adds. A
// batcher writing to a compressing link keeps its batches this much below
// the negotiated batch size, so a batch that does not shrink still fits.
const CompressionOverhead = 1

var errEmptyBatch = errors.New("compression: empty batch")

// ErrBadCompressedBatch is returned by the ReadBatch of a compressed link for
// a batch it cannot decompress. The link itself still works.
var ErrBadCompressedBatch = errors.New("compression: bad batch")

// UncompressedBatch returns batch as a link with compression carries one that
// it does not compress.
func UncompressedBatch(batch []byte) []byte {
	return append([]byte{0}, batch...)
}

// compressedLink frames batches the way zenoh-rust does with
// transport_compression enabled: a header byte, then the LZ4-compressed
// batch, or the batch as is when compressing would not make it smaller.
//
// Like every link.Link it supports one reader and one writer at a time; each
// side has its own buffer.
type compressedLink struct {
	link.Link
	comp lz4.Compressor
	wbuf []byte
	rbuf []byte
}

// NewCompressedLink wraps l for a session that negotiated compression.
func NewCompressedLink(l link.Link) link.Link {
	return &compressedLink{
		Link: l,
		wbuf: make([]byte, codec.MaxBatchSize),
		rbuf: make([]byte, codec.MaxBatchSize),
	}
}

func (c *compressedLink) WriteBatch(batch []byte) error {
	if len(batch) == 0 {
		return errEmptyBatch
	}
	// The header counts toward the stream frame's u16 length.
	if len(batch)+CompressionOverhead > len(c.wbuf) {
		return fmt.Errorf("compression: batch of %d bytes leaves no room for the header", len(batch))
	}
	// Only a strictly smaller result is sent compressed, as zenoh-rust
	// does; a dst one byte shorter than the batch makes the compressor
	// give up (n == 0) otherwise.
	n, err := c.comp.CompressBlock(batch, c.wbuf[CompressionOverhead:len(batch)])
	if err == nil && n > 0 && n < len(batch) {
		c.wbuf[0] = batchHeaderCompressed
		return c.Link.WriteBatch(c.wbuf[:CompressionOverhead+n])
	}
	c.wbuf[0] = 0
	copy(c.wbuf[CompressionOverhead:], batch)
	return c.Link.WriteBatch(c.wbuf[:CompressionOverhead+len(batch)])
}

func (c *compressedLink) ReadBatch(buf []byte) (int, error) {
	n, err := c.Link.ReadBatch(c.rbuf)
	if err != nil {
		return 0, err
	}
	if n < CompressionOverhead {
		return 0, fmt.Errorf("%w: no header", ErrBadCompressedBatch)
	}
	payload := c.rbuf[CompressionOverhead:n]
	if c.rbuf[0]&batchHeaderCompressed == 0 {
		if len(payload) > len(buf) {
			return 0, fmt.Errorf("%w: %d bytes exceed the buffer of %d", ErrBadCompressedBatch, len(payload), len(buf))
		}
		return copy(buf, payload), nil
	}
	m, err := lz4.UncompressBlock(payload, buf)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrBadCompressedBatch, err)
	}
	return m, nil
}
