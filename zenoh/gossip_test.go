package zenoh

import (
	"testing"
	"time"

	"go.uber.org/goleak"
)

// gossipPeer opens a peer without multicast that listens on a port of its own
// and connects to endpoints.
func gossipPeer(t *testing.T, gossip GossipConfig, endpoints ...string) (s *Session, endpoint string) {
	t.Helper()
	endpoint = "tcp/" + peerListenAddr(t)
	s = mustOpen(t, Config{
		Mode:             ModePeer,
		ListenEndpoints:  []string{endpoint},
		Endpoints:        endpoints,
		Scouting:         ScoutingConfig{MulticastMode: MulticastOff, Gossip: gossip},
		ReconnectInitial: 20 * time.Millisecond,
		ReconnectMax:     200 * time.Millisecond,
	})
	return s, endpoint
}

func waitLinked(t *testing.T, a, b *Session) {
	t.Helper()
	if err := waitForCondition(5*time.Second, func() bool {
		return hasPeerZID(a, b.ZId()) && hasPeerZID(b, a.ZId())
	}); err != nil {
		t.Fatal("the peers did not connect")
	}
}

// TestGossipConnectsPeers: peers that know only a third one connect to each
// other, do so again when that link is lost, and no longer need the third one.
func TestGossipConnectsPeers(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	hub, ep := gossipPeer(t, GossipConfig{})
	defer hub.Close()
	a, _ := gossipPeer(t, GossipConfig{}, ep)
	defer a.Close()
	waitLinked(t, hub, a)
	b, _ := gossipPeer(t, GossipConfig{}, ep)
	defer b.Close()
	waitLinked(t, a, b)

	lost := a.inner.RuntimeFor(b.ZId().toWireID().Bytes)
	lost.Shutdown()
	<-lost.Done()
	waitLinked(t, a, b)

	_ = hub.Close()
	waitOnlyPeer(t, a, b)
	checkPuts(t, a, b, []byte("without the third"))
}

// TestGossipDisabled: a peer without gossip neither tells nor listens, and one
// that only does not connect is still found by others.
func TestGossipDisabled(t *testing.T) {
	for _, tc := range []struct {
		name     string
		a, b     GossipConfig
		wantLink bool
	}{
		{"disabled in one", GossipConfig{Disabled: true}, GossipConfig{}, false},
		{"no autoconnect in one", GossipConfig{DisableAutoconnect: true}, GossipConfig{}, true},
		{"no autoconnect in both", GossipConfig{DisableAutoconnect: true}, GossipConfig{DisableAutoconnect: true}, false},
		{"other role in both", GossipConfig{AutoconnectMask: WhatRouter}, GossipConfig{AutoconnectMask: WhatRouter}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hub, ep := gossipPeer(t, GossipConfig{})
			a, _ := gossipPeer(t, tc.a, ep)
			b, _ := gossipPeer(t, tc.b, ep)
			waitRuntimes(t, hub, 2)
			if tc.wantLink {
				waitLinked(t, a, b)
				return
			}
			time.Sleep(time.Second)
			if hasPeerZID(a, b.ZId()) {
				t.Error("the peers connected")
			}
		})
	}
}
