package zenoh

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/scout"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// unixEndpoint returns an endpoint for a socket in a fresh directory. It
// avoids t.TempDir, whose path can exceed the ~100 bytes a socket path
// holds.
func unixEndpoint(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "zu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return "unixsock-stream/" + filepath.Join(dir, "z.sock")
}

// TestUnixClientToPeer sends a Put from a client to a peer listening on a
// Unix socket.
func TestUnixClientToPeer(t *testing.T) {
	endpoint := unixEndpoint(t)
	client, peer := openClientPeer(t, endpoint, Config{}, Config{})
	checkRemoteLocator(t, client, endpoint)
	checkPuts(t, client, peer, []byte("over-unix"))
}

// TestScoutedDialSkipsUnixLocator: a HELLO may come from another host, so
// its Unix socket locator must not be dialed on this one.
func TestScoutedDialSkipsUnixLocator(t *testing.T) {
	endpoint := unixEndpoint(t)
	local := openPeer(t, endpoint, Config{})
	dialer := openPeer(t, "tcp/"+peerListenAddr(t), Config{})

	dialer.orch.DialDiscoveredPeer(scout.Hello{
		WhatAmI:  wire.WhatAmIPeer,
		ZID:      local.ZId().ToWireID(),
		Locators: []string{endpoint},
	})
	if n := countRuntimes(dialer); n != 0 {
		t.Fatalf("HELLO with a Unix locator installed %d runtime(s), want 0", n)
	}
}
