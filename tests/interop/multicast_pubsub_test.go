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

// TestMulticastPubGoSubPython: Go peer publishes on the multicast
// group; a Python peer in the same group subscribes and reports each
// sample.
//
// Skipped pending follow-up: the rust multicast transport (used by
// eclipse-zenoh Python) accepts our JOIN, decodes our FRAME + 3
// PUSHes, and traces "recv Push ... payload: g2p-N" three times at
// zenoh::api::session level — but the user-side subscriber callback
// never fires. The reverse direction (Python publishes, Go receives,
// see TestMulticastPubPythonSubGo below) works, which is the test
// that proves our wire format is rust-readable both ways. The
// not-firing path appears to be inside the Python binding's
// callback-dispatch layer; revisit when zenoh-python ships an updated
// p2p_peer multicast routing path.
func TestMulticastPubGoSubPython(t *testing.T) {
	t.Skip("zenoh-python p2p_peer multicast: Push reaches session callback but not user-side subscriber; follow-up")
	requireMulticastZenohd(t)

	const (
		key   = "interop/mcast/g2p"
		count = 3
	)

	session := openMulticastPeer(t)
	defer session.Close()

	sub := startPythonIn(t, multicastComposeFile, "python_multicast_peer_sub.py",
		"--key", key, "--count", fmt.Sprint(count))
	defer sub.close(t)
	sub.waitFor(t, readyMarker, readyTimeout)

	// Wait for the Python peer to appear in our multicast peer table —
	// JOIN convergence is what triggers our DECLARE re-flood.
	awaitMulticastPeer(t, session)

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}
	pub, err := session.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatalf("DeclarePublisher: %v", err)
	}
	defer pub.Drop()
	// Give D_SUBSCRIBER from Python and D_PUBLISHER-INTEREST from us
	// a moment to propagate through the multicast group.
	time.Sleep(300 * time.Millisecond)

	for i := 0; i < count; i++ {
		if err := pub.Put(zenoh.NewZBytesFromString(fmt.Sprintf("g2p-%d", i)), nil); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}

	for i := 0; i < count; i++ {
		line := sub.readLine(t, ioTimeout)
		if line == doneMarker {
			t.Fatalf("done before %d samples (got %d)", count, i)
		}
		rec, payload := decodeRecord(t, line)
		if rec.Key != key {
			t.Errorf("sample[%d] key = %q, want %q", i, rec.Key, key)
		}
		want := fmt.Sprintf("g2p-%d", i)
		if string(payload) != want {
			t.Errorf("sample[%d] payload = %q, want %q", i, payload, want)
		}
	}
	sub.waitFor(t, doneMarker, ioTimeout)
}

// TestMulticastPubPythonSubGo: a Python peer publishes on the
// multicast group; the Go peer subscribes and counts deliveries.
// Verifies our inbound dispatch is wire-compatible with rust output.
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
