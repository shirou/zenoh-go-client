package codec

import (
	"bytes"
	"testing"
)

func TestExtHeaderPackUnpack(t *testing.T) {
	tests := []struct {
		h     ExtHeader
		wantB byte
	}{
		{ExtHeader{ID: 0x1, Encoding: ExtEncUnit}, 0x01},
		{ExtHeader{ID: 0x3, Encoding: ExtEncZBuf, Mandatory: true}, 0x53}, // M=1, ENC=0b10
		{ExtHeader{ID: 0x1, Encoding: ExtEncZ64, More: true}, 0xA1},       // Z=1, ENC=0b01
		{ExtHeader{ID: 0xF, Encoding: ExtEncZBuf, Mandatory: true, More: true}, 0xDF},
	}
	for _, tt := range tests {
		b := PackExtHeader(tt.h)
		if b != tt.wantB {
			t.Errorf("PackExtHeader(%+v) = %#x, want %#x", tt.h, b, tt.wantB)
		}
		if got := UnpackExtHeader(b); got != tt.h {
			t.Errorf("UnpackExtHeader(%#x) = %+v, want %+v", b, got, tt.h)
		}
	}
}

func TestExtensionChain(t *testing.T) {
	w := NewWriter(32)
	chain := []Extension{
		{Header: ExtHeader{ID: 0x1, Encoding: ExtEncUnit}},
		{Header: ExtHeader{ID: 0x2, Encoding: ExtEncZ64}, Z64: 42},
		{Header: ExtHeader{ID: 0x3, Encoding: ExtEncZBuf, Mandatory: true}, ZBuf: []byte("xyz")},
	}
	if err := w.EncodeExtensions(chain); err != nil {
		t.Fatal(err)
	}
	r := NewReader(w.Bytes())
	got, err := r.DecodeExtensions()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d extensions, want 3", len(got))
	}
	// More flag recomputed: first two set, last cleared.
	for i, e := range got {
		want := chain[i].Header
		want.More = i < len(chain)-1
		if e.Header != want {
			t.Errorf("header %d = %+v, want %+v", i, e.Header, want)
		}
	}
	if r.Len() != 0 {
		t.Errorf("%d bytes left unread", r.Len())
	}
	if got[1].Z64 != 42 {
		t.Errorf("Z64 = %d", got[1].Z64)
	}
	if !bytes.Equal(got[2].ZBuf, []byte("xyz")) {
		t.Errorf("ZBuf mismatch")
	}
}
