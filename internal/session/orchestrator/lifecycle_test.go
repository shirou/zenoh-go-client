package orchestrator

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/scout"
	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/testutil"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// TestCloseWhileReconnecting: the session is closed after the reconnect has
// started a runtime and before it has registered it. Close does not see that
// runtime then, but waits for the loop, which must not wait for the runtime.
func TestCloseWhileReconnecting(t *testing.T) {
	ep := freeEndpoint(t)
	start(t, listeningPeer(zid(2), ep))
	o := &Orchestrator{
		cfg:   Config{ZID: zid(1), WhatAmI: wire.WhatAmIClient, Endpoints: []string{ep}},
		inner: session.New(),
		done:  make(chan struct{}),
	}
	rt, err := o.dialAndRun(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	_ = o.inner.Close()
	o.installRuntime(rt)
	go o.runReconnectLoop()
	if !closesSoon(o.done) {
		t.Error("the reconnect loop goes on after Close")
		rt.Shutdown()
		<-o.done
	}
}

// TestCloseDuringBackoff: Close does not wait for the next attempt.
func TestCloseDuringBackoff(t *testing.T) {
	hour := session.ReconnectConfig{InitialMs: 3600_000, MaxMs: 3600_000, IncreaseFactor: 1}
	// Close comes during the attempt that fails, or right after it.
	closeAfterAttempt := func(t *testing.T, o *Orchestrator, dialled <-chan struct{}) {
		if !closesSoon(dialled) {
			t.Fatal("no attempt to connect")
		}
		expectClose(t, o)
	}
	t.Run("client", func(t *testing.T) {
		ep := freeEndpoint(t)
		router := start(t, listeningPeer(zid(2), ep))
		broken, dialled := brokenNode(t)
		o := start(t, Config{ZID: zid(1), WhatAmI: wire.WhatAmIClient, Endpoints: []string{ep, broken}, Reconnect: hour})
		router.closeAllListeners() // first, or the client could still dial it
		router.Close()
		closeAfterAttempt(t, o, dialled)
	})
	t.Run("peer", func(t *testing.T) {
		broken, dialled := brokenNode(t)
		closeAfterAttempt(t, start(t, Config{
			Peer: true, ZID: zid(1), WhatAmI: wire.WhatAmIPeer, Endpoints: []string{broken}, Reconnect: hour,
		}), dialled)
	})
}

// TestFailedStartLeavesNothing: a peer that cannot start says so, and keeps no
// address, whether it had bound one before it failed or not.
func TestFailedStartLeavesNothing(t *testing.T) {
	taken := freeEndpoint(t)
	start(t, listeningPeer(zid(2), taken))
	free := freeEndpoint(t)
	for name, cfg := range map[string]Config{
		"malformed endpoint":        {ListenEndpoints: []string{free}, Endpoints: []string{"nonsense"}},
		"malformed oneOf endpoint":  {ListenEndpoints: []string{free}, OneOfEndpoints: [][]string{{taken, "nonsense"}}},
		"malformed listen endpoint": {ListenEndpoints: []string{free, "nonsense"}},
		"address in use":            {ListenEndpoints: []string{free, taken}},
		"cannot listen on scheme":   {ListenEndpoints: []string{free, "quic/127.0.0.1:1"}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg.Peer, cfg.ZID, cfg.WhatAmI = true, zid(1), wire.WhatAmIPeer
			inner := session.New(session.WithMultiRuntime())
			defer inner.Close()
			if o, err := Start(t.Context(), inner, cfg); err == nil {
				o.Close()
				t.Fatal("Start succeeded")
			}
			start(t, listeningPeer(zid(3), free)).Close()
		})
	}
}

// TestStartWithoutScouting: a peer that cannot use the scouting group works
// all the same.
func TestStartWithoutScouting(t *testing.T) {
	ep := freeEndpoint(t)
	cfg := listeningPeer(zid(1), ep)
	cfg.Scout = &scout.Options{MulticastAddress: "nonsense", Timeout: -1}
	cfg.AnswerScouting = true
	cfg.AutoconnectMask = 1 << wire.WhatAmIPeer
	start(t, cfg)
	start(t, Config{ZID: zid(2), WhatAmI: wire.WhatAmIClient, Endpoints: []string{ep}})
}

// flakyListener returns its results one by one, and then that it is closed.
type flakyListener struct {
	link.Listener // the methods the accept loop does not use
	results       []any
}

func (l *flakyListener) Accept(context.Context) (link.Link, error) {
	if len(l.results) == 0 {
		return nil, link.ErrListenerClosed
	}
	r := l.results[0]
	l.results = l.results[1:]
	if err, ok := r.(error); ok {
		return nil, err
	}
	return r.(link.Link), nil
}

// closeCountingLink is a link whose peer sends nothing useful.
type closeCountingLink struct {
	link.Link
	closed chan struct{}
}

func (l closeCountingLink) ReadBatch([]byte) (int, error)  { return 0, errors.New("broken") }
func (l closeCountingLink) RemoteLocator() locator.Locator { return locator.Locator{} }
func (l closeCountingLink) Close() error                   { close(l.closed); return nil }

