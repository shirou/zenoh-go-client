package zenoh

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/testutil"
)

// udpEndpoint returns a udp/ locator on a loopback port that was free a
// moment ago.
func udpEndpoint(t *testing.T) string {
	t.Helper()
	c, err := net.ListenPacket("udp", testutil.UDPLoopback()+":0")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return "udp/" + c.LocalAddr().String()
}

// TestUDPClientToPeer exchanges Puts over UDP, among them one that has to be
// fragmented, with and without compression.
func TestUDPClientToPeer(t *testing.T) {
	for _, compression := range []bool{false, true} {
		endpoint := udpEndpoint(t)
		cfg := Config{Compression: compression}
		client, peer := openClientPeer(t, endpoint, cfg, cfg)
		checkRemoteLocator(t, client, endpoint)
		checkPuts(t, client, peer, []byte("over-udp"), bytes.Repeat([]byte{0xab}, 200_000))
		checkPuts(t, peer, client, []byte("back-over-udp"))
	}
}

// TestUDPCloseIsNoticed: UDP has no connection to end, but either side that
// closes tells the other, which does not wait for the lease.
func TestUDPCloseIsNoticed(t *testing.T) {
	endpoint := udpEndpoint(t)
	client, peer := openClientPeer(t, endpoint, Config{}, Config{})
	_ = client.Close()
	waitRuntimes(t, peer, 0)

	client = mustOpen(t, Config{Endpoints: []string{endpoint}, ReconnectInitial: 20 * time.Millisecond})
	waitRuntimes(t, peer, 1)
	_ = peer.Close()
	waitRuntimes(t, client, 0)
	peer = openPeer(t, endpoint, Config{})
	waitRuntimes(t, peer, 1)
}

// TestUDPMutualDial: of the two links that peers dial to each other, one
// stays.
func TestUDPMutualDial(t *testing.T) {
	epA, epB := udpEndpoint(t), udpEndpoint(t)
	a := openPeer(t, epA, Config{Endpoints: []string{epB}, ReconnectInitial: 20 * time.Millisecond})
	b := openPeer(t, epB, Config{Endpoints: []string{epA}, ReconnectInitial: 20 * time.Millisecond})
	waitRuntimes(t, a, 1)
	waitRuntimes(t, b, 1)
	time.Sleep(300 * time.Millisecond)
	checkPuts(t, a, b, []byte("a to b"))
	checkPuts(t, b, a, []byte("b to a"))
}

// TestUDPClientTriesNextEndpoint: that nothing answers on a UDP endpoint
// shows only in the handshake, after which the next endpoint gets its turn.
func TestUDPClientTriesNextEndpoint(t *testing.T) {
	silent, err := net.ListenPacket("udp", testutil.UDPLoopback()+":0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	endpoint := "tcp/" + peerListenAddr(t)
	openPeer(t, endpoint, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	s, err := Open(ctx, Config{Endpoints: []string{"udp/" + silent.LocalAddr().String(), endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	checkRemoteLocator(t, s, endpoint)
}
