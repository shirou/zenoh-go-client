package zenoh

import (
	"bytes"
	"testing"
)

// TestCompressionClientToPeer sends a payload larger than one batch, so
// it travels as compressed FRAGMENTs, and a small one in a FRAME. It also
// checks that a session falls back to plain batches when only one side
// enables compression.
func TestCompressionClientToPeer(t *testing.T) {
	for _, tc := range []struct {
		name         string
		peer, client bool
	}{
		{"both enabled", true, true},
		{"client only", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, peer := openClientPeer(t, "tcp/"+peerListenAddr(t),
				Config{Compression: tc.client}, Config{Compression: tc.peer})
			if info := client.LinkInfo(); info == nil || info.CompressionEnabled != (tc.peer && tc.client) {
				t.Fatalf("client LinkInfo = %+v, want CompressionEnabled = %v", info, tc.peer && tc.client)
			}
			checkPuts(t, client, peer,
				[]byte("small"),
				bytes.Repeat([]byte(`{"temp":21.5,"unit":"C"},`), 10_000)) // ~250 KB
		})
	}
}
