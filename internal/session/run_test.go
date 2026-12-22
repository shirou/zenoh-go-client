package session

import (
	"context"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/session/handshake"
	"github.com/shirou/zenoh-go-client/internal/testutil"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// startClient opens a session against the real responder over a pipe and
// runs it. Once the responder's handshake is done, serve takes over the
// peer's end of the link; it must return when that link closes.
func startClient(t *testing.T, leaseMillis uint64, serve func(peer link.Link)) (*Session, *Runtime) {
	t.Helper()
	clientLink, serverLink := testutil.NewPipeLinks(t)
	config := func(whatAmI wire.WhatAmI, zid byte) handshake.Config {
		cfg := handshake.DefaultConfig()
		cfg.ZID = wire.ZenohID{Bytes: []byte{zid}}
		cfg.WhatAmI = whatAmI
		cfg.LeaseMillis = leaseMillis
		return cfg
	}

	s := New()
	peerDone := make(chan error, 1)
	go func() {
		_, err := handshake.DoResponder(context.Background(), serverLink, config(wire.WhatAmIRouter, 0x01))
		if err == nil {
			serve(serverLink)
		}
		peerDone <- err
	}()
	t.Cleanup(func() {
		_ = clientLink.Close()
		_ = s.Close()
		if err := <-peerDone; err != nil {
			t.Errorf("peer handshake: %v", err)
		}
	})

	if err := s.BeginHandshake(); err != nil {
		t.Fatal(err)
	}
	res, err := handshake.DoInitiator(context.Background(), clientLink, config(wire.WhatAmIClient, 0x02))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := s.Run(RunConfig{Link: clientLink, Result: res})
	if err != nil {
		t.Fatal(err)
	}
	return s, rt
}

// waitLinkClosed waits for the runtime to notice that its link is gone.
func waitLinkClosed(t *testing.T, rt *Runtime) {
	t.Helper()
	select {
	case <-rt.LinkClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("LinkClosed did not close within 2s")
	}
}

// TestSessionRunHandshakeAndKeepalive: Run starts the keepalive
// goroutine, and Close joins every goroutine, which goleak checks.
func TestSessionRunHandshakeAndKeepalive(t *testing.T) {
	keepalives := make(chan struct{}, 1)
	peerDone := make(chan struct{})
	// 400 ms lease → a KEEPALIVE every ~100 ms.
	s, _ := startClient(t, 400, func(peer link.Link) {
		defer close(peerDone)
		buf := make([]byte, codec.MaxBatchSize)
		for {
			n, err := peer.ReadBatch(buf)
			if err != nil {
				return
			}
			h, err := codec.NewReader(buf[:n]).DecodeHeader()
			if err != nil {
				return
			}
			if h.ID == wire.IDTransportKeepAlive {
				select {
				case keepalives <- struct{}{}:
				default:
				}
			}
		}
	})

	select {
	case <-keepalives:
	case <-time.After(2 * time.Second):
		t.Fatal("no KEEPALIVE received within 2s")
	}

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if !s.IsClosed() {
		t.Error("IsClosed should be true after Close")
	}
	select {
	case <-peerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not close the link")
	}
}

// TestSessionRunPeerCloseTriggersShutdown: peer sends CLOSE → reader
// observes it, triggers link close, client-side shuts down cleanly.
func TestSessionRunPeerCloseTriggersShutdown(t *testing.T) {
	s, rt := startClient(t, 10_000, func(peer link.Link) {
		closeBytes, _ := codec.EncodeToBytes(&wire.Close{Session: true, Reason: wire.CloseReasonExpired})
		_ = peer.WriteBatch(closeBytes)
		_ = peer.Close()
	})

	select {
	case reason := <-rt.PeerClose:
		if reason != wire.CloseReasonExpired {
			t.Errorf("peer close reason = %#x, want %#x", reason, wire.CloseReasonExpired)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("peer close not observed within 2s")
	}
	waitLinkClosed(t, rt)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestSessionRunLinkDropTriggersShutdown: peer closes the link abruptly
// (no CLOSE); reader gets EOF and the session cleans up without the
// client needing to call Close first.
func TestSessionRunLinkDropTriggersShutdown(t *testing.T) {
	s, rt := startClient(t, 10_000, func(peer link.Link) { _ = peer.Close() })
	waitLinkClosed(t, rt)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
