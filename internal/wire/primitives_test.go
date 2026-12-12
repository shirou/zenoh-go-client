package wire

import (
	"bytes"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

func TestZIDRoundtrip(t *testing.T) {
	sizes := []int{1, 4, 8, 16}
	for _, n := range sizes {
		orig := make([]byte, n)
		for i := range orig {
			orig[i] = byte(0xC0 + i)
		}
		w := codec.NewWriter(32)
		if err := EncodePackedZIDByte(w, n, WhatAmIClient); err != nil {
			t.Fatal(err)
		}
		if err := EncodeZIDBytes(w, ZenohID{Bytes: orig}, n); err != nil {
			t.Fatal(err)
		}
		r := codec.NewReader(w.Bytes())
		gotLen, gotWAI, err := DecodePackedZIDByte(r)
		if err != nil {
			t.Fatal(err)
		}
		if gotLen != n {
			t.Errorf("zid_len: got %d, want %d", gotLen, n)
		}
		if gotWAI != WhatAmIClient {
			t.Errorf("WAI: got %d, want Client", gotWAI)
		}
		gotZID, err := DecodeZIDBytes(r, gotLen)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotZID.Bytes, orig) {
			t.Errorf("ZID bytes mismatch: got % x, want % x", gotZID.Bytes, orig)
		}
	}
}

func TestZIDInvalidLen(t *testing.T) {
	w := codec.NewWriter(4)
	if err := EncodePackedZIDByte(w, 0, WhatAmIClient); err == nil {
		t.Error("expected error for zid_len=0")
	}
	if err := EncodePackedZIDByte(w, 17, WhatAmIClient); err == nil {
		t.Error("expected error for zid_len=17")
	}
}

// TestDecodeZIDNormalizes: a received ZID is read as rust reads it, so the
// zero high-order bytes an older Go peer sends are dropped, and a zero or
// oversized ZID is rejected (a timestamp's z8 length can say 17 or more).
func TestDecodeZIDNormalizes(t *testing.T) {
	z, err := DecodeZIDBytes(codec.NewReader([]byte{0x01, 0x00, 0x00, 0xff}), 3)
	if err != nil || !bytes.Equal(z.Bytes, []byte{0x01}) {
		t.Errorf("DecodeZIDBytes(01 00 00) = % x, %v; want 01", z.Bytes, err)
	}
	for _, in := range [][]byte{{0x00, 0x00}, append([]byte{0x01}, make([]byte, 16)...)} {
		if _, err := DecodeZIDBytes(codec.NewReader(in), len(in)); err == nil {
			t.Errorf("DecodeZIDBytes(% x): want error", in)
		}
	}
}

func TestResolutionDefault(t *testing.T) {
	if byte(DefaultResolution) != 0x0A {
		t.Errorf("default resolution byte = %#x, want 0x0A", byte(DefaultResolution))
	}
	// Code 0b10 → 4-byte VLE → 28 data bits. Matches zenoh-rust's
	// RES_U32 = u32::MAX >> 4.
	if DefaultResolution.Bits(FieldFrameSN) != 28 {
		t.Errorf("default FSN bits = %d, want 28", DefaultResolution.Bits(FieldFrameSN))
	}
	if DefaultResolution.Bits(FieldRequestID) != 28 {
		t.Errorf("default RID bits = %d, want 28", DefaultResolution.Bits(FieldRequestID))
	}
	if m := DefaultResolution.Mask(FieldFrameSN); m != 0x0FFFFFFF {
		t.Errorf("default FSN mask = %#x, want 0x0FFFFFFF", m)
	}
}

func TestMinResolutionPerField(t *testing.T) {
	// Each field negotiates independently: (FSN=1-byte, RID=9-byte) vs
	// (FSN=4-byte, RID=4-byte) must yield (FSN=1-byte, RID=4-byte) — not
	// either input byte wholesale.
	a := NewResolution(0b00, 0b11)
	b := NewResolution(0b10, 0b10)
	got := MinResolution(a, b)
	if got.Code(FieldFrameSN) != 0b00 || got.Code(FieldRequestID) != 0b10 {
		t.Errorf("MinResolution = FSN %#b / RID %#b, want 0b00 / 0b10",
			got.Code(FieldFrameSN), got.Code(FieldRequestID))
	}
}

