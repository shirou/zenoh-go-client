package zenoh

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"testing"
	"time"
)

// TestStatsClientToPeer: a Put is counted on its priority on both sides,
// and with compression the wire bytes come out smaller than the messages,
// which shows they are counted after compression.
func TestStatsClientToPeer(t *testing.T) {
	addr := peerListenAddr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	peer, err := Open(ctx, Config{
		Mode:            ModePeer,
		ListenEndpoints: []string{"tcp/" + addr},
		Scouting:        ScoutingConfig{MulticastMode: MulticastOff},
		Compression:     true,
	})
	if err != nil {
		t.Fatalf("Open(peer): %v", err)
	}
	defer peer.Close()
	client, err := Open(ctx, Config{Endpoints: []string{"tcp/" + addr}, Compression: true})
	if err != nil {
		t.Fatalf("Open(client): %v", err)
	}
	defer client.Close()
	if err := waitForCondition(2*time.Second, func() bool { return countRuntimes(peer) == 1 }); err != nil {
		t.Fatalf("peer never registered the client link: %v", err)
	}

	got := make(chan struct{}, 1)
	ke, err := NewKeyExpr("demo/stats")
	if err != nil {
		t.Fatal(err)
	}
	sub, err := peer.DeclareSubscriber(ke, Closure[Sample]{Call: func(Sample) { got <- struct{}{} }})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()

	put := func(payload []byte) {
		t.Helper()
		opts := &PutOptions{Priority: PriorityRealTime, HasPriority: true}
		if err := client.Put(ke, NewZBytes(payload), opts); err != nil {
			t.Fatalf("Put: %v", err)
		}
		select {
		case <-got:
		case <-time.After(3 * time.Second):
			t.Fatal("subscriber did not receive the Put")
		}
	}

	payload := bytes.Repeat([]byte(`{"temp":21.5}`), 2_000)
	put(payload)
	if wire := client.Stats().TxBytes; wire == 0 || wire >= uint64(len(payload)) {
		t.Errorf("client TxBytes = %d, want compressed bytes below the %d-byte payload", wire, len(payload))
	}

	// Random bytes do not compress, so this one exceeds a batch and
	// travels as FRAGMENTs; it still counts as one message each side.
	big := make([]byte, 100_000)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	put(big)

	// Each side counts a message just after handing it on, so the
	// subscriber can see it first: wait for both counters.
	_ = waitForCondition(2*time.Second, func() bool {
		return client.Stats().Priorities[PriorityRealTime].TxMessages >= 2 &&
			peer.Stats().Priorities[PriorityRealTime].RxMessages >= 2
	})
	sent := client.Stats().Priorities[PriorityRealTime]
	if sent.TxMessages != 2 || sent.TxBytes < uint64(len(payload)+len(big)) {
		t.Errorf("client RealTime = %+v, want 2 messages carrying %d payload bytes", sent, len(payload)+len(big))
	}
	recv := peer.Stats().Priorities[PriorityRealTime]
	if recv.RxMessages != 2 || recv.RxBytes != sent.TxBytes {
		t.Errorf("peer RealTime = %+v, want the client's 2 messages of %d bytes", recv, sent.TxBytes)
	}
}

// TestStatsJSONNames pins the field names the README's expvar example
// publishes, which dashboards key on.
func TestStatsJSONNames(t *testing.T) {
	out, err := json.Marshal(Stats{})
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Top        map[string]json.RawMessage
		Priorities []map[string]json.RawMessage `json:"priorities"`
	}
	if err := json.Unmarshal(out, &decoded.Top); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"tx_bytes", "tx_batches", "rx_bytes", "rx_batches", "tx_dropped", "priorities"} {
		if _, ok := decoded.Top[k]; !ok {
			t.Errorf("missing %q in %s", k, out)
		}
	}
	if len(decoded.Priorities) != 8 {
		t.Fatalf("priorities has %d entries, want 8", len(decoded.Priorities))
	}
	for _, k := range []string{"tx_messages", "tx_bytes", "rx_messages", "rx_bytes"} {
		if _, ok := decoded.Priorities[0][k]; !ok {
			t.Errorf("missing %q in priorities[0]", k)
		}
	}
}
