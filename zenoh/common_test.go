package zenoh

import (
	"bytes"
	"errors"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/wire"
)

func TestPriority(t *testing.T) {
	if !PriorityData.IsValid() {
		t.Errorf("PriorityData should be valid")
	}
	if Priority(8).IsValid() {
		t.Errorf("Priority(8) should be invalid (out of 3-bit range)")
	}
	if PriorityDefault != PriorityData {
		t.Errorf("default priority should be Data (5), got %d", PriorityDefault)
	}
}

func TestWhatAmI(t *testing.T) {
	tests := []struct {
		w    WhatAmI
		want string
	}{
		{WhatAmIRouter, "Router"},
		{WhatAmIPeer, "Peer"},
		{WhatAmIClient, "Client"},
	}
	for _, tt := range tests {
		if got := tt.w.String(); got != tt.want {
			t.Errorf("%d.String() = %q, want %q", tt.w, got, tt.want)
		}
	}
}

// TestIdHexMatchesRust: the hex string is the 128-bit number with its most
// significant digit first, and the wire bytes are that number in
// little-endian order without zero high-order bytes (uhlc::ID's Display,
// FromStr and to_le_bytes, which zenoh-protocol's ZenohIdProto wraps).
func TestIdHexMatchesRust(t *testing.T) {
	cases := []struct {
		hex  string
		wire []byte
		str  string
	}{
		{"a1b2c3d4e5f6", []byte{0xf6, 0xe5, 0xd4, 0xc3, 0xb2, 0xa1}, "a1b2c3d4e5f6"},
		{"1", []byte{0x01}, "1"},
		{"abc", []byte{0xbc, 0x0a}, "abc"},
		{"100", []byte{0x00, 0x01}, "100"},
		{"0123456789abcdef", []byte{0xef, 0xcd, 0xab, 0x89, 0x67, 0x45, 0x23, 0x01}, "123456789abcdef"},
		{"ABCD", []byte{0xcd, 0xab}, "abcd"},
		{"ffffffffffffffffffffffffffffffff", bytes.Repeat([]byte{0xff}, 16), "ffffffffffffffffffffffffffffffff"},
	}
	for _, tc := range cases {
		id, err := NewIdFromHex(tc.hex)
		if err != nil {
			t.Errorf("NewIdFromHex(%q): %v", tc.hex, err)
			continue
		}
		if !bytes.Equal(id.Bytes(), tc.wire) {
			t.Errorf("NewIdFromHex(%q) bytes = % x, want % x", tc.hex, id.Bytes(), tc.wire)
		}
		if id.String() != tc.str {
			t.Errorf("NewIdFromHex(%q).String() = %q, want %q", tc.hex, id.String(), tc.str)
		}
		fromWire, err := NewIdFromBytes(tc.wire)
		if err != nil || !fromWire.Equal(id) {
			t.Errorf("NewIdFromBytes(% x) = %v, %v; want %v", tc.wire, fromWire, err, id)
		}
	}
	for _, bad := range []string{"", "0", "000", "xyz", "1ffffffffffffffffffffffffffffffff"} {
		if _, err := NewIdFromHex(bad); err == nil {
			t.Errorf("NewIdFromHex(%q): want error", bad)
		}
	}
}

