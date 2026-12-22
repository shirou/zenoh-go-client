package wire

import (
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

// TestCookieLengthLimit checks that an INIT or OPEN cookie has a z16
// length: one byte past 0xFFFF must be refused on both sides. Below
// that a z32 prefix writes the same bytes, so the round-trip property
// cannot tell them apart.
func TestCookieLengthLimit(t *testing.T) {
	zid := ZenohID{Bytes: []byte{1}}
	long := make([]byte, 0x10000)
	for _, m := range []codec.Encoder{
		&Init{Ack: true, Version: ProtoVersion, ZID: zid, WhatAmI: WhatAmIRouter, Cookie: long},
		&Open{Ack: false, Cookie: long},
	} {
		if err := m.EncodeTo(codec.NewWriter(64)); err == nil {
			t.Errorf("%T with a %d-byte cookie encoded, want an error", m, len(long))
		}
	}

	// INIT ACK and OPEN SYN with a 0x10000 cookie length, written by hand.
	initAck := codec.NewWriter(64)
	initAck.EncodeHeader(codec.Header{ID: IDTransportInit, F1: true})
	initAck.AppendByte(ProtoVersion)
	if err := EncodePackedZIDByte(initAck, zid.Len(), WhatAmIRouter); err != nil {
		t.Fatal(err)
	}
	if err := EncodeZIDBytes(initAck, zid, zid.Len()); err != nil {
		t.Fatal(err)
	}
	openSyn := codec.NewWriter(64)
	openSyn.EncodeHeader(codec.Header{ID: IDTransportOpen})
	openSyn.EncodeZ64(1) // lease
	openSyn.EncodeZ64(0) // initial SN
	for _, c := range []struct {
		name   string
		w      *codec.Writer
		decode func(*codec.Reader, codec.Header) error
	}{
		{"INIT", initAck, func(r *codec.Reader, h codec.Header) error { _, err := DecodeInit(r, h); return err }},
		{"OPEN", openSyn, func(r *codec.Reader, h codec.Header) error { _, err := DecodeOpen(r, h); return err }},
	} {
		c.w.EncodeZ32(uint32(len(long)))
		c.w.AppendBytes(long)
		r := codec.NewReader(c.w.Bytes())
		h, err := r.DecodeHeader()
		if err != nil {
			t.Fatal(err)
		}
		if err := c.decode(r, h); err == nil {
			t.Errorf("%s with a %d-byte cookie decoded, want an error", c.name, len(long))
		}
	}
}
