package zenoh

import (
	"bytes"
	"context"
	"testing"
	"time"
)

func TestInsertJSON5Compression(t *testing.T) {
	c, err := NewConfigFromString(`{transport: {unicast: {compression: {enabled: true}}}}`)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Compression {
		t.Error("transport/unicast/compression/enabled was not applied")
	}
	mustInsert(t, &c, "transport/unicast/compression/enabled", `false`)
	if c.Compression {
		t.Error("enabled: false did not turn compression off")
	}
}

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
			addr := peerListenAddr(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			peer, err := Open(ctx, Config{
				Mode:            ModePeer,
				ListenEndpoints: []string{"tcp/" + addr},
				Scouting:        ScoutingConfig{MulticastMode: MulticastOff},
				Compression:     tc.peer,
			})
			if err != nil {
				t.Fatalf("Open(peer): %v", err)
			}
			defer peer.Close()
			client, err := Open(ctx, Config{Endpoints: []string{"tcp/" + addr}, Compression: tc.client})
			if err != nil {
				t.Fatalf("Open(client): %v", err)
			}
			defer client.Close()

			if info := client.LinkInfo(); info == nil || info.CompressionEnabled != (tc.peer && tc.client) {
				t.Fatalf("client LinkInfo = %+v, want CompressionEnabled = %v", info, tc.peer && tc.client)
			}
			if err := waitForCondition(2*time.Second, func() bool { return countRuntimes(peer) == 1 }); err != nil {
				t.Fatalf("peer never registered the client link: %v", err)
			}
			got := make(chan []byte, 2)
			ke, err := NewKeyExpr("demo/compression/**")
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

			putKE, err := NewKeyExpr("demo/compression/topic")
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range [][]byte{
				[]byte("small"),
				bytes.Repeat([]byte(`{"temp":21.5,"unit":"C"},`), 10_000), // ~250 KB
			} {
				if err := client.Put(putKE, NewZBytes(want), nil); err != nil {
					t.Fatalf("Put: %v", err)
				}
				select {
				case v := <-got:
					if !bytes.Equal(v, want) {
						t.Errorf("received %d bytes, want the %d sent", len(v), len(want))
					}
				case <-time.After(3 * time.Second):
					t.Fatalf("subscriber did not receive the %d-byte Put", len(want))
				}
			}
		})
	}
}
