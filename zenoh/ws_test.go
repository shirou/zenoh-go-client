package zenoh

import (
	"bytes"
	"testing"
)

// TestWSClientToPeer sends Puts from a client to a peer listening on
// WebSocket: a small one, and one large enough to be fragmented.
func TestWSClientToPeer(t *testing.T) {
	endpoint := "ws/" + peerListenAddr(t)
	client, peer := openClientPeer(t, endpoint, Config{}, Config{})
	checkRemoteLocator(t, client, endpoint)
	checkPuts(t, client, peer, []byte("over-ws"), bytes.Repeat([]byte{0xab}, 200_000))
}
