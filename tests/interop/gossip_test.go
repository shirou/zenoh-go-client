//go:build interop

package interop

import (
	"fmt"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// openRouterPeer opens a peer that listens on a free port and knows only
// zenohd.
func openRouterPeer(t *testing.T, gossip zenoh.GossipConfig) *zenoh.Session {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	s, err := zenohtest.Open(zenoh.Config{
		Mode:            zenoh.ModePeer,
		Endpoints:       []string{zenohtest.HostEndpoint},
		ListenEndpoints: []string{"tcp/" + addr},
		Scouting:        zenoh.ScoutingConfig{MulticastMode: zenoh.MulticastOff, Gossip: gossip},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	zenohtest.Await(t, "the link to zenohd", 5*time.Second, func() bool { return len(s.RoutersZId()) == 1 })
	return s
}

func hasPeer(s, peer *zenoh.Session) bool {
	return slices.ContainsFunc(s.PeersZId(), peer.ZId().Equal)
}

// TestGossipThroughRouter: two Go peers learn each other's locators from
// zenohd and connect. A sample arrives once, although zenohd is linked to both
// as well; peers that stay apart get it from zenohd if that is older than 1.10,
// which no longer forwards between the peers of a router.
func TestGossipThroughRouter(t *testing.T) {
	zenohtest.RequireZenohd(t)
	for _, tc := range []struct {
		name   string
		gossip zenoh.GossipConfig
		linked bool
	}{
		{"connect", zenoh.GossipConfig{}, true},
		{"stay apart", zenoh.GossipConfig{DisableAutoconnect: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !tc.linked && zenohdIsAtLeast110() {
				t.Skip("this zenohd does not forward between its peers")
			}
			a := openRouterPeer(t, tc.gossip)
			b := openRouterPeer(t, tc.gossip)
			if tc.linked {
				zenohtest.Await(t, "the peers to connect", 5*time.Second, func() bool {
					return hasPeer(a, b) && hasPeer(b, a)
				})
			}
			ke, err := zenoh.NewKeyExpr(fmt.Sprintf("interop/gossip/%t", tc.linked))
			if err != nil {
				t.Fatal(err)
			}
			var log zenohtest.SampleLog
			sub, err := b.DeclareSubscriber(ke, zenoh.Closure[zenoh.Sample]{Call: log.Add})
			if err != nil {
				t.Fatal(err)
			}
			defer sub.Drop()
			// Also lets zenohd take in the links of both.
			time.Sleep(time.Second)
			if got := len(a.PeersZId()); (got == 1) != tc.linked {
				t.Fatalf("a has %d peers", got)
			}
			want := []string{"0", "1", "2"}
			for _, p := range want {
				if err := a.Put(ke, zenoh.NewZBytesFromString(p), nil); err != nil {
					t.Fatal(err)
				}
			}
			log.WaitCount(t, len(want), 5*time.Second)
			time.Sleep(300 * time.Millisecond) // for a second copy
			if got := log.Snapshot(); !slices.Equal(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
		})
	}
}