// TestAcceptLoopSurvivesErrors: neither a failed accept nor a failed
// handshake keeps later connections out.
func TestAcceptLoopSurvivesErrors(t *testing.T) {
	o := newBarePeer(zid(1))
	defer closeBare(o)
	first, second := make(chan struct{}), make(chan struct{})
	o.runAcceptLoop(&flakyListener{results: []any{
		errors.New("too many open files"),
		closeCountingLink{closed: first},
		closeCountingLink{closed: second},
	}})
	for i, ch := range []chan struct{}{first, second} {
		if !closesSoon(ch) {
			t.Errorf("link %d was not taken, or not closed after its handshake failed", i+1)
		}
	}
}

// TestDialDiscoveredPeerTriesEachLocator: locators that lead nowhere, or to
// another node, do not keep the peer from being reached.
func TestDialDiscoveredPeerTriesEachLocator(t *testing.T) {
	wrong := freeEndpoint(t)
	other := start(t, listeningPeer(zid(3), wrong))
	right := freeEndpoint(t)
	start(t, listeningPeer(zid(2), right))
	o := newBarePeer(zid(1))
	defer closeBare(o)
	o.DialDiscoveredPeer(scout.Hello{
		WhatAmI: wire.WhatAmIPeer, ZID: zid(2),
		Locators: []string{"nonsense", "tcp/" + testutil.RefusedTCPAddr(t), wrong, right},
	})
	if o.inner.RuntimeFor(zid(2).Bytes) == nil {
		t.Error("no link to the peer")
	}
	if o.inner.RuntimeFor(zid(3).Bytes) != nil || other.inner.RuntimeFor(zid(1).Bytes) != nil {
		t.Error("linked to a node that is not the one discovered")
	}
}

// TestPeerReturnsBeforeItsLossIsHandled: a peer whose lost link is still
// registered connects again, on a link that would lose to a live one.
func TestPeerReturnsBeforeItsLossIsHandled(t *testing.T) {
	o := newBarePeer(zid(1))
	defer closeBare(o)
	accept := func() (local, remote linkEnd) {
		remote, local = handshaken(t, peerHandshake(zid(2)), o.handshakeConfig())
		return local, remote
	}
	local, remote := accept()
	old, err := o.inner.Run(session.RunConfig{Link: local.lnk, Result: local.result})
	if err != nil {
		t.Fatal(err)
	}
	o.installRuntime(old) // and nobody waits for its end
	_ = remote.lnk.Close()
	if !closesSoon(old.LinkClosed) {
		t.Fatal("the loss of the link went unnoticed")
	}

	local, _ = accept()
	rt, err := o.startRuntimeForPeer(local.lnk, local.result, false)
	if err != nil {
		t.Fatal(err)
	}
	if rt == old || o.inner.RuntimeFor(zid(2).Bytes) != rt {
		t.Error("the lost link was kept instead of the new one")
	}
}

// TestOnHelloIgnores: no dial for nodes of other roles, for ourselves, and for
// peers there is a link to.
func TestOnHelloIgnores(t *testing.T) {
	o := newBarePeer(zid(1))
	defer closeBare(o)
	o.cfg.AutoconnectMask = 1 << wire.WhatAmIPeer
	dialled, _ := handshaken(t, o.handshakeConfig(), peerHandshake(zid(2)))
	if _, err := o.startRuntimeForPeer(dialled.lnk, dialled.result, true); err != nil {
		t.Fatal(err)
	}
	for name, h := range map[string]scout.Hello{
		"router":      {WhatAmI: wire.WhatAmIRouter, ZID: zid(9)},
		"ourselves":   {WhatAmI: wire.WhatAmIPeer, ZID: zid(1)},
		"linked peer": {WhatAmI: wire.WhatAmIPeer, ZID: zid(2)},
	} {
		h.Locators = []string{"tcp/" + testutil.RefusedTCPAddr(t)}
		o.onHello(h)
		o.scoutDialsMu.Lock()
		if len(o.scoutDials) != 0 {
			t.Errorf("%s: dialled", name)
			clear(o.scoutDials)
		}
		o.scoutDialsMu.Unlock()
	}
}

// TestGossipIgnores: what does not name a node to dial is skipped, without
// losing the rest of the message.
func TestGossipIgnores(t *testing.T) {
	g := newTestGossip(t)
	peer, client := addLink(g, 2, wire.WhatAmIPeer), addLink(g, 3, wire.WhatAmIClient)
	node := func(psid uint64, id wire.ZenohID, whatAmI wire.WhatAmI) wire.LinkState {
		return wire.LinkState{PSID: psid, SN: 1, ZID: id, WhatAmI: whatAmI, HasWhatAmI: true,
			Locators: []string{"tcp/127.0.0.1:1"}}
	}
	noRole := node(4, zid(14), 0)
	noRole.HasWhatAmI = false // it is a router then

	g.receive(peer.rt, []byte{0xff})
	receive(t, g, client, node(1, zid(10), wire.WhatAmIPeer))
	receive(t, g, peer,
		node(1, zid(1), wire.WhatAmIPeer), // ourselves
		node(2, zid(12), wire.WhatAmIRouter),
		node(3, wire.ZenohID{}, wire.WhatAmIPeer), // a number never explained
		noRole,
		node(5, zid(15), wire.WhatAmIPeer))

	g.mu.Lock()
	defer g.mu.Unlock()
	var heard []string
	for key := range g.heard {
		heard = append(heard, key)
	}
	if want := []string{string([]byte{15})}; !slices.Equal(heard, want) {
		t.Errorf("nodes to dial = %q, want %q", heard, want)
	}
}
