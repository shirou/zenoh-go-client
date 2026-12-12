package wire

import (
	"bytes"
	"strings"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

// TestOAMRoundTrip covers every body encoding and the bytes rust writes:
// ENC sits in header bits 5-6, the id is z16, and a ZBuf body is
// length-prefixed (zenoh-codec network/oam.rs).
func TestOAMRoundTrip(t *testing.T) {
	cases := []struct {
		name string
		msg  OAM
		want []byte
	}{
		{"unit", OAM{ID: 1, Encoding: codec.ExtEncUnit}, []byte{0x1f, 0x01}},
		{"z64", OAM{ID: 1, Encoding: codec.ExtEncZ64, Z64: 300}, []byte{0x3f, 0x01, 0xac, 0x02}},
		{"zbuf", OAM{ID: 0x80, Encoding: codec.ExtEncZBuf, ZBuf: []byte{0xaa, 0xbb}}, []byte{0x5f, 0x80, 0x01, 0x02, 0xaa, 0xbb}},
		// The shape rust's link-state gossip sends: OAM_LINKSTATE with a
		// ZBuf body and the QoS extension (net/protocol/gossip.rs).
		{"rust linkstate", OAM{ID: 1, Encoding: codec.ExtEncZBuf, ZBuf: []byte{0x00},
			Extensions: []codec.Extension{codec.NewZ64Ext(ExtIDQoS, false, 0x08)}},
			[]byte{0xdf, 0x01, 0x21, 0x08, 0x01, 0x00}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := codec.NewWriter(16)
			if err := tc.msg.EncodeTo(w); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(w.Bytes(), tc.want) {
				t.Fatalf("encoded % x, want % x", w.Bytes(), tc.want)
			}
			// A trailing byte must be left for the next message.
			r := codec.NewReader(append(append([]byte{}, tc.want...), 0xee))
			h, err := r.DecodeHeader()
			if err != nil {
				t.Fatal(err)
			}
			got, err := DecodeOAM(r, h)
			if err != nil {
				t.Fatal(err)
			}
			if got.ID != tc.msg.ID || got.Encoding != tc.msg.Encoding || got.Z64 != tc.msg.Z64 ||
				!bytes.Equal(got.ZBuf, tc.msg.ZBuf) || len(got.Extensions) != len(tc.msg.Extensions) {
				t.Errorf("decoded %+v, want %+v", got, tc.msg)
			}
			if r.Len() != 1 {
				t.Errorf("left %d bytes, want 1", r.Len())
			}
		})
	}
}

func TestOAMRejectsMalformed(t *testing.T) {
	for _, tc := range []struct {
		in   []byte
		want string // fragment naming the field that failed
	}{
		{[]byte{0x7f, 0x01}, "reserved body encoding"},
		{[]byte{0x5f, 0x01, 0x05, 0x00}, "zbuf body"},
		{[]byte{0x1f}, "OAM id"},
	} {
		r := codec.NewReader(tc.in)
		h, _ := r.DecodeHeader()
		_, err := DecodeOAM(r, h)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("DecodeOAM(% x) = %v, want error about %q", tc.in, err, tc.want)
		}
	}
}
