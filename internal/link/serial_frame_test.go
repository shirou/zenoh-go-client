package link

import (
	"bytes"
	"testing"
)

// The expected bytes come from the tests of z-serial.
func TestSerialFrameMatchesZSerial(t *testing.T) {
	for _, tc := range []struct{ payload, want []byte }{
		{[]byte{0, 0x11, 0}, []byte{1, 2, 3, 1, 2, 0x11, 5, 0x73, 0xEC, 0x75, 0xF9, 0}},
		{[]byte{0x11, 0x22, 0, 0x33}, []byte{1, 2, 4, 3, 0x11, 0x22, 6, 0x33, 0x8D, 3, 0x6D, 0xFB, 0}},
	} {
		got, err := appendSerialFrame(nil, 0, tc.payload)
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Errorf("frame of % x = % x, %v, want % x", tc.payload, got, err, tc.want)
		}
	}
}

// TestSerialFrameRoundTrip covers the lengths around a full COBS block, with
// and without zeros, and the largest frame.
func TestSerialFrameRoundTrip(t *testing.T) {
	for _, fill := range []byte{0, 0xff} {
		for n := range serialMTU + 1 {
			payload := bytes.Repeat([]byte{fill}, n)
			frame, err := appendSerialFrame(nil, 0, payload)
			if err != nil {
				t.Fatal(err)
			}
			encoded := frame[:len(frame)-1]
			if len(encoded) > serialMaxEncoded || bytes.IndexByte(encoded, 0) >= 0 {
				t.Fatalf("%d bytes of %#x: %d encoded bytes, or a zero among them", n, fill, len(encoded))
			}
			flags, got, err := decodeSerialFrame(encoded)
			if err != nil || flags != 0 || !bytes.Equal(got, payload) {
				t.Fatalf("%d bytes of %#x: flags %#x, %d bytes, %v", n, fill, flags, len(got), err)
			}
		}
	}
	if _, err := appendSerialFrame(nil, 0, make([]byte, serialMTU+1)); err == nil {
		t.Error("a payload above the MTU was accepted")
	}
}

// TestSerialFrameRejectsFlaggedPayload: one flipped bit makes the flags of
// this batch those of a Reset, which its CRC does not show.
func TestSerialFrameRejectsFlaggedPayload(t *testing.T) {
	frame, err := appendSerialFrame(nil, 0, append([]byte{0xaa, 0}, bytes.Repeat([]byte{1}, 255)...))
	if err != nil {
		t.Fatal(err)
	}
	frame[0] ^= serialFlagReset
	if flags, _, err := decodeSerialFrame(frame[:len(frame)-1]); err == nil {
		t.Errorf("accepted with flags %#x", flags)
	}
}

func FuzzDecodeSerialFrame(f *testing.F) {
	f.Add([]byte{1, 2, 3, 1, 2, 0x11, 5, 0x73, 0xEC, 0x75, 0xF9})
	f.Add([]byte{0xff, 1})
	f.Fuzz(func(t *testing.T, b []byte) {
		if _, payload, err := decodeSerialFrame(b); err == nil && len(payload) > serialMTU {
			t.Errorf("payload of %d bytes", len(payload))
		}
	})
}
