//go:build interop

package interop

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// peerInteropPort is the host port the Go peer binds for these tests.
// The Go peer must listen on 0.0.0.0 so the Python container can reach
// it via host.docker.internal (which on Linux resolves to the docker
// bridge interface on the host, not loopback). Local sanity checks use
// 127.0.0.1 since that always resolves to the same listener.
const peerInteropPort = "7461"
const peerInteropBindAddr = "0.0.0.0:" + peerInteropPort
const peerInteropLocalDialAddr = "127.0.0.1:" + peerInteropPort

// peerInteropEnabled gates the test on the harness flag the Makefile
// sets when the matching compose override is loaded. Without it the Go
// listener is unreachable from the Python container and the test would
// hang waiting for the peer to connect back.
func peerInteropEnabled() bool {
	v := os.Getenv("ZENOH_PEER_INTEROP")
	return v != "" && v != "0"
}

// TestGoPeerPySubscribe runs the Go session in peer mode, listening on
// peerInteropAddr, while the Python peer dials it and subscribes. After
// declaration converges, the Go peer publishes; the Python peer reports
// each sample on stdout. No router is involved.
func TestGoPeerPySubscribe(t *testing.T) {
	if !peerInteropEnabled() {
		t.Skip("peer interop disabled (set ZENOH_PEER_INTEROP=1 with the matching compose override)")
	}

	const (
		key   = "interop/peer/g2p"
		count = 3
	)

	// Bring the Go peer up first so the python script's connect succeeds.
	cfg := zenoh.Config{
		Mode:            zenoh.ModePeer,
		ListenEndpoints: []string{"tcp/" + peerInteropBindAddr},
		Scouting:        zenoh.ScoutingConfig{MulticastMode: zenoh.MulticastOff},
	}
	session, err := zenohtest.Open(cfg)
	if err != nil {
		t.Fatalf("zenoh.Open(peer): %v", err)
	}
	defer session.Close()

	zenohtest.AwaitReachable(t, peerInteropLocalDialAddr, 2*time.Second)

	// A zenoh-rust peer announces its subscriber once, and only publishers
	// that exist by then see it in their matching status.
	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}
	pub, err := session.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatalf("DeclarePublisher: %v", err)
	}
	defer pub.Drop()

	sub := startPython(t, "python_peer_sub.py", "--key", key, "--count", fmt.Sprint(count))
	defer sub.close(t)
	sub.waitFor(t, readyMarker, readyTimeout)

	zenohtest.Await(t, "the Python peer to connect", 3*time.Second, func() bool {
		return len(session.PeersZId()) >= 1
	})

	awaitMatching(t, pub)

	for i := range count {
		if err := pub.Put(zenoh.NewZBytesFromString(fmt.Sprintf("g2p-%d", i)), nil); err != nil {
			t.Fatalf("Put %d: %v", i, err)
		}
	}

	for i := range count {
		line := sub.readLine(t, ioTimeout)
		if line == doneMarker {
			t.Fatalf("done before %d samples (got %d)", count, i)
		}
		_, payload := decodeRecord(t, line)
		want := fmt.Sprintf("g2p-%d", i)
		if string(payload) != want {
			t.Errorf("payload[%d] = %q, want %q", i, payload, want)
		}
	}
	sub.waitFor(t, doneMarker, ioTimeout)
}

// TestPeerLiveliness checks both directions between a Go peer that declares
// its token before anyone is connected and a Python peer that later exits
// without undeclaring its own.
func TestPeerLiveliness(t *testing.T) {
	if !peerInteropEnabled() {
		t.Skip("peer interop disabled (set ZENOH_PEER_INTEROP=1 with the matching compose override)")
	}
	const goToken, pyToken = "interop/peer/alive/go", "interop/peer/alive/py"
	session, err := zenohtest.Open(zenoh.Config{
		Mode:            zenoh.ModePeer,
		ListenEndpoints: []string{"tcp/" + peerInteropBindAddr},
		Scouting:        zenoh.ScoutingConfig{MulticastMode: zenoh.MulticastOff},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	ke, err := zenoh.NewKeyExpr(goToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.Liveliness().DeclareToken(ke, nil); err != nil {
		t.Fatal(err)
	}
	if ke, err = zenoh.NewKeyExpr(pyToken); err != nil {
		t.Fatal(err)
	}
	changes := make(chan zenoh.SampleKind, 4)
	if _, err := session.Liveliness().DeclareSubscriber(ke, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) { changes <- s.Kind() },
	}, nil); err != nil {
		t.Fatal(err)
	}
	expect := func(want zenoh.SampleKind) {
		t.Helper()
		select {
		case got := <-changes:
			if got != want {
				t.Errorf("token change = %v, want %v", got, want)
			}
		case <-time.After(ioTimeout):
			t.Fatalf("no %v for the Python token", want)
		}
	}

	py := startPython(t, "python_peer_liveliness.py", "--key", goToken, "--token", pyToken)
	defer py.close(t)
	var token struct{ Key string }
	if err := json.Unmarshal([]byte(py.readLine(t, readyTimeout)), &token); err != nil || token.Key != goToken {
		t.Errorf("Python found token %q (%v), want %q", token.Key, err, goToken)
	}
	var took struct{ Seconds float64 }
	if err := json.Unmarshal([]byte(py.readLine(t, readyTimeout)), &took); err != nil || took.Seconds > 5 {
		t.Errorf("Python's liveliness get took %v s (%v); it waited for its timeout", took.Seconds, err)
	}
	py.waitFor(t, readyMarker, ioTimeout)
	expect(zenoh.SampleKindPut)
	py.signalGo(t)
	expect(zenoh.SampleKindDelete)
}
