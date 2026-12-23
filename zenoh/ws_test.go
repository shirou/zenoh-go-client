package zenoh

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/testutil"
)

// TestWSClientToPeer sends Puts from a client to a peer listening on
// WebSocket: a small one, and one large enough to be fragmented.
func TestWSClientToPeer(t *testing.T) {
	endpoint := "ws/" + peerListenAddr(t)
	client, peer := openClientPeer(t, endpoint, Config{}, Config{})
	checkRemoteLocator(t, client, endpoint)
	checkPuts(t, client, peer, []byte("over-ws"), bytes.Repeat([]byte{0xab}, 200_000))
}

// TestWSSClientToPeer is TestWSClientToPeer with the client connecting
// through a TLS-terminating proxy, configured by Config.TLS, and with Puts
// in both directions.
func TestWSSClientToPeer(t *testing.T) {
	dir, certs := writeTestCerts(t, "127.0.0.1")
	backend := peerListenAddr(t)
	peer := openPeer(t, "ws/"+backend, Config{})
	endpoint := "wss/" + testutil.StartTLSProxy(t, backend, certs, false)
	client := mustOpen(t, Config{
		Endpoints: []string{endpoint},
		TLS:       TLSConfig{RootCACertificate: filepath.Join(dir, testutil.TLSCAFile)},
	})
	waitRuntimes(t, peer, 1)
	checkRemoteLocator(t, client, endpoint)
	checkPuts(t, client, peer, []byte("over-wss"), bytes.Repeat([]byte{0xab}, 200_000))
	checkPuts(t, peer, client, []byte("back-over-wss"))
}