func TestIdBounds(t *testing.T) {
	if _, err := NewIdFromBytes(nil); err == nil {
		t.Error("expected error for empty Id")
	}
	if _, err := NewIdFromBytes(make([]byte, 17)); err == nil {
		t.Error("expected error for 17-byte Id")
	}
	if _, err := NewIdFromBytes(make([]byte, 4)); err == nil {
		t.Error("expected error for all-zero Id")
	}
	id, err := NewIdFromBytes([]byte{7})
	if err != nil || id.Len() != 1 {
		t.Errorf("1-byte Id: err=%v len=%d", err, id.Len())
	}
	id16, err := NewIdFromBytes(bytes.Repeat([]byte{1}, 16))
	if err != nil || id16.Len() != 16 {
		t.Errorf("16-byte Id: err=%v len=%d", err, id16.Len())
	}
	// A wire ID with zero high-order bytes (an older Go peer) equals the
	// normalized one; an all-zero wire ID is the zero Id.
	if !IdFromWireID(wire.ZenohID{Bytes: []byte{1, 2, 0, 0}}).Equal(mustId(t, []byte{1, 2})) {
		t.Error("IdFromWireID(01 02 00 00) != Id(01 02)")
	}
	if !IdFromWireID(wire.ZenohID{Bytes: []byte{0, 0}}).IsZero() {
		t.Error("IdFromWireID(00 00) is not the zero Id")
	}
	// Zero high-order bytes are dropped, as rust does.
	trimmed, err := NewIdFromBytes([]byte{1, 2, 0, 0})
	if err != nil || !bytes.Equal(trimmed.Bytes(), []byte{1, 2}) {
		t.Errorf("NewIdFromBytes(01 02 00 00) = % x, %v; want 01 02", trimmed.Bytes(), err)
	}
}

func TestIdZero(t *testing.T) {
	var zero Id
	if !zero.IsZero() {
		t.Error("zero Id should report IsZero()")
	}
	if zero.Len() != 0 {
		t.Errorf("zero Id len = %d, want 0", zero.Len())
	}
}

func TestIdWireIDRoundtrip(t *testing.T) {
	id, _ := NewIdFromBytes([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	wid := id.ToWireID()
	if len(wid.Bytes) != 8 {
		t.Errorf("ToWireID bytes len = %d", len(wid.Bytes))
	}
	// Mutate the wire bytes; original Id must be unaffected (defensive copy).
	wid.Bytes[0] = 0xFF
	if id.Bytes()[0] != 1 {
		t.Error("ToWireID should copy bytes; mutation leaked back to Id")
	}

	round := IdFromWireID(wid)
	if round.Len() != 8 || round.Bytes()[0] != 0xFF {
		t.Errorf("IdFromWireID: got %v", round.Bytes())
	}

	// Zero roundtrip
	var zero Id
	if !IdFromWireID(zero.ToWireID()).IsZero() {
		t.Error("zero Id roundtrip should stay zero")
	}
}

func TestCloseReasonError(t *testing.T) {
	err := CloseReasonError(CloseReasonConnectionToSelf)
	if err.Code != -107 {
		t.Errorf("Code = %d, want -107", err.Code)
	}

	// errors.Is works by matching Code
	target := ZError{Code: -107}
	if !errors.Is(err, target) {
		t.Errorf("errors.Is should match by Code")
	}
}

func TestErrNotImplemented(t *testing.T) {
	var err error = ErrNotImplemented
	if !errors.Is(err, ErrNotImplemented) {
		t.Error("errors.Is should match ErrNotImplemented")
	}
}

// TestSentinelCodesDistinct ensures each sentinel has a unique Code so that
// errors.Is with the Code-based comparison doesn't conflate them.
func TestSentinelCodesDistinct(t *testing.T) {
	sentinels := []ZError{
		ErrNotImplemented,
		ErrAlreadyDropped,
		ErrConnectionLost,
		ErrPayloadTooLarge,
		ErrAllEndpointsFailed,
		ErrSessionClosed,
		ErrSessionNotReady,
	}
	seen := map[int]string{}
	for _, s := range sentinels {
		if prev, dup := seen[s.Code]; dup {
			t.Errorf("sentinel Code %d reused: %q and %q", s.Code, prev, s.Msg)
		}
		seen[s.Code] = s.Msg
	}

	// errors.Is must differentiate NotImplemented from SessionNotReady.
	if errors.Is(ErrSessionNotReady, ErrNotImplemented) {
		t.Error("ErrSessionNotReady should not match ErrNotImplemented")
	}
}

func mustId(t *testing.T, b []byte) Id {
	t.Helper()
	id, err := NewIdFromBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
