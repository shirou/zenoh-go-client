package orchestrator

import (
	"fmt"
	"net"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/session/handshake"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

func newTestGossip(t *testing.T) *gossip {
	o := &Orchestrator{
		cfg: Config{
			Peer:                  true,
			ZID:                   wire.ZenohID{Bytes: []byte{1}},
			WhatAmI:               wire.WhatAmIPeer,
			GossipAutoconnectMask: 1 << wire.WhatAmIPeer,
			Reconnect:             session.ReconnectConfig{MaxMs: 10},
		},
		inner:      session.New(session.WithMultiRuntime()),
		scoutDials: make(map[string]struct{}),
	}
	t.Cleanup(func() {
		_ = o.inner.Close()
		o.peerWG.Wait()
	})
	return newGossip(o)
}

// addLink enters a link to the node zid, without a sender.
func addLink(g *gossip, zid byte, whatAmI wire.WhatAmI) *gossipLink {
	l := g.link(&session.Runtime{Result: &handshake.Result{
		PeerZID: wire.ZenohID{Bytes: []byte{zid}}, PeerWhatAmI: whatAmI,
	}})
	l.up = true
	g.sn++
	return l
}

func receive(t *testing.T, g *gossip, l *gossipLink, states ...wire.LinkState) {
	t.Helper()
	body, err := wire.EncodeLinkStates(states)
	if err != nil {
		t.Fatal(err)
	}
	g.receive(l.rt, body)
}

// TestGossipNews: a peer gets the locators of us and of our other neighbours,
// a router the numbers of all our neighbours, and nobody gets the same twice.
func TestGossipNews(t *testing.T) {
	g := newTestGossip(t)
	peer := addLink(g, 2, wire.WhatAmIPeer)
	other := addLink(g, 3, wire.WhatAmIPeer)
	router := addLink(g, 4, wire.WhatAmIRouter)
	own := []string{"tcp/own:1"}
	check := func(what string, l *gossipLink, want ...wire.LinkState) {
		t.Helper()
		got := g.newsWith(l, own)
		for _, s := range got {
			slices.Sort(s.Links)
		}
		slices.SortFunc(got, func(a, b wire.LinkState) int { return int(a.PSID) - int(b.PSID) })
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", what, got, want)
		}
	}
	state := func(psid, sn uint64, zid byte, whatAmI wire.WhatAmI, locators []string, links ...uint64) wire.LinkState {
		return wire.LinkState{PSID: psid, SN: sn, ZID: wire.ZenohID{Bytes: []byte{zid}},
			WhatAmI: whatAmI, HasWhatAmI: true, Locators: locators, Links: links}
	}

	check("peer, first", peer, state(0, 3, 1, wire.WhatAmIPeer, own))
	check("router, first", router,
		state(0, 3, 1, wire.WhatAmIPeer, own, 1, 2, 3),
		state(1, 0, 2, wire.WhatAmIPeer, nil),
		state(2, 0, 3, wire.WhatAmIPeer, nil),
		state(3, 0, 4, wire.WhatAmIRouter, nil))
	check("peer, nothing new", peer)
	check("router, nothing new", router)

	receive(t, g, other, state(0, 7, 3, wire.WhatAmIPeer, []string{"tcp/other:1"}))
	receive(t, g, other, state(0, 6, 3, wire.WhatAmIPeer, []string{"tcp/outdated:1"}))
	check("peer, after its neighbour told its locators", peer,
		state(2, 7, 3, wire.WhatAmIPeer, []string{"tcp/other:1"}))

	receive(t, g, other, state(0, 8, 3, wire.WhatAmIPeer, []string{"tcp/other:1"}))
	check("peer, after its neighbour told the same again", peer)

	g.linkDown(other.rt)
	check("router, after a link was lost", router, state(0, 4, 1, wire.WhatAmIPeer, own, 1, 3))
}

