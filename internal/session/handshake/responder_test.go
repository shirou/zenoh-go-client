package handshake

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/testutil"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

func TestDoResponderRoundtrip(t *testing.T) {
	initCfg := testConfig(wire.WhatAmIPeer, 0x01, 0x02, 0x03, 0x04)
	respCfg := testConfig(wire.WhatAmIPeer, 0xAA, 0xBB, 0xCC, 0xDD)
	initiator, responder := runBoth(t, initCfg, respCfg)
	if initiator.err != nil || responder.err != nil {
		t.Fatalf("initiator: %v, responder: %v", initiator.err, responder.err)
	}
	i, r := initiator.res, responder.res

	// Each side identifies the other.
	if !i.PeerZID.Equal(respCfg.ZID) {
		t.Errorf("initiator peer zid = %v, want %v", i.PeerZID, respCfg.ZID)
	}
	if !r.PeerZID.Equal(initCfg.ZID) {
		t.Errorf("responder peer zid = %v, want %v", r.PeerZID, initCfg.ZID)
	}

	// initial_sn is symmetric: SHAKE128(my,peer) on each side.
	if i.MyInitialSN != r.PeerInitialSN {
		t.Errorf("initiator MyInitialSN=%d but responder PeerInitialSN=%d", i.MyInitialSN, r.PeerInitialSN)
	}
	if r.MyInitialSN != i.PeerInitialSN {
		t.Errorf("responder MyInitialSN=%d but initiator PeerInitialSN=%d", r.MyInitialSN, i.PeerInitialSN)
	}

	// Both negotiated the same QoS / batch / resolution.
	if i.QoSEnabled != r.QoSEnabled {
		t.Errorf("QoS mismatch: initiator=%v responder=%v", i.QoSEnabled, r.QoSEnabled)
	}
	if i.NegotiatedBatchSize != r.NegotiatedBatchSize {
		t.Errorf("BatchSize mismatch: %d vs %d", i.NegotiatedBatchSize, r.NegotiatedBatchSize)
	}
	if i.NegotiatedResolution != r.NegotiatedResolution {
		t.Errorf("Resolution mismatch: %#x vs %#x", i.NegotiatedResolution, r.NegotiatedResolution)
	}
}

// TestDoResponderConnectionToSelf verifies the responder side
// fires CONNECTION_TO_SELF when an INIT SYN arrives bearing the
// responder's own ZID, and tells the initiator so.
func TestDoResponderConnectionToSelf(t *testing.T) {
	cfg := testConfig(wire.WhatAmIPeer, bytes.Repeat([]byte{0x42}, 16)...)
	initiator, responder := runBoth(t, cfg, cfg)
	wantCloseReason(t, "responder", responder.err, wire.CloseReasonConnectionToSelf)
	wantCloseReason(t, "initiator", initiator.err, wire.CloseReasonConnectionToSelf)
}

// TestDoResponderCookieMismatch: an OPEN SYN that does not echo the
// cookie of the INIT ACK is refused with a CLOSE.
func TestDoResponderCookieMismatch(t *testing.T) {
	initiator, responder := testutil.NewPipeLinks(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	respCh := make(chan error, 1)
	go func() {
		_, err := DoResponder(ctx, responder, testConfig(wire.WhatAmIPeer, 0x01))
		respCh <- err
	}()

	if err := writeTransport(initiator, &wire.Init{
		Version:     wire.ProtoVersion,
		ZID:         wire.ZenohID{Bytes: []byte{0x99, 0x88}},
		WhatAmI:     wire.WhatAmIPeer,
		HasSizeInfo: true,
		Resolution:  wire.DefaultResolution,
		BatchSize:   65535,
	}); err != nil {
		t.Fatalf("write INIT SYN: %v", err)
	}
	if _, err := readInitAck(initiator); err != nil {
		t.Fatalf("read INIT ACK: %v", err)
	}
	if err := writeTransport(initiator, &wire.Open{Lease: 1000, Cookie: []byte("not-the-real-cookie")}); err != nil {
		t.Fatalf("write OPEN SYN: %v", err)
	}
	_, err := readOpenAck(initiator)
	wantCloseReason(t, "initiator", err, wire.CloseReasonInvalid)
	if err := <-respCh; err == nil || !strings.Contains(err.Error(), "cookie mismatch") {
		t.Errorf("responder err = %v, want a cookie mismatch", err)
	}
}
