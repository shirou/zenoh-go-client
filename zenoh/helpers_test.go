package zenoh

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"testing"
	"time"
)

// receive returns the next value from ch, failing the test if none
// arrives in time. what names the value in the failure message.
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatalf("no %s within 3s", what)
		panic("unreachable")
	}
}

// expectRepliesClosed checks that replies is closed without yielding
// another reply.
func expectRepliesClosed(t *testing.T, replies <-chan Reply) {
	t.Helper()
	select {
	case r, ok := <-replies:
		if ok {
			t.Errorf("got reply %+v, want the channel closed", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("replies channel not closed within 3s")
	}
}

func mustKeyExpr(t testing.TB, s string) KeyExpr {
	t.Helper()
	ke, err := NewKeyExpr(s)
	if err != nil {
		t.Fatal(err)
	}
	return ke
}

// collect reads replies until the channel closes and returns the payloads
// of the data replies in the order they came.
func collect(t *testing.T, replies <-chan Reply) []string {
	t.Helper()
	var out []string
	deadline := time.After(3 * time.Second)
	for {
		select {
		case r, ok := <-replies:
			if !ok {
				return out
			}
			if s, ok := r.Sample(); ok {
				out = append(out, s.Payload().String())
			}
		case <-deadline:
			t.Fatalf("the Get did not finish; got %q so far", out)
		}
	}
}

// subscribe declares a subscriber that lasts until the test ends and
// returns the channel its samples arrive on.
func subscribe(t *testing.T, s *Session, key string) <-chan Sample {
	t.Helper()
	sub, err := s.DeclareSubscriber(mustKeyExpr(t, key), NewFifoChannel[Sample](16))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Drop)
	return sub.Handler().(<-chan Sample)
}

// noScouting keeps routers and peers elsewhere on the network out of a
// peer-mode test.
var noScouting = ScoutingConfig{MulticastMode: MulticastOff, Gossip: GossipConfig{Disabled: true}}

// openPeer opens a peer-mode session that listens on endpoint and does
// not scout. cfg holds its other settings.
func openPeer(t testing.TB, endpoint string, cfg Config) *Session {
	t.Helper()
	cfg.Mode = ModePeer
	cfg.ListenEndpoints = []string{endpoint}
	cfg.Scouting = noScouting
	return mustOpen(t, cfg)
}

// mustOpen opens a session that is closed when the test ends.
func mustOpen(t testing.TB, cfg Config) *Session {
	t.Helper()
	s, err := tryOpen(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func tryOpen(cfg Config) (*Session, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return Open(ctx, cfg)
}

// openClientPeer opens a peer listening on endpoint and a client connected
// to it. The configs hold their other settings.
func openClientPeer(t testing.TB, endpoint string, clientCfg, peerCfg Config) (client, peer *Session) {
	t.Helper()
	peer = openPeer(t, endpoint, peerCfg)
	clientCfg.Endpoints = []string{endpoint}
	client = mustOpen(t, clientCfg)
	// The peer registers the link just after the client's Open returns,
	// and has nobody to send to before that.
	waitRuntimes(t, peer, 1)
	return client, peer
}

// waitRuntimes waits until s has n links.
func waitRuntimes(t testing.TB, s *Session, n int) {
	t.Helper()
	if err := waitForCondition(2*time.Second, func() bool { return countRuntimes(s) == n }); err != nil {
		t.Fatalf("session has %d links, want %d", countRuntimes(s), n)
	}
}

// checkPuts sends each payload from one session and checks that a
// subscriber on the other receives it unchanged.
func checkPuts(t *testing.T, from, to *Session, payloads ...[]byte) {
	t.Helper()
	got := make(chan []byte, len(payloads))
	subKE, err := NewKeyExpr("demo/delivery/**")
	if err != nil {
		t.Fatal(err)
	}
	sub, err := to.DeclareSubscriber(subKE, Closure[Sample]{
		Call: func(s Sample) { got <- s.Payload().Bytes() },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()
	putKE, err := NewKeyExpr("demo/delivery/topic")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range payloads {
		if err := from.Put(putKE, NewZBytes(want), nil); err != nil {
			t.Fatalf("Put: %v", err)
		}
		if v := receive(t, got, "sample"); !bytes.Equal(v, want) {
			t.Errorf("received %d bytes that differ from the %d sent", len(v), len(want))
		}
	}
}

// checkRemoteLocator checks which endpoint the client says it dialed.
func checkRemoteLocator(t *testing.T, client *Session, want string) {
	t.Helper()
	if info := client.LinkInfo(); info == nil || info.RemoteLocator != want {
		t.Errorf("client LinkInfo = %+v, want remote locator %s", info, want)
	}
}

// peerListenAddr binds a tcp/127.0.0.1:0 socket, reads the resolved port
// out of it, and closes the socket so the test peer can re-bind it. Used
// to discover a free port before bringing up two co-operating peer
// sessions.
func peerListenAddr(t testing.TB) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func countRuntimes(s *Session) int {
	return len(s.inner.SnapshotRuntimes())
}

func hasPeerZID(s *Session, peer Id) bool {
	wireID := peer.toWireID()
	for _, rt := range s.inner.SnapshotRuntimes() {
		if got := rt.PeerZIDBytes(); fmt.Sprintf("%x", got) == fmt.Sprintf("%x", wireID.Bytes) {
			return true
		}
	}
	return false
}

func waitForCondition(timeout time.Duration, cond func() bool) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	if cond() {
		return nil
	}
	return fmt.Errorf("condition not met within %s", timeout)
}