// TestGossipHeardIsBounded: a neighbour that makes up nodes neither fills the
// memory nor keeps us from learning of others once it stops.
func TestGossipHeardIsBounded(t *testing.T) {
	g := newTestGossip(t)
	var last *gossipLink
	for _, zid := range []byte{2, 3} {
		l := addLink(g, zid, wire.WhatAmIPeer)
		last = l
		states := make([]wire.LinkState, maxHeard+10)
		for i := range states {
			states[i] = wire.LinkState{
				PSID: uint64(i), SN: 1, ZID: wire.ZenohID{Bytes: []byte{zid, byte(i), byte(i >> 8), 1}},
				WhatAmI: wire.WhatAmIPeer, HasWhatAmI: true, Locators: []string{"tcp/127.0.0.1:1"},
			}
		}
		receive(t, g, l, states...)
		g.mu.Lock()
		if len(l.zids) != maxHeard || len(g.heard) != maxHeard {
			t.Errorf("%d numbers and %d nodes kept, want %d each", len(l.zids), len(g.heard), maxHeard)
		}
		g.mu.Unlock()
	}
	nodes := func() int {
		g.mu.Lock()
		defer g.mu.Unlock()
		return len(g.heard)
	}

	g.redial(time.Now())
	if n := nodes(); n != maxHeard {
		t.Errorf("%d nodes left before their time is over, want %d", n, maxHeard)
	}
	g.redial(time.Now().Add(gossipRetryWindow + time.Second))
	if n := nodes(); n != 0 {
		t.Errorf("%d unreachable nodes are still remembered", n)
	}

	news := wire.LinkState{
		PSID: 1 << 20, SN: 1, ZID: wire.ZenohID{Bytes: []byte{8}},
		WhatAmI: wire.WhatAmIPeer, HasWhatAmI: true, Locators: []string{"tcp/127.0.0.1:1"},
	}
	receive(t, g, last, news)
	if n := nodes(); n != 1 {
		t.Errorf("%d nodes after one more was told, want 1", n)
	}
	news.SN, news.Locators = 2, []string{}
	receive(t, g, last, news)
	if n := nodes(); n != 0 {
		t.Error("a node that no longer listens is still remembered")
	}
}

// TestGossipRedials: a node that could not be dialled when we heard of it, or
// that the dial did not get a link to, is tried again.
func TestGossipRedials(t *testing.T) {
	g := newTestGossip(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	expectDial := func(what string) {
		t.Helper()
		_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second))
		c, err := ln.Accept()
		if err != nil {
			t.Fatalf("%s: the node was not dialled", what)
		}
		_ = c.Close() // the handshake fails
	}
	g.o.scoutDialsMu.Lock()
	for i := range maxScoutDials {
		g.o.scoutDials[fmt.Sprint(i)] = struct{}{}
	}
	g.o.scoutDialsMu.Unlock()
	receive(t, g, addLink(g, 2, wire.WhatAmIPeer), wire.LinkState{
		PSID: 5, SN: 1, ZID: wire.ZenohID{Bytes: []byte{9}},
		WhatAmI: wire.WhatAmIPeer, HasWhatAmI: true, Locators: []string{"tcp/" + ln.Addr().String()},
	})
	g.o.scoutDialsMu.Lock()
	clear(g.o.scoutDials)
	g.o.scoutDialsMu.Unlock()
	expectDial("once there is room")
	expectDial("after a failure")
}

func TestWithoutLoopback(t *testing.T) {
	for _, tc := range []struct{ in, want []string }{
		{[]string{"tcp/127.0.0.1:1", "tcp/192.0.2.1:1", "udp/[::1]:1"}, []string{"tcp/192.0.2.1:1"}},
		{[]string{"tcp/127.0.0.1:1", "udp/[::1]:1"}, []string{"tcp/127.0.0.1:1", "udp/[::1]:1"}},
		{nil, []string{}},
	} {
		if got := withoutLoopback(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("withoutLoopback(%v) = %v, want %v", tc.in, fmt.Sprintf("%#v", got), tc.want)
		}
	}
}
