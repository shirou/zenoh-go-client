//go:build !ppc64 && !ppc64le

package zenoh

import (
	"bytes"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/testutil"
)

func serialEndpoints(t *testing.T) (a, b string) {
	t.Helper()
	line := testutil.NewSerialLine(t)
	const settings = "#baudrate=115200"
	return "serial/" + line.A + settings, "serial/" + line.B + settings
}

// TestSerialClientToPeer exchanges Puts over a serial line, among them one
// that has to be fragmented.
func TestSerialClientToPeer(t *testing.T) {
	a, b := serialEndpoints(t)
	peer := openPeer(t, a, Config{})
	client := mustOpen(t, Config{Endpoints: []string{b}})
	checkPuts(t, client, peer, []byte("over-serial"), bytes.Repeat([]byte{0xab, 0}, 20_000))
	checkPuts(t, peer, client, []byte("back-over-serial"))
}

// TestSerialReconnect: either side can go away and come back.
func TestSerialReconnect(t *testing.T) {
	a, b := serialEndpoints(t)
	reconnecting := Config{Endpoints: []string{b}, ReconnectInitial: 20 * time.Millisecond}
	peer := openPeer(t, a, Config{})
	client := mustOpen(t, reconnecting)
	waitRuntimes(t, peer, 1)
	_ = client.Close()
	waitRuntimes(t, peer, 0)

	client = mustOpen(t, reconnecting)
	waitRuntimes(t, peer, 1)
	_ = peer.Close()
	waitRuntimes(t, client, 0)
	peer = openPeer(t, a, Config{})
	waitRuntimes(t, peer, 1)
	waitRuntimes(t, client, 1)
	checkPuts(t, client, peer, []byte("again"))
}
