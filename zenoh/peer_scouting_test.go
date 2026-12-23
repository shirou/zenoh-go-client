package zenoh

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/shirou/zenoh-go-client/internal/scout"
	"github.com/shirou/zenoh-go-client/internal/testutil"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// testScouting returns scouting on a group of the test's own, so that nodes
// elsewhere on the network stay out of it.
func testScouting(t *testing.T) ScoutingConfig {
	t.Helper()
	testutil.RequireMulticastLoopback(t)
	return ScoutingConfig{MulticastAddress: fmt.Sprintf("224.0.0.244:%d", 27400+time.Now().UnixNano()%200)}
}

// wildcardEndpoint returns a free listen endpoint on every interface.
func wildcardEndpoint(t *testing.T) string {
	t.Helper()
	_, port, err := net.SplitHostPort(peerListenAddr(t))
	if err != nil {
		t.Fatal(err)
	}
	return "tcp/0.0.0.0:" + port
}

// TestPeersFindEachOther: two peers that know nothing of each other connect
// through scouting, and do so again after the link is lost.
func TestPeersFindEachOther(t *testing.T) {
	sc := testScouting(t)
	quiet := sc
	quiet.DisableReplies = true
	for _, tc := range []struct {
		name string
		a, b Config
	}{
		{"both dial", Config{Scouting: sc}, Config{Scouting: sc}},
		{"only one dials", Config{Scouting: quiet}, Config{Scouting: sc, AutoconnectMask: WhatRouter}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
			open := func(cfg Config) *Session {
				cfg.Mode = ModePeer
				cfg.ListenEndpoints = []string{wildcardEndpoint(t)}
				s, err := tryOpen(cfg)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			a := open(tc.a)
			defer a.Close()
			b := open(tc.b)
			defer b.Close()

			connected := func() bool { return hasPeerZID(a, b.ZId()) && hasPeerZID(b, a.ZId()) }
			if err := waitForCondition(5*time.Second, connected); err != nil {
				t.Fatalf("the peers did not connect: %v", err)
			}
			checkPuts(t, a, b, []byte("found"))

			lost := a.snapshotRuntime()
			lost.Shutdown()
			<-lost.Done()
			if err := waitForCondition(8*time.Second, func() bool {
				return a.snapshotRuntime() != lost && connected()
			}); err != nil {
				t.Fatalf("the peers did not connect again: %v", err)
			}
			checkPuts(t, b, a, []byte("found again"))
		})
	}
}

// TestScoutFindsPeer: Scout finds a peer unless it has replies disabled. The
// two peers here stay apart, as neither connects to what it finds.
func TestScoutFindsPeer(t *testing.T) {
	sc := testScouting(t)
	quiet := sc
	quiet.DisableReplies = true
	addr := peerListenAddr(t)
	peer := mustOpen(t, Config{Mode: ModePeer, ListenEndpoints: []string{"tcp/" + addr}, Scouting: sc,
		DisableAutoconnect: true})
	other := mustOpen(t, Config{Mode: ModePeer, ListenEndpoints: []string{"tcp/" + peerListenAddr(t)}, Scouting: quiet,
		DisableAutoconnect: true})

	ch, err := Scout(Config{Scouting: sc}, NewFifoChannel[Hello](4), &ScoutOptions{TimeoutMs: 1500})
	if err != nil {
		t.Fatal(err)
	}
	var got []Hello
	for h := range ch {
		got = append(got, h)
	}
	if len(got) != 1 {
		t.Fatalf("got %v, want one HELLO", got)
	}
	h := got[0]
	if !h.ZId().Equal(peer.ZId()) || h.WhatAmI() != WhatAmIPeer ||
		len(h.Locators()) != 1 || h.Locators()[0] != "tcp/"+addr {
		t.Errorf("got %v, want %v at tcp/%s", h, peer.ZId(), addr)
	}
	if countRuntimes(peer) != 0 || countRuntimes(other) != 0 {
		t.Error("the peers connected although autoconnect is disabled")
	}
}

// TestDisableAutoconnectSendsNoScout: a peer that connects to nothing it could
// find does not look for it either.
func TestDisableAutoconnectSendsNoScout(t *testing.T) {
	sc := testScouting(t)
	scouted := make(chan struct{}, 1)
	r, err := scout.NewResponder(scout.ResponderOptions{
		MulticastAddress: sc.MulticastAddress,
		ZID:              wire.ZenohID{Bytes: []byte{1}},
		WhatAmI:          wire.WhatAmIPeer,
		Locators: func(net.IP) []string {
			select {
			case scouted <- struct{}{}:
			default:
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx) }()
	defer func() { cancel(); <-done }()

	listen := func() []string { return []string{"tcp/" + peerListenAddr(t)} }
	mustOpen(t, Config{Mode: ModePeer, ListenEndpoints: listen(), Scouting: sc, DisableAutoconnect: true})
	select {
	case <-scouted:
		t.Fatal("got a SCOUT although autoconnect is disabled")
	case <-time.After(300 * time.Millisecond):
	}
	mustOpen(t, Config{Mode: ModePeer, ListenEndpoints: listen(), Scouting: sc})
	select {
	case <-scouted:
	case <-time.After(3 * time.Second):
		t.Fatal("got no SCOUT from a peer with autoconnect")
	}
}
