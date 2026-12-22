package wire

import (
	"bytes"
	"strings"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

func TestWireExprExtensionBodyLayout(t *testing.T) {
	// The suffix inside the WireExpr extension is raw bytes delimited by
	// the extension ZBuf — no length prefix (zenoh-codec declare.rs,
	// WireExprType codec).
	ext := encodeWireExprExtension(WireExpr{Scope: 0, Suffix: "demo/**"})
	want := append([]byte{0x01, 0x00}, []byte("demo/**")...) // flags(N=1), scope, raw suffix
	if !bytes.Equal(ext.ZBuf, want) {
		t.Errorf("ext body = % x, want % x", ext.ZBuf, want)
	}
	ke, err := decodeWireExprExtensionBody(want)
	if err != nil {
		t.Fatal(err)
	}
	if ke.Suffix != "demo/**" || ke.Scope != 0 || ke.Mapping {
		t.Errorf("decoded = %+v", ke)
	}
}

// TestInterestUnrestrictedDoesNotSetNM verifies that when KeyExpr is nil the
// N and M flags are NOT emitted. Previous bug: encoder unconditionally
// copied them from KeyExpr.Named()/Mapping.
func TestInterestUnrestrictedDoesNotSetNM(t *testing.T) {
	orig := &Interest{
		InterestID: 2,
		Mode:       InterestModeCurrent,
		Filter:     InterestFilter{Subscribers: true},
		KeyExpr:    nil,
	}
	w := codec.NewWriter(8)
	if err := orig.EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	// Bytes: header(0x19, Mod=01) + VLE id(2) + options byte.
	// Options must have R=0, N=0, M=0 and only S bit set.
	if w.Len() < 3 {
		t.Fatalf("encoded too short: %d", w.Len())
	}
	opts := w.Bytes()[w.Len()-1] // last byte is options byte
	if opts&(1<<interestOptBitRestricted) != 0 {
		t.Errorf("R flag set without KeyExpr: opts=%#08b", opts)
	}
	if opts&(1<<interestOptBitNamed) != 0 {
		t.Errorf("N flag set without KeyExpr: opts=%#08b", opts)
	}
	if opts&(1<<interestOptBitMapping) != 0 {
		t.Errorf("M flag set without KeyExpr: opts=%#08b", opts)
	}
}

// TestScoutPackedByteLayout checks the exact byte layout of the packed byte
// against the spec figure (packed: zid_len(7:4)|I(3)|WHAT(2:0)).
func TestScoutPackedByteLayout(t *testing.T) {
	orig := &Scout{
		Version: ProtoVersion,
		Matcher: MatcherClient, // 0b100
		ZID:     ZenohID{Bytes: []byte{0xAA, 0xBB, 0xCC, 0xDD}},
	}
	w := codec.NewWriter(16)
	if err := orig.EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	b := w.Bytes()
	// b[0] = header (Z=0, rest 0, ID=0x01)
	if b[0] != 0x01 {
		t.Errorf("SCOUT header = %#x, want 0x01", b[0])
	}
	// b[1] = version
	if b[1] != ProtoVersion {
		t.Errorf("version = %#x", b[1])
	}
	// b[2] = packed: zid_len=0011 (4-1), I=1, WHAT=100 → 0b0011_1100 = 0x3C
	want := byte(0b0011_1100)
	if b[2] != want {
		t.Errorf("packed = %#08b, want %#08b", b[2], want)
	}
	// b[3..6] = ZID
	for i, zb := range orig.ZID.Bytes {
		if b[3+i] != zb {
			t.Errorf("ZID byte %d = %#x, want %#x", i, b[3+i], zb)
		}
	}
}

// TestScoutWithoutZID verifies I=0 omits ZID bytes.
func TestScoutWithoutZID(t *testing.T) {
	orig := &Scout{
		Version: ProtoVersion,
		Matcher: MatcherAny,
	}
	w := codec.NewWriter(8)
	if err := orig.EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	// Expect 3 bytes: header + version + packed (no ZID).
	if w.Len() != 3 {
		t.Errorf("SCOUT (no ZID) length = %d, want 3", w.Len())
	}
	// Packed byte: zid_len=0000, I=0, WHAT=111 → 0x07.
	if w.Bytes()[2] != 0x07 {
		t.Errorf("packed = %#08b, want 0b0000_0111", w.Bytes()[2])
	}
}

// TestHelloLocatorLengthLimit: the locator length is a z8, so 255 bytes are
// the most. A shorter locator would not tell a z8 from a z16, since both
// encode small numbers alike.
func TestHelloLocatorLengthLimit(t *testing.T) {
	zid := ZenohID{Bytes: []byte{0xAA, 0xBB}}
	for _, n := range []int{255, 256} {
		wantErr := n > 255
		loc := strings.Repeat("x", n)
		hello := &Hello{Version: ProtoVersion, WhatAmI: WhatAmIClient, ZID: zid, Locators: []string{loc}}
		if err := hello.EncodeTo(codec.NewWriter(512)); (err != nil) != wantErr {
			t.Errorf("encoding a %d-byte locator: err = %v, want error %v", n, err, wantErr)
		}

		// Written by hand, as EncodeTo refuses the longer one.
		w := codec.NewWriter(512)
		w.EncodeHeader(codec.Header{ID: IDScoutHello, F1: true})
		w.AppendByte(ProtoVersion)
		if err := EncodePackedZIDByte(w, zid.Len(), WhatAmIClient); err != nil {
			t.Fatal(err)
		}
		if err := EncodeZIDBytes(w, zid, zid.Len()); err != nil {
			t.Fatal(err)
		}
		w.EncodeZ8(1) // locator count
		w.EncodeZ32(uint32(n))
		w.AppendBytes([]byte(loc))
		r := codec.NewReader(w.Bytes())
		h, err := r.DecodeHeader()
		if err != nil {
			t.Fatal(err)
		}
		got, err := DecodeHello(r, h)
		if (err != nil) != wantErr {
			t.Errorf("decoding a %d-byte locator: err = %v, want error %v", n, err, wantErr)
		}
		if err == nil && (len(got.Locators) != 1 || got.Locators[0] != loc) {
			t.Errorf("a %d-byte locator changed in decoding", n)
		}
	}
}
