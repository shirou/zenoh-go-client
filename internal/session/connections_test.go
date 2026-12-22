package session

import (
	"slices"
	"testing"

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
