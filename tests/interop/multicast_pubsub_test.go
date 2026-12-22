//go:build interop_multicast

package interop

import (
	"fmt"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// Run with: `make interop-multicast-up && go test -tags interop_multicast ./tests/interop/...`
// Linux only: peer-multicast requires the multicast group to actually
// route between sockets, which docker bridge networking does not support.

const mcGroup = "udp/224.0.0.224:7446"

// openMulticastPeer opens a peer session on the multicast group.
func openMulticastPeer(t *testing.T) *zenoh.Session {
	t.Helper()
	session, err := zenohtest.Open(zenoh.Config{
		Mode:      zenoh.ModePeer,
		Endpoints: []string{mcGroup},
		// Disable SCOUT so it doesn't share the multicast group with
		// our peer transport. Rust's multicast transport at the same
		// group port treats every datagram as a transport message
		// (INIT/JOIN/FRAME); a SCOUT datagram (header 0x01) trips
		// rust's INIT decoder, fails, and closes the multicast
		// transport entirely. JOIN-driven discovery is sufficient for
		// peer-multicast pub/sub interop.
		Scouting: zenoh.ScoutingConfig{MulticastMode: zenoh.MulticastOff},
	})
	if err != nil {
		t.Fatalf("zenoh.Open(peer-multicast): %v", err)
	}
	return session
}

// awaitMulticastPeer waits for the Python peer to appear in the peer table
// of session.
func awaitMulticastPeer(t *testing.T, session *zenoh.Session) {
	t.Helper()
	zenohtest.Await(t, "the Python multicast peer to JOIN", 5*time.Second, func() bool {
		return len(session.MulticastPeers()) >= 1
	})
}

// TestMulticastPubPythonSubGo: a Python peer publishes on the
// multicast group; the Go peer subscribes and counts deliveries.
// Verifies our inbound dispatch is wire-compatible with rust output.
//
// The other direction is not covered: zenoh-python decodes the PUSH of the
// Go peer, but does not hand it to its subscriber's callback.
func TestMulticastPubPythonSubGo(t *testing.T) {
	requireMulticastZenohd(t)

	const (
		key   = "interop/mcast/p2g"
		count = 3
	)

	session := openMulticastPeer(t)
	defer session.Close()

	keGo, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}
	type recv struct {
		key string
		val string
	}
	ch := make(chan recv, count*2)
	subGo, err := session.DeclareSubscriber(keGo, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) {
			ch <- recv{key: s.KeyExpr().String(), val: string(s.Payload().Bytes())}
		},
	})
	if err != nil {
		t.Fatalf("DeclareSubscriber: %v", err)
	}
	defer subGo.Drop()

	pub := startPythonIn(t, multicastComposeFile, "python_multicast_peer_pub.py",
		"--key", key, "--count", fmt.Sprint(count))
	defer pub.close(t)
	pub.waitFor(t, readyMarker, readyTimeout)

	// Wait for JOIN to propagate; the Python peer's view of our
	// D_SUBSCRIBER drives whether it actually publishes through.
	awaitMulticastPeer(t, session)
	time.Sleep(300 * time.Millisecond)

	pub.signalGo(t)

	got := 0
	deadline := time.After(ioTimeout)
	for got < count {
		select {
		case r := <-ch:
			if r.key != key {
				t.Errorf("sample key = %q, want %q", r.key, key)
			}
			want := fmt.Sprintf("mpeer-%d", got)
			if r.val != want {
				t.Errorf("sample[%d] = %q, want %q", got, r.val, want)
			}
			got++
		case <-deadline:
			t.Fatalf("only %d/%d samples received from Python publisher", got, count)
		}
	}
	pub.waitFor(t, doneMarker, ioTimeout)
}
