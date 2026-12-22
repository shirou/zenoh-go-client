package handshake

import (
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// TestHasCompressionExtIgnoresOtherForms: only a non-mandatory Unit with
// ID 0x6 offers compression, wherever it sits in the chain.
func TestHasCompressionExtIgnoresOtherForms(t *testing.T) {
	mandatory := compressionExt()
	mandatory.Header.Mandatory = true
	if hasCompressionExt([]codec.Extension{mandatory}) {
		t.Error("mandatory form was taken as a compression offer")
	}
	z64 := codec.NewZ64Ext(extIDCompression, false, 1)
	if !hasCompressionExt([]codec.Extension{z64, compressionExt()}) {
		t.Error("offer after another ID 0x6 extension was missed")
	}
}

// TestCompressionNegotiation: compression is on only when both sides
// enable it, and both sides agree on the outcome.
func TestCompressionNegotiation(t *testing.T) {
	for _, tc := range []struct {
		initiator, responder, want bool
	}{
		{true, true, true},
		{true, false, false},
		{false, true, false},
		{false, false, false},
	} {
		initCfg := testConfig(wire.WhatAmIClient, 0x01)
		initCfg.EnableCompression = tc.initiator
		respCfg := testConfig(wire.WhatAmIPeer, 0x02)
		respCfg.EnableCompression = tc.responder
		i, r := runBoth(t, initCfg, respCfg)
		if i.err != nil || r.err != nil {
			t.Fatalf("initiator=%v responder=%v: handshake failed: %v / %v", tc.initiator, tc.responder, i.err, r.err)
		}
		if i.res.CompressionEnabled != tc.want || r.res.CompressionEnabled != tc.want {
			t.Errorf("initiator=%v responder=%v: Compression = %v/%v, want %v",
				tc.initiator, tc.responder, i.res.CompressionEnabled, r.res.CompressionEnabled, tc.want)
		}
	}
}
