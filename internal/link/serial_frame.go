package link

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
)

// The frame format of z-serial and zenoh-pico:
//
//	COBS(flags u8 | length u16 LE | payload | CRC-32 of the payload LE) | 0x00
//
// COBS leaves no zero byte in what it encodes, so a reader that lost its
// place finds it again at the next zero.
const (
	serialFlagInit  = 0x01
	serialFlagAck   = 0x02
	serialFlagReset = 0x04

	serialMTU        = 1500
	serialHeaderSize = 3
	serialCRCSize    = 4
	// serialMaxEncoded bounds an encoded frame without the final zero: COBS
	// adds one byte to every 254, and one more.
	serialMaxEncoded = serialHeaderSize + serialMTU + serialCRCSize + (serialHeaderSize+serialMTU+serialCRCSize)/254 + 1
)

// serialCRC is not the usual CRC-32: z-serial takes the polynomial in its
// normal form but computes as if it were the reversed one.
var serialCRC = crc32.MakeTable(0x04C11DB7)

var errBadSerialFrame = errors.New("malformed serial frame")

// appendSerialFrame appends the encoded frame to dst.
func appendSerialFrame(dst []byte, flags byte, payload []byte) ([]byte, error) {
	if len(payload) > serialMTU {
		return dst, fmt.Errorf("serial frame of %d bytes, the limit is %d", len(payload), serialMTU)
	}
	raw := make([]byte, 0, serialHeaderSize+len(payload)+serialCRCSize)
	raw = append(raw, flags)
	raw = binary.LittleEndian.AppendUint16(raw, uint16(len(payload)))
	raw = append(raw, payload...)
	raw = binary.LittleEndian.AppendUint32(raw, crc32.Checksum(payload, serialCRC))
	return append(appendCOBS(dst, raw), 0), nil
}

// decodeSerialFrame decodes a frame without its final zero. The payload
// shares memory with encoded, which is overwritten.
func decodeSerialFrame(encoded []byte) (flags byte, payload []byte, err error) {
	raw, ok := decodeCOBS(encoded)
	if !ok || len(raw) < serialHeaderSize+serialCRCSize {
		return 0, nil, errBadSerialFrame
	}
	payload = raw[serialHeaderSize : len(raw)-serialCRCSize]
	if int(binary.LittleEndian.Uint16(raw[1:])) != len(payload) ||
		binary.LittleEndian.Uint32(raw[len(raw)-serialCRCSize:]) != crc32.Checksum(payload, serialCRC) {
		return 0, nil, errBadSerialFrame
	}
	// The CRC does not cover the flags. Only frames without a payload have
	// some, so a batch with a damaged flag byte is not taken for a Reset.
	if len(payload) > serialMTU || raw[0] != 0 && len(payload) > 0 {
		return 0, nil, errBadSerialFrame
	}
	return raw[0], payload, nil
}

// appendCOBS appends src to dst in blocks of up to 254 bytes that are not
// zero, each after a byte with its length plus one. A block shorter than that
// stands for a zero after it as well, except for the last one.
func appendCOBS(dst, src []byte) []byte {
	lengthAt := len(dst)
	dst = append(dst, 1)
	for i, b := range src {
		if b != 0 {
			dst = append(dst, b)
			dst[lengthAt]++
		}
		if b == 0 || dst[lengthAt] == 0xff && i < len(src)-1 {
			lengthAt = len(dst)
			dst = append(dst, 1)
		}
	}
	return dst
}

// decodeCOBS decodes in place. It reports false if a block is cut short.
func decodeCOBS(b []byte) ([]byte, bool) {
	out := b[:0]
	for len(b) > 0 {
		n := int(b[0])
		if n == 0 || n > len(b) {
			return nil, false
		}
		out = append(out, b[1:n]...)
		b = b[n:]
		if n < 0xff && len(b) > 0 {
			out = append(out, 0)
		}
	}
	return out, true
}
