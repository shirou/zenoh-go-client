package zenoh

import (
	"strings"
	"testing"
	"time"
)

// openOneOfPeer opens a peer whose only connect endpoint is a oneOf group.
func openOneOfPeer(t *testing.T, group ...string) *Session {
	t.Helper()
	return openPeer(t, "tcp/"+peerListenAddr(t), Config{
		OneOfEndpoints:   []EndpointGroup{group},
		ReconnectInitial: 20 * time.Millisecond,
		ReconnectMax:     200 * time.Millisecond,
	})
}

// waitOnlyPeer waits until s is linked to want and nobody else.
func waitOnlyPeer(t *testing.T, s, want *Session) {
	t.Helper()
	if err := waitForCondition(5*time.Second, func() bool {
		return countRuntimes(s) == 1 && hasPeerZID(s, want.ZId())
	}); err != nil {
		t.Fatalf("peers = %v, want only %v", s.PeersZId(), want.ZId())
	}
}

// TestOneOfOpensSingleLink: with every locator reachable, a group links to
// the first only.
func TestOneOfOpensSingleLink(t *testing.T) {
	epA, epB := "tcp/"+peerListenAddr(t), "tcp/"+peerListenAddr(t)
	a, b := openPeer(t, epA, Config{}), openPeer(t, epB, Config{})
	s := openOneOfPeer(t, epA, epB)
	waitOnlyPeer(t, s, a)
	// Several retry periods, in which a second link would come up.
	time.Sleep(300 * time.Millisecond)
	waitOnlyPeer(t, s, a)
	if n := countRuntimes(b); n != 0 {
		t.Errorf("the second locator has %d links, want 0", n)
	}
}

// TestOneOfBesideEndpoints: every group and every plain endpoint gets a
// link of its own.
func TestOneOfBesideEndpoints(t *testing.T) {
	var eps []string
	var peers []*Session
	for range 3 {
		ep := "tcp/" + peerListenAddr(t)
		eps = append(eps, ep)
		peers = append(peers, openPeer(t, ep, Config{}))
	}
	s := openPeer(t, "tcp/"+peerListenAddr(t),
		NewConfig().WithEndpoint(eps[0]).WithOneOf(eps[1]).WithOneOf(eps[2]))
	waitRuntimes(t, s, 3)
	for i, p := range peers {
		if !hasPeerZID(s, p.ZId()) {
			t.Errorf("no link to peer %d", i)
		}
	}
}

// TestOneOfFallsBackAndPrefersFirst: a group passes over locators that
// cannot be dialled, keeps the link it has when a preferred locator comes
// up, and goes back to the preferred one when that link is lost.
func TestOneOfFallsBackAndPrefersFirst(t *testing.T) {
	// Unix sockets, since a TCP port that is bound only later can be taken
	// by an outgoing connection in the meantime.
	epA, epB := unixEndpoint(t), unixEndpoint(t)
	b := openPeer(t, epB, Config{})
	s := openOneOfPeer(t, "quic/127.0.0.1:1", epA, epB)
	waitOnlyPeer(t, s, b)

	a := openPeer(t, epA, Config{})
	time.Sleep(300 * time.Millisecond)
	waitOnlyPeer(t, s, b)

	_ = b.Close()
	waitOnlyPeer(t, s, a)

	// All locators down, then the last one back: the group keeps trying.
	_ = a.Close()
	waitRuntimes(t, s, 0)
	waitOnlyPeer(t, s, openPeer(t, epB, Config{}))
}

// TestOneOfClient: a client given only a group links to the first locator
// that answers.
func TestOneOfClient(t *testing.T) {
	epA, epB := "tcp/"+peerListenAddr(t), "tcp/"+peerListenAddr(t)
	b := openPeer(t, epB, Config{})
	waitOnlyPeer(t, mustOpen(t, NewConfig().WithOneOf(epA, epB)), b)
}

// TestOneOfRejectsMalformedLocator: Open reports a locator that can never
// work instead of retrying it.
func TestOneOfRejectsMalformedLocator(t *testing.T) {
	s, err := tryOpen(Config{
		Mode:           ModePeer,
		OneOfEndpoints: []EndpointGroup{{"tcp/127.0.0.1:1", "nonsense"}},
		Scouting:       noScouting,
	})
	if err == nil {
		_ = s.Close()
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "nonsense") {
		t.Errorf("error %q does not name the locator", err)
	}
}

// TestOneOfSharesPeerWithEndpoint: a group and a plain endpoint that reach
// the same peer settle on one link instead of replacing each other's for
// ever, and once it is lost both dial again, the group from its first
// locator.
func TestOneOfSharesPeerWithEndpoint(t *testing.T) {
	// Unix sockets, since a TCP port that is bound only later can be taken
	// by an outgoing connection in the meantime.
	epA, epB := unixEndpoint(t), unixEndpoint(t)
	b := openPeer(t, epB, Config{ZID: "0b0b0b0b0b0b0b0b"})
	cfg := NewConfig().WithEndpoint(epB).WithOneOf(epA, epB)
	// Lower than b's, so the newest link of s wins.
	cfg.ZID = "0a0a0a0a0a0a0a0a"
	cfg.ReconnectInitial = 20 * time.Millisecond
	cfg.ReconnectMax = 200 * time.Millisecond
	s := openPeer(t, "tcp/"+peerListenAddr(t), cfg)
	waitOnlyPeer(t, s, b)
	time.Sleep(300 * time.Millisecond)
	rt := s.snapshotRuntime()
	time.Sleep(300 * time.Millisecond)
	if rt == nil || s.snapshotRuntime() != rt {
		t.Fatal("the link is still being replaced")
	}

	a := openPeer(t, epA, Config{})
	rt.Shutdown()
	if err := waitForCondition(5*time.Second, func() bool {
		return countRuntimes(s) == 2 && hasPeerZID(s, a.ZId()) && hasPeerZID(s, b.ZId())
	}); err != nil {
		t.Errorf("peers = %v, want %v and %v", s.PeersZId(), a.ZId(), b.ZId())
	}
}
