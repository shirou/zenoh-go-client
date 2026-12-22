package zenoh

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/scout"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// openMutualPeers opens two peers that listen and dial each other, and
// waits until each has exactly one link: mutual dial races can briefly
// install both directions.
func openMutualPeers(t *testing.T) (a, b *Session) {
	t.Helper()
	epA, epB := "tcp/"+peerListenAddr(t), "tcp/"+peerListenAddr(t)
	config := func(zid, listen, dial string) Config {
		return Config{
			Mode:            ModePeer,
			ZID:             zid,
			ListenEndpoints: []string{listen},
			Endpoints:       []string{dial},
			Scouting:        noScouting,
		}
	}
	var (
		errA, errB error
		wg         sync.WaitGroup
	)
	wg.Go(func() { a, errA = tryOpen(config("0a0a0a0a0a0a0a0a", epA, epB)) })
	wg.Go(func() { b, errB = tryOpen(config("0b0b0b0b0b0b0b0b", epB, epA)) })
	wg.Wait()
	t.Cleanup(func() {
		for _, s := range []*Session{a, b} {
			if s != nil {
				_ = s.Close()
			}
		}
	})
	if errA != nil || errB != nil {
		t.Fatalf("Open: A=%v B=%v", errA, errB)
	}
	waitRuntimes(t, a, 1)
	waitRuntimes(t, b, 1)
	return a, b
}

// TestPeerModeMutualConnect: two peers dialling each other settle on one
// link, as the duplicate-connection tiebreak rule demands, and each
// reports the other as its only peer.
func TestPeerModeMutualConnect(t *testing.T) {
	a, b := openMutualPeers(t)
	for _, tc := range []struct{ s, other *Session }{{a, b}, {b, a}} {
		if got := tc.s.PeersZId(); len(got) != 1 || !got[0].Equal(tc.other.ZId()) {
			t.Errorf("%v: PeersZId = %v, want [%v]", tc.s.ZId(), got, tc.other.ZId())
		}
		if got := tc.s.RoutersZId(); len(got) != 0 {
			t.Errorf("%v: RoutersZId = %v, want empty", tc.s.ZId(), got)
		}
	}
}

