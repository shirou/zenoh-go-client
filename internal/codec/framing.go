package codec

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
)

// MaxBatchSize is the largest single batch size on stream-framed transports.
// Dictated by the u16 LE length prefix.
const MaxBatchSize = 65535

// StreamLengthSize is the size of the u16 length prefix in front of each
// batch on stream-framed transports.
const StreamLengthSize = 2

// ErrBatchTooLarge is returned when trying to frame a batch larger than MaxBatchSize.
var ErrBatchTooLarge = errors.New("codec: batch exceeds u16 length prefix")

// EncodeStreamBatch writes [u16 LE length][batch...] to w in one Write.
// Returns ErrBatchTooLarge if len(batch) > MaxBatchSize.
func EncodeStreamBatch(w io.Writer, batch []byte) error {
	framed, err := AppendStreamBatch(nil, batch)
	if err != nil {
		return err
	}
	_, err = w.Write(framed)
	return err
}

// AppendStreamBatch appends [u16 LE length][batch...] to dst. Prefix and
// batch should reach the connection in one Write: on TCP without Nagle, or
// on TLS, a separate prefix is a packet or record of its own, and wakes the
// receiver once more.
func AppendStreamBatch(dst, batch []byte) ([]byte, error) {
	if len(batch) > MaxBatchSize {
		return dst, fmt.Errorf("%w: got %d", ErrBatchTooLarge, len(batch))
	}
	dst = slices.Grow(dst, StreamLengthSize+len(batch))
	dst = binary.LittleEndian.AppendUint16(dst, uint16(len(batch)))
	return append(dst, batch...), nil
}

// ReadStreamBatch reads a length-prefixed batch into buf and returns its
// length; caller must size buf to at least MaxBatchSize.
//
// On io.EOF from the length prefix read the function returns io.EOF; partial
// reads of the length or body yield io.ErrUnexpectedEOF.
func ReadStreamBatch(r io.Reader, buf []byte) (int, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, err
	}
	n := int(binary.LittleEndian.Uint16(hdr[:]))
	if len(buf) < n {
		return 0, fmt.Errorf("codec: read buffer too small (%d < %d)", len(buf), n)
	}
	if _, err := io.ReadFull(r, buf[:n]); err != nil {
		return 0, err
	}
	return n, nil
}
