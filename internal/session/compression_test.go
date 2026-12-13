package session

import (
	"context"
	"crypto/rand"
	"net"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// TestCompressionNegotiation: compression is on only when both sides
// enable it, and both sides agree on the outcome.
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

func TestCompressionNegotiation(t *testing.T) {
	for _, tc := range []struct {
		initiator, responder, want bool
	}{
		{true, true, true},
		{true, false, false},
		{false, true, false},
		{false, false, false},
	} {
		a, b := net.Pipe()
		initCfg := DefaultHandshakeConfig()
		initCfg.ZID = wire.ZenohID{Bytes: []byte{0x01}}
		initCfg.WhatAmI = wire.WhatAmIClient
		initCfg.EnableCompression = tc.initiator
		respCfg := DefaultAcceptConfig()
		respCfg.ZID = wire.ZenohID{Bytes: []byte{0x02}}
		respCfg.WhatAmI = wire.WhatAmIPeer
		respCfg.EnableCompression = tc.responder

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		respCh := make(chan *HandshakeResult, 1)
		go func() {
			res, err := DoHandshakeResponder(ctx, newPipeLink(b), respCfg)
			if err != nil {
				t.Errorf("responder: %v", err)
			}
			respCh <- res
		}()
		initRes, err := DoHandshake(ctx, newPipeLink(a), initCfg)
		respRes := <-respCh
		cancel()
		_ = a.Close()
		_ = b.Close()
		if err != nil || respRes == nil {
			t.Fatalf("initiator=%v responder=%v: handshake failed: %v", tc.initiator, tc.responder, err)
		}
		if initRes.CompressionEnabled != tc.want || respRes.CompressionEnabled != tc.want {
			t.Errorf("initiator=%v responder=%v: Compression = %v/%v, want %v",
				tc.initiator, tc.responder, initRes.CompressionEnabled, respRes.CompressionEnabled, tc.want)
		}
	}
}

// TestRunFramesBatchesForCompression: Run wraps the link once compression
// is negotiated, so every batch on the wire starts with the compression
// header. A full batch that does not compress must still fit the
// negotiated size together with its length prefix, which zenoh-rust
// counts toward the limit.
func TestRunFramesBatchesForCompression(t *testing.T) {
	const batchSize = 100
	for _, compression := range []bool{true, false} {
		clientLink, serverLink := newPipeLinks()
		s := New()
		if err := s.BeginHandshake(); err != nil {
			t.Fatal(err)
		}
		rt, err := s.Run(RunConfig{
			Link: clientLink,
			Result: &HandshakeResult{
				PeerZID:              wire.ZenohID{Bytes: []byte{0x02}},
				PeerWhatAmI:          wire.WhatAmIPeer,
				NegotiatedBatchSize:  batchSize,
				NegotiatedResolution: wire.DefaultResolution,
				CompressionEnabled:   compression,
			},
			OutQSize: 2048,
		})
		if err != nil {
			t.Fatal(err)
		}
		// One-byte random messages pack a FRAME up to the batcher's exact
		// limit and do not compress. The pipe blocks the first write until
		// the loop below reads, so the rest queue up and fill whole batches.
		msgs := make([]byte, 1000)
		if _, err := rand.Read(msgs); err != nil {
			t.Fatal(err)
		}
		for i := range msgs {
			if !rt.Enqueue(transport.OutboundItem{NetworkMsg: &transport.OutboundMessage{Encoded: msgs[i : i+1], Reliable: true}}) {
				t.Fatal("Enqueue failed")
			}
		}

		buf := make([]byte, codec.MaxBatchSize)
		largest := 0
		for range 5 {
			n, err := serverLink.ReadBatch(buf)
			if err != nil {
				t.Fatalf("compression=%v: read: %v", compression, err)
			}
			largest = max(largest, codec.StreamLengthSize+n)
			body := buf[:n]
			if compression {
				if body[0] != 0 {
					t.Fatalf("compression header = %#x, want an uncompressed batch", body[0])
				}
				body = body[transport.CompressionOverhead:]
			}
			h, err := codec.NewReader(body).DecodeHeader()
			if err != nil || h.ID != wire.IDTransportFrame {
				t.Fatalf("compression=%v: batch starts with %#x, want a FRAME", compression, body[0])
			}
		}
		if largest != batchSize {
			t.Errorf("compression=%v: largest batch on the wire is %d bytes, want exactly the negotiated %d", compression, largest, batchSize)
		}
		_ = s.Close()
		_ = serverLink.Close()
	}
}
