package zenoh

import (
	"bytes"
	"context"
	"testing"
	"time"
)

// TestWSClientToPeer sends Puts from a client to a peer listening on
// WebSocket: a small one, and one large enough to be fragmented.
func TestWSClientToPeer(t *testing.T) {
	endpoint := "ws/" + peerListenAddr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	peer, err := Open(ctx, Config{
		Mode:            ModePeer,
		ListenEndpoints: []string{endpoint},
		Scouting:        ScoutingConfig{MulticastMode: MulticastOff},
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
	if err := waitForCondition(2*time.Second, func() bool { return countRuntimes(peer) == 1 }); err != nil {
		t.Fatalf("peer never registered the client link: %v", err)
	}

	got := make(chan []byte, 2)
	ke, err := NewKeyExpr("demo/ws")
	if err != nil {
		t.Fatal(err)
	}
	sub, err := peer.DeclareSubscriber(ke, Closure[Sample]{
		Call: func(s Sample) { got <- s.Payload().Bytes() },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()

	if info := client.LinkInfo(); info == nil || info.RemoteLocator != endpoint {
		t.Errorf("client LinkInfo = %+v, want remote locator %s", info, endpoint)
	}
	for _, payload := range [][]byte{[]byte("over-ws"), bytes.Repeat([]byte{0xab}, 200_000)} {
		if err := client.Put(ke, NewZBytes(payload), nil); err != nil {
			t.Fatalf("Put: %v", err)
		}
		select {
		case v := <-got:
			if !bytes.Equal(v, payload) {
				t.Errorf("received %d bytes, want the %d-byte payload", len(v), len(payload))
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("subscriber did not receive the %d-byte Put sent over WebSocket", len(payload))
		}
	}
}