// TestPeerModeListenOnly verifies that a peer-mode session with only
// ListenEndpoints (no Endpoints, no scouting) opens without error and
// remains usable until Close.
func TestPeerModeListenOnly(t *testing.T) {
	addr := peerListenAddr(t)
	cfg := Config{
		Mode:            ModePeer,
		ListenEndpoints: []string{"tcp/" + addr},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// TestPeerModeRejectsRouterMode ensures the parser-accepted "router"
// mode still surfaces as a runtime error since the routing logic isn't
// implemented yet.
func TestPeerModeRejectsRouterMode(t *testing.T) {
	cfg := Config{Mode: ModeRouter}
	_, err := Open(context.Background(), cfg)
	if err == nil {
		t.Fatal("expected router-mode error")
	}
}

// TestPeerModeRequiresAtLeastOneEndpoint asserts the friendly error when
// peer mode is requested with no listen / connect / scouting endpoints.
func TestPeerModeRequiresAtLeastOneEndpoint(t *testing.T) {
	cfg := Config{Mode: ModePeer}
	_, err := Open(context.Background(), cfg)
	if err == nil {
		t.Fatal("expected error from empty peer config")
	}
}

// TestPeerModeCloseLeaks asserts that a peer-mode session's Close
// cascade (listeners + dial loops + scouting + per-runtime watchers)
// joins every goroutine it spawns. Local goleak scope avoids the rest
// of the zenoh package's pre-existing test goroutines (handler fixtures
// etc.) interfering with the assertion.
func TestPeerModeCloseLeaks(t *testing.T) {
	defer goleak.VerifyNone(t,
		// FifoChannel-based handlers retain a closer goroutine across
		// other tests in this package; ignore those.
		goleak.IgnoreTopFunction("github.com/shirou/zenoh-go-client/zenoh.Closure[...].Attach.func1"),
	)
	sA, sB := openMutualPeers(t)
	if err := sA.Close(); err != nil {
		t.Errorf("Close(A): %v", err)
	}
	if err := sB.Close(); err != nil {
		t.Errorf("Close(B): %v", err)
	}
}

// TestPeerModeMulticastPubSub: two ModePeer sessions configured ONLY
// with a multicast UDP endpoint exchange a Put / Subscriber sample
// without any unicast peer link or zenohd. End-to-end through the
// public API.
func TestPeerModeMulticastPubSub(t *testing.T) {
	defer goleak.VerifyNone(t)

	port := 27000 + int(time.Now().UnixNano()%200)
	group := fmt.Sprintf("udp/224.0.0.245:%d", port)

	cfgA := Config{
		Mode:      ModePeer,
		ZID:       "0c0c0c0c0c0c0c0c",
		Endpoints: []string{group},
	}
	cfgB := Config{
		Mode:      ModePeer,
		ZID:       "0d0d0d0d0d0d0d0d",
		Endpoints: []string{group},
	}

	// goleak runs before cleanup, so close the sessions by defer.
	sA, err := tryOpen(cfgA)
	if err != nil {
		t.Fatalf("Open(A): %v", err)
	}
	defer sA.Close()
	sB, err := tryOpen(cfgB)
	if err != nil {
		t.Fatalf("Open(B): %v", err)
	}
	defer sB.Close()

	// Wait for the JOIN handshake to converge so each session has the
	// other in its multicast peer table. If the host doesn't allow
	// multicast (WSL2, locked-down CI) skip rather than fail.
	if err := waitForCondition(3*time.Second, func() bool {
		return len(sA.MulticastPeers()) >= 1 && len(sB.MulticastPeers()) >= 1
	}); err != nil {
		t.Skip("multicast peer discovery did not converge — likely IGMP unavailable in this sandbox")
	}

	events, err := sA.DeclareTransportEventsListener(NewFifoChannel[TransportEvent](4), &TransportEventsListenerOptions{History: true})
	if err != nil {
		t.Fatal(err)
	}
	defer events.Drop()
	if e := receive(t, events.Handler(), "event for B"); e.Kind() != SampleKindPut || !e.Transport().IsMulticast() || !e.Transport().ZId().Equal(sB.ZId()) {
		t.Errorf("event = %+v, want the multicast peer B", e)
	}
	if n := len(sA.Links(nil)); n != 0 {
		t.Errorf("%d unicast links, want none", n)
	}

	// B subscribes; A publishes; we expect exactly one delivery on B.
	type seen struct {
		key string
		val string
	}
	ch := make(chan seen, 4)
	subKE, err := NewKeyExpr("demo/multi/**")
	if err != nil {
		t.Fatal(err)
	}
	sub, err := sB.DeclareSubscriber(subKE, Closure[Sample]{
		Call: func(s Sample) {
			ch <- seen{key: s.KeyExpr().String(), val: string(s.Payload().Bytes())}
		},
	})
	if err != nil {
		t.Fatalf("DeclareSubscriber: %v", err)
	}
	defer sub.Drop()

	// Give the D_SUBSCRIBER that B broadcasts a moment to settle. Put
	// delivery does not depend on it: a multicast Put floods the group.
	time.Sleep(150 * time.Millisecond)

	putKE, err := NewKeyExpr("demo/multi/topic")
	if err != nil {
		t.Fatal(err)
	}
	if err := sA.Put(putKE, NewZBytesFromString("hi-multicast"), nil); err != nil {
		t.Fatalf("Put: %v", err)
	}

	select {
	case got := <-ch:
		if got.key != "demo/multi/topic" {
			t.Errorf("key = %q, want demo/multi/topic", got.key)
		}
		if got.val != "hi-multicast" {
			t.Errorf("val = %q, want hi-multicast", got.val)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("subscriber on B did not receive A's Put")
	}
}

func TestScoutedDialRejectsZIDMismatch(t *testing.T) {
	epB := "tcp/" + peerListenAddr(t)
	sB := openPeer(t, epB, Config{ZID: "0b0b0b0b0b0b0b0b"})
	sA := openPeer(t, "tcp/"+peerListenAddr(t), Config{ZID: "0a0a0a0a0a0a0a0a"})

	stale := scout.Hello{
		WhatAmI:  wire.WhatAmIPeer,
		ZID:      wire.ZenohID{Bytes: []byte{0x0e, 0x0e}},
		Locators: []string{epB},
	}
	sA.orch.DialDiscoveredPeer(stale)
	if n := countRuntimes(sA); n != 0 {
		t.Fatalf("stale HELLO installed %d runtime(s), want 0", n)
	}

	fresh := stale
	fresh.ZID = sB.ZId().ToWireID()
	sA.orch.DialDiscoveredPeer(fresh)
	if !hasPeerZID(sA, sB.ZId()) {
		t.Fatalf("HELLO with the listener's ZID did not connect")
	}
}

// TestPeerModeCloseWithSilentInboundClient covers a client that connects
// to a peer's listener and never sends INIT SYN. Close must abort the
// pending responder handshake rather than wait out the accept timeout.
func TestPeerModeCloseWithSilentInboundClient(t *testing.T) {
	addr := peerListenAddr(t)
	s := openPeer(t, "tcp/"+addr, Config{})
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial listener: %v", err)
	}
	defer conn.Close()
	// Complete INIT so the responder is known to be inside the handshake,
	// then withhold OPEN SYN.
	initSyn := &wire.Init{
		Version:     wire.ProtoVersion,
		ZID:         wire.ZenohID{Bytes: []byte{0x5e, 0x5e, 0x5e, 0x5e}},
		WhatAmI:     wire.WhatAmIClient,
		HasSizeInfo: true,
		Resolution:  wire.DefaultResolution,
		BatchSize:   codec.MaxBatchSize,
	}
	w := codec.NewWriter(64)
	if err := initSyn.EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	if err := codec.EncodeStreamBatch(conn, w.Bytes()); err != nil {
		t.Fatalf("send INIT SYN: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := codec.ReadStreamBatch(conn, make([]byte, codec.MaxBatchSize)); err != nil {
		t.Fatalf("read INIT ACK: %v", err)
	}

	closed := make(chan struct{})
	start := time.Now()
	go func() {
		_ = s.Close()
		close(closed)
	}()
	select {
	case <-closed:
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("Close took %v with a silent inbound client", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close blocked on a silent inbound client")
	}
}
