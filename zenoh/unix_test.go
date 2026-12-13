package zenoh

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/scout"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// TestUnixClientToPeer sends a Put from a client to a peer listening on a
// Unix socket.
func TestUnixClientToPeer(t *testing.T) {
	// Not t.TempDir: its path can exceed the ~100 bytes a socket path holds.
	dir, err := os.MkdirTemp("", "zu")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	endpoint := "unixsock-stream/" + filepath.Join(dir, "z.sock")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	peer, err := Open(ctx, Config{
		Mode:            ModePeer,
		ListenEndpoints: []string{endpoint},
		// Keep routers or peers elsewhere on the network out of the test.
		Scouting: ScoutingConfig{MulticastMode: MulticastOff},
	})
	if err != nil {
		t.Fatalf("Open(peer): %v", err)
	}
	defer peer.Close()

	client, err := Open(ctx, Config{Endpoints: []string{endpoint}})
	if err != nil {
		t.Fatalf("Open(client): %v", err)
	}
	defer client.Close()

	// A peer with no link yet refuses declarations, so subscribe once the
	// client's link is installed on the peer side.
	if err := waitForCondition(2*time.Second, func() bool { return countRuntimes(peer) == 1 }); err != nil {
		t.Fatalf("peer never registered the client link: %v", err)
	}
	got := make(chan string, 1)
	ke, err := NewKeyExpr("demo/unix")
	if err != nil {
		t.Fatal(err)
	}
	sub, err := peer.DeclareSubscriber(ke, Closure[Sample]{
		Call: func(s Sample) { got <- string(s.Payload().Bytes()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()

	if info := client.LinkInfo(); info == nil || info.RemoteLocator != endpoint {
		t.Errorf("client LinkInfo = %+v, want remote locator %s", info, endpoint)
	}
	if err := client.Put(ke, NewZBytesFromString("over-unix"), nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	select {
	case v := <-got:
		if v != "over-unix" {
			t.Errorf("payload = %q", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("subscriber did not receive the Put sent over the Unix socket")
	}
}

// TestScoutedDialSkipsUnixLocator: a HELLO may come from another host, so
// its Unix socket locator must not be dialed on this one.
func TestScoutedDialSkipsUnixLocator(t *testing.T) {
	dir, err := os.MkdirTemp("", "zu")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	endpoint := "unixsock-stream/" + filepath.Join(dir, "z.sock")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	noScout := ScoutingConfig{MulticastMode: MulticastOff}
	local, err := Open(ctx, Config{Mode: ModePeer, ListenEndpoints: []string{endpoint}, Scouting: noScout})
	if err != nil {
		t.Fatalf("Open(local): %v", err)
	}
	defer local.Close()
	dialer, err := Open(ctx, Config{Mode: ModePeer, ListenEndpoints: []string{"tcp/" + peerListenAddr(t)}, Scouting: noScout})
	if err != nil {
		t.Fatalf("Open(dialer): %v", err)
	}
	defer dialer.Close()

	dialer.orch.DialDiscoveredPeer(scout.Hello{
		WhatAmI:  wire.WhatAmIPeer,
		ZID:      local.ZId().ToWireID(),
		Locators: []string{endpoint},
	})
	if n := countRuntimes(dialer); n != 0 {
		t.Fatalf("HELLO with a Unix locator installed %d runtime(s), want 0", n)
	}
}
