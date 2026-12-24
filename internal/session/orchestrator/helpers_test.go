package orchestrator

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/session/handshake"
	"github.com/shirou/zenoh-go-client/internal/testutil"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// waitFor bounds everything that should happen at once.
const waitFor = 5 * time.Second

func zid(b ...byte) wire.ZenohID { return wire.ZenohID{Bytes: b} }

// freeEndpoint returns a tcp locator to listen on. Where possible it is not on
// 127.0.0.1, where the connections of other tests could take the port first.
func freeEndpoint(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", testutil.UDPLoopback()+":0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return "tcp/" + ln.Addr().String()
}

// brokenNode returns the locator of a node with which every handshake fails.
// Each attempt is announced on the channel.
func brokenNode(t *testing.T) (endpoint string, dialled <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	attempts := make(chan struct{}, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			attempts <- struct{}{}
			_ = c.Close()
		}
	}()
	return "tcp/" + ln.Addr().String(), attempts
}

// newBarePeer returns a peer without loops of its own. The caller closes it
// with closeBare.
func newBarePeer(id wire.ZenohID) *Orchestrator {
	return &Orchestrator{
		cfg: Config{
			Peer:      true,
			ZID:       id,
			WhatAmI:   wire.WhatAmIPeer,
			Reconnect: session.ReconnectConfig{InitialMs: 10, MaxMs: 500, IncreaseFactor: 2},
		},
		inner:      session.New(session.WithMultiRuntime()),
		scoutDials: make(map[string]struct{}),
	}
}

func closeBare(o *Orchestrator) {
	_ = o.inner.Close()
	for _, rt := range o.inner.SnapshotRuntimes() {
		rt.Shutdown()
	}
	o.peerWG.Wait()
}

// start is Start for a session that the test closes when it ends, unless it
// has done so itself.
func start(t *testing.T, cfg Config) *Orchestrator {
	t.Helper()
	inner := session.New()
	if cfg.Peer {
		inner = session.New(session.WithMultiRuntime())
	}
	ctx, cancel := context.WithTimeout(t.Context(), waitFor)
	defer cancel()
	o, err := Start(ctx, inner, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { expectClose(t, o) })
	return o
}

// listeningPeer is the configuration of a peer that only listens.
func listeningPeer(id wire.ZenohID, endpoint string) Config {
	return Config{Peer: true, ZID: id, WhatAmI: wire.WhatAmIPeer, ListenEndpoints: []string{endpoint}}
}

// peerHandshake is the handshake configuration of the peer id.
func peerHandshake(id wire.ZenohID) handshake.Config {
	cfg := handshake.DefaultConfig()
	cfg.ZID, cfg.WhatAmI = id, wire.WhatAmIPeer
	return cfg
}

// linkEnd is one end of a link after its handshake.
type linkEnd struct {
	lnk    link.Link
	result *handshake.Result
}

// handshaken returns the ends of a new link, dialled by from and accepted by to.
func handshaken(t testing.TB, from, to handshake.Config) (dialled, accepted linkEnd) {
	t.Helper()
	a, b := testutil.NewPipeLinks(t)
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	responder := make(chan error, 1)
	accepted.lnk, dialled.lnk = b, a
	go func() {
		var err error
		accepted.result, err = handshake.DoResponder(ctx, b, to)
		responder <- err
	}()
	var err error
	if dialled.result, err = handshake.DoInitiator(ctx, a, from); err != nil {
		t.Fatal(err)
	}
	if err := <-responder; err != nil {
		t.Fatal(err)
	}
	return dialled, accepted
}

func mustKE(t *testing.T, s string) keyexpr.KeyExpr {
	t.Helper()
	ke, err := keyexpr.New(s)
	if err != nil {
		t.Fatal(err)
	}
	return ke
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// closesSoon waits until ch is closed, or something is sent on it.
func closesSoon(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	case <-time.After(waitFor):
		return false
	}
}

// eventually polls cond, for state that nothing announces.
func eventually(cond func() bool) bool {
	for deadline := time.Now().Add(waitFor); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}
	return true
}

// expectClose closes o, again if need be, and fails the test if that takes long.
func expectClose(t *testing.T, o *Orchestrator) {
	t.Helper()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		o.Close()
	}()
	if !closesSoon(closed) {
		t.Error("Close hangs")
	}
}