func TestResolutionCustom(t *testing.T) {
	// FSN=2-byte VLE (code 0b01), RID=1-byte VLE (code 0b00)
	res := NewResolution(0b01, 0b00)
	if res.Bits(FieldFrameSN) != 14 {
		t.Errorf("FSN bits = %d, want 14", res.Bits(FieldFrameSN))
	}
	if res.Bits(FieldRequestID) != 7 {
		t.Errorf("RID bits = %d, want 7", res.Bits(FieldRequestID))
	}
	if m := res.Mask(FieldFrameSN); m != 0x3FFF {
		t.Errorf("FSN mask = %#x, want 0x3FFF", m)
	}
}

func TestResolution64Bit(t *testing.T) {
	// Code 0b11 → 9-byte VLE → 63 data bits.
	res := NewResolution(0b11, 0b11)
	if res.Bits(FieldFrameSN) != 63 {
		t.Errorf("FSN bits = %d, want 63", res.Bits(FieldFrameSN))
	}
	if m := res.Mask(FieldFrameSN); m != 0x7FFFFFFFFFFFFFFF {
		t.Errorf("FSN mask = %#x, want 0x7FFF...", m)
	}
}

func TestWireExprRoundtrip(t *testing.T) {
	cases := []WireExpr{
		{Scope: 0},
		{Scope: 42, Suffix: "demo/example/*"},
		{Scope: 0, Suffix: "full/path"},
	}
	for _, c := range cases {
		w := codec.NewWriter(32)
		if err := c.EncodeScope(w); err != nil {
			t.Fatal(err)
		}
		r := codec.NewReader(w.Bytes())
		got, err := DecodeWireExpr(r, c.Named(), false)
		if err != nil {
			t.Fatal(err)
		}
		if got.Scope != c.Scope || got.Suffix != c.Suffix {
			t.Errorf("roundtrip: got %+v, want %+v", got, c)
		}
	}
}

func TestTimestampRoundtrip(t *testing.T) {
	ts := Timestamp{
		NTP64: 0x1234567890ABCDEF,
		ZID:   ZenohID{Bytes: []byte{1, 2, 3, 4, 5, 6, 7, 8}},
	}
	w := codec.NewWriter(32)
	if err := ts.EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	r := codec.NewReader(w.Bytes())
	got, err := DecodeTimestamp(r)
	if err != nil {
		t.Fatal(err)
	}
	if got.NTP64 != ts.NTP64 {
		t.Errorf("NTP64 mismatch: got %x", got.NTP64)
	}
	if !got.ZID.Equal(ts.ZID) {
		t.Errorf("ZID mismatch: got % x", got.ZID.Bytes)
	}
}

func TestEncodingRoundtrip(t *testing.T) {
	cases := []Encoding{
		{ID: 0, Schema: ""},
		{ID: 42, Schema: ""},
		{ID: 42, Schema: "application/json"},
		{ID: MaxEncodingID, Schema: "max"},
	}
	for _, c := range cases {
		w := codec.NewWriter(32)
		if err := c.EncodeTo(w); err != nil {
			t.Fatal(err)
		}
		r := codec.NewReader(w.Bytes())
		got, err := DecodeEncoding(r)
		if err != nil {
			t.Fatal(err)
		}
		if got.ID != c.ID || got.Schema != c.Schema {
			t.Errorf("roundtrip: got %+v, want %+v", got, c)
		}
	}
}

// TestEncodingIDRangeRejected verifies that an ID > MaxEncodingID is
// rejected rather than silently truncated by the 31-bit shift.
func TestEncodingIDRangeRejected(t *testing.T) {
	w := codec.NewWriter(8)
	if err := (Encoding{ID: MaxEncodingID + 1}).EncodeTo(w); err == nil {
		t.Error("expected error for ID > MaxEncodingID")
	}
	if err := (Encoding{ID: 0xFFFFFFFF}).EncodeTo(w); err == nil {
		t.Error("expected error for ID = 0xFFFFFFFF")
	}
}
