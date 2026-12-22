package session

import (
	"net"
	"slices"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/session/mcast"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// A node may be a member of two groups, and may have joined one again by the
// time the end of its old membership is reported.
func TestMulticastConnections(t *testing.T) {
	s := New()
	var got []bool
	if _, ok := s.AddConnectionListener(false, func(ev ConnectionEvent) { got = append(got, ev.Up) }, func() {}); !ok {
		t.Fatal("AddConnectionListener failed")
	}
	expect := func(live int, events ...bool) {
		t.Helper()
		if n := len(s.Connections()); n != live || !slices.Equal(got, events) {
			t.Errorf("%d connections after events %v, want %d after %v", n, got, live, events)
		}
		got = nil
	}
	a, b := &mcast.Runtime{}, &mcast.Runtime{}
	peer := &mcast.PeerEntry{ZID: wire.ZenohID{Bytes: []byte{1}}}
	again := &mcast.PeerEntry{ZID: peer.ZID}
	s.MulticastPeerUp(a, peer)
	expect(1, true)
	s.MulticastPeerUp(a, again)
	expect(1, false, true)
	s.MulticastPeerDown(a, peer)
	expect(1)
	s.MulticastPeerUp(b, peer)
	expect(2, true)
	s.MulticastPeerDown(a, again)
	expect(1, false)

	// The end of a membership may be reported before its start.
	expired := &mcast.PeerEntry{ZID: peer.ZID}
	expired.Evicted.Store(true)
	s.MulticastPeerDown(a, expired)
	s.MulticastPeerUp(a, expired)
	expect(1)
}

// Only what a peer declared is forgotten, and only once nothing connects it.
func TestForgetPeer(t *testing.T) {
	h := newTokenHarness(t)
	h.s = New(WithMultiRuntime())
	h.sub(1, "g/*", false)
	h.s.RegisterMatching(2, mustKE(t, "g/*"), MatchingSubscribers)
	coll := &collectListener{}
	h.s.AttachMatchingListener(2, coll.deliver, nil)
	h.s.armMatching(2, nil)
	declare := func(zid byte, key string) {
		h.peer = wire.ZenohID{Bytes: []byte{zid}}
		h.declare(nil, 1, key)
		h.s.onMatchingDeclare(MatchingSubscribers, h.peer, 2, mustKE(t, key))
	}
	expect := func(when string, matching bool, tokens ...string) {
		t.Helper()
		if got := h.got[1]; !slices.Equal(got, tokens) {
			t.Errorf("%s: tokens %q, want %q", when, got, tokens)
		}
		if got := coll.snapshot(); got[len(got)-1].Matching != matching {
			t.Errorf("%s: matching %v, want %v", when, !matching, matching)
		}
		h.got[1] = nil
	}

	a, _ := addPeer(h.s, 1, 1)
	b, _ := addPeer(h.s, 2, 1)
	declare(1, "g/a")
	declare(2, "g/b")
	expect("declared", true, "+g/a", "+g/b")
	h.s.UnregisterRuntime([]byte{1}, a)
	expect("a left", true, "-g/a")

	group := &mcast.Runtime{}
	member := &mcast.PeerEntry{ZID: wire.ZenohID{Bytes: []byte{2}}}
	h.s.MulticastPeerUp(group, member)
	h.s.MulticastPeerDown(group, member)
	expect("b left the group but has a link", true)
	h.s.UnregisterRuntime([]byte{2}, b)
	expect("b left", false, "-g/b")

	member = &mcast.PeerEntry{ZID: wire.ZenohID{Bytes: []byte{3}}}
	h.s.MulticastPeerUp(group, member)
	declare(3, "g/c")
	expect("c declared", true, "+g/c")
	h.s.MulticastPeerDown(group, member)
	expect("c left the group", false, "-g/c")

	d, _ := addPeer(h.s, 4, 1)
	declare(4, "g/d")
	expect("d declared", true, "+g/d")
	if err := h.s.Close(); err != nil {
		t.Fatal(err)
	}
	h.s.UnregisterRuntime([]byte{4}, d)
	expect("the session closed", true)
}

// A peer that lost its unicast link but is still in a multicast group is
// not forgotten and gets what is sent.
func TestLostLinkWithMulticast(t *testing.T) {
	loc := locator.Locator{Scheme: locator.SchemeUDP, Address: "224.0.0.224:17473"}
	lnk, err := link.DialMulticastUDP(loc, link.MulticastDialOpts{LoopbackDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	h := newTokenHarness(t)
	h.s = New(WithMultiRuntime())
	group, err := h.s.StartMulticastPeer(mcast.Config{
		Link: lnk, ZID: wire.ZenohID{Bytes: []byte{9}}, WhatAmI: wire.WhatAmIPeer,
		LeaseMillis: 10000, BatchSize: uint16(link.MulticastBatchSize), Resolution: wire.DefaultResolution,
	})
	if err != nil {
		_ = lnk.Close()
		t.Fatal(err)
	}
	h.s.AddMulticastRuntime(group)
	t.Cleanup(h.s.CloseMulticastRuntimes)
	member, _ := group.Table().Insert(&wire.Join{ZID: h.peer, Lease: 10000}, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1})

	h.sub(1, "g/*", false)
	rt, _ := addPeer(h.s, h.peer.Bytes[0], 0)
	h.declare(nil, 1, "g/a")
	closed := make(chan struct{})
	close(closed)
	rt.LinkClosed = closed
	before := h.s.Stats().Priorities[wire.QoSPriorityData].TxMessages
	if err := h.s.Broadcast(t.Context(), testPush, nil, nil, dataQoS(true, false)); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); h.s.Stats().Priorities[wire.QoSPriorityData].TxMessages == before; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("nothing was sent to the group")
		}
	}

	h.s.UnregisterRuntime(h.peer.Bytes, rt)
	h.want(1, "+g/a")
	group.Table().EvictExpired(time.Now().Add(time.Minute))
	h.s.MulticastPeerDown(group, member)
	h.want(1, "+g/a", "-g/a")
}
