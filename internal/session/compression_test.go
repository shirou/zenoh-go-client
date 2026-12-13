package session

import (
	"crypto/rand"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/session/handshake"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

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
			Result: &handshake.Result{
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
