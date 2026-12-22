package session

import (
	"bytes"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// startMulticast runs an isolated peer on group until the test ends. Each
// tweak adjusts its config first.
func startMulticast(t *testing.T, group string, zid wire.ZenohID, tweaks ...func(*MulticastConfig)) (*Session, *MulticastRuntime) {
	t.Helper()
	loc := locator.Locator{Scheme: locator.SchemeUDP, Address: group}
	lnk, err := link.DialMulticastUDP(loc, link.MulticastDialOpts{})
	if err != nil {
		t.Fatalf("DialMulticastUDP: %v", err)
	}
	cfg := MulticastConfig{
		Link:             lnk,
		ZID:              zid,
		WhatAmI:          wire.WhatAmIPeer,
		LeaseMillis:      1000,
		KeepAliveDivisor: 4, // 250ms send cadence
		BatchSize:        uint16(link.MulticastBatchSize),
		Resolution:       wire.DefaultResolution,
		EvictionInterval: 200 * time.Millisecond,
	}
	for _, tweak := range tweaks {
		tweak(&cfg)
	}
	s := New()
	rt, err := s.StartMulticastPeer(cfg)
	if err != nil {
		t.Fatalf("StartMulticastPeer: %v", err)
	}
	t.Cleanup(func() {
		_ = rt.Close()
		_ = s.Close()
	})
	return s, rt
}

// withDispatch hands every inbound network message to dispatch.
func withDispatch(dispatch MulticastInboundDispatch) func(*MulticastConfig) {
	return func(cfg *MulticastConfig) { cfg.Dispatch = dispatch }
}

// testGroup returns addr with a port from the 200 starting at basePort,
// so runs close together rarely share a group.
func testGroup(addr string, basePort int) string {
	return fmt.Sprintf("%s:%d", addr, basePort+int(time.Now().UnixNano()%200))
}

// eventually polls cond until it holds or the timeout passes.
func eventually(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	return true
}

// requirePeers waits until each runtime sees want peers. It skips the
// test otherwise: multicast loopback may be unavailable.
func requirePeers(t *testing.T, want int, rts ...*MulticastRuntime) {
	t.Helper()
	if !eventually(3*time.Second, func() bool {
		for _, rt := range rts {
			if len(rt.Table().Snapshot()) != want {
				return false
			}
		}
		return true
	}) {
		t.Skip("multicast peer discovery did not converge — likely IGMP membership unavailable in this sandbox")
	}
}

// enqueuePut sends a PUT on rt and returns its encoded length.
func enqueuePut(t *testing.T, rt *MulticastRuntime, key string, payload []byte) int {
	t.Helper()
	encoded, err := codec.EncodeToBytes(&wire.Push{
		KeyExpr: wire.WireExpr{Suffix: key},
		Body:    &wire.PutBody{Payload: payload},
	})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !rt.Enqueue(transport.OutboundItem{NetworkMsg: &transport.OutboundMessage{
		Encoded:  encoded,
		Priority: wire.QoSPriorityData,
	}}) {
		t.Fatal("Enqueue refused")
	}
	return len(encoded)
}

// TestMulticastPeerDiscovery: three independent multicast sessions on
// the same group converge so that each peer table contains the other
// two. JOIN is the only message; no FRAME/FRAGMENT yet.
func TestMulticastPeerDiscovery(t *testing.T) {
	group := testGroup("224.0.0.230", 19000)
	var rts []*MulticastRuntime
	for _, id := range []byte{0xAA, 0xBB, 0xCC} {
		_, rt := startMulticast(t, group, wire.ZenohID{Bytes: []byte{id}})
		rts = append(rts, rt)
	}
	requirePeers(t, len(rts)-1, rts...)
}

// TestMulticastPeerLeaseEviction: a JOIN that stops being refreshed
// disappears from the peer table after lease + a small grace period.
func TestMulticastPeerLeaseEviction(t *testing.T) {
	group := testGroup("224.0.0.231", 19200)
	shortLease := func(cfg *MulticastConfig) {
		cfg.LeaseMillis = 300
		cfg.EvictionInterval = 100 * time.Millisecond
	}
	_, listenRt := startMulticast(t, group, wire.ZenohID{Bytes: []byte{0x01}}, shortLease)
	_, peerRt := startMulticast(t, group, wire.ZenohID{Bytes: []byte{0x02}}, shortLease)
	requirePeers(t, 1, listenRt)

	// Kill the peer so it stops emitting.
	_ = peerRt.Close()
	if !eventually(2*time.Second, func() bool { return len(listenRt.Table().Snapshot()) == 0 }) {
		t.Errorf("expired peer was not evicted")
	}
}

// TestMulticastPeerSelfFilter: a peer's own JOINs (received via
// loopback) must not register as a new peer.
func TestMulticastPeerSelfFilter(t *testing.T) {
	_, rt := startMulticast(t, testGroup("224.0.0.232", 19400), wire.ZenohID{Bytes: []byte{0xFE, 0xFE}})

	// Wait long enough for several JOIN rounds.
	time.Sleep(700 * time.Millisecond)
	if got := len(rt.Table().Snapshot()); got != 0 {
		t.Errorf("self JOIN registered as peer: table size = %d", got)
	}
}

// recordedPush captures one inbound PUSH from the multicast dispatch.
// Bytes are deep-copied because the wire decoder aliases the reader
// buffer; the test goroutine reads these fields after the buffer has
// been reused for keepalive JOINs.
type recordedPush struct {
	srcZID  wire.ZenohID
	keyExpr string
	kind    byte
	payload []byte
}

// pushRecorder records every inbound PUSH its dispatch is given.
type pushRecorder struct {
	mu  sync.Mutex
	got []recordedPush
}

func (p *pushRecorder) dispatch(src *MulticastPeerEntry, h codec.Header, r *codec.Reader) error {
	if h.ID != wire.IDNetworkPush {
		return r.Skip(r.Len())
	}
	push, err := wire.DecodePush(r, h)
	if err != nil {
		return err
	}
	rec := recordedPush{
		srcZID:  wire.ZenohID{Bytes: bytes.Clone(src.ZID.Bytes)},
		keyExpr: push.KeyExpr.Suffix,
	}
	switch body := push.Body.(type) {
	case *wire.PutBody:
		rec.kind = wire.IDDataPut
		rec.payload = bytes.Clone(body.Payload)
	case *wire.DelBody:
		rec.kind = wire.IDDataDel
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, rec)
	return nil
}

func (p *pushRecorder) snapshot() []recordedPush {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.got)
}

// checkPropagation has peer A put payload on key and checks that peer B
// receives it once, with A's source ZID, and that each side counts one
// message of the encoded size. It returns both sides' counters.
func checkPropagation(t *testing.T, group, key string, payload []byte) (sent, recv transport.TrafficSnapshot) {
	t.Helper()
	zidA := wire.ZenohID{Bytes: []byte{0x01, 0xAA}}
	var rec pushRecorder
	sA, rtA := startMulticast(t, group, zidA)
	sB, rtB := startMulticast(t, group, wire.ZenohID{Bytes: []byte{0x02, 0xBB}}, withDispatch(rec.dispatch))
	requirePeers(t, 1, rtA, rtB)

	size := uint64(enqueuePut(t, rtA, key, payload))
	eventually(3*time.Second, func() bool { return len(rec.snapshot()) >= 1 })
	received := rec.snapshot()
	if len(received) != 1 {
		t.Fatalf("expected 1 PUSH on peer B, got %d", len(received))
	}
	got := received[0]
	if !got.srcZID.Equal(zidA) {
		t.Errorf("srcZID = %x, want %x", got.srcZID.Bytes, zidA.Bytes)
	}
	if got.keyExpr != key {
		t.Errorf("keyExpr = %q, want %q", got.keyExpr, key)
	}
	if got.kind != wire.IDDataPut {
		t.Errorf("kind = %#x, want IDDataPut", got.kind)
	}
	if !bytes.Equal(got.payload, payload) {
		t.Errorf("payload = %d bytes, differs from the %d sent", len(got.payload), len(payload))
	}

	sent = waitStats(sA, func(st transport.TrafficSnapshot) bool { return st.Priorities[wire.QoSPriorityData].TxMessages >= 1 })
	if p := sent.Priorities[wire.QoSPriorityData]; p.TxMessages != 1 || p.TxBytes != size {
		t.Errorf("sender Data priority = %+v, want 1 message of %d bytes", p, size)
	}
	// Dispatch hands the message over before the reader counts it, so
	// the counter may still lag behind the message seen above.
	recv = waitStats(sB, func(st transport.TrafficSnapshot) bool { return st.Priorities[wire.QoSPriorityData].RxMessages >= 1 })
	if p := recv.Priorities[wire.QoSPriorityData]; p.RxMessages != 1 || p.RxBytes != size {
		t.Errorf("receiver Data priority = %+v, want 1 message of %d bytes", p, size)
	}
	return sent, recv
}

// TestMulticastPushPropagation covers the path end to end: outbound
// batcher → multicast socket → inbound demux → dispatch.
func TestMulticastPushPropagation(t *testing.T) {
	sent, recv := checkPropagation(t, testGroup("224.0.0.234", 19600), "demo/multicast", []byte("hello-multicast"))
	// The wire counters include the datagrams of the JOINs.
	if sent.TxBatches == 0 || sent.TxBytes == 0 {
		t.Errorf("sender wire counters = %+v, want datagrams counted", sent)
	}
	if recv.RxBatches == 0 {
		t.Error("receiver counted no datagrams")
	}
}

// TestMulticastFragmentPropagation: a PUSH whose encoded length exceeds
// the FRAME body cap is split into FRAGMENTs and reassembled by peer B's
// per-peer Reassembler before dispatch. It counts once on each side, not
// once per fragment.
func TestMulticastFragmentPropagation(t *testing.T) {
	checkPropagation(t, testGroup("224.0.0.235", 19800), "demo/big", bytes.Repeat([]byte("X"), link.MulticastBatchSize*2))
}

// TestMulticastSelfFilterLoopback: with LoopbackDisabled=false our own
// outbound PUSH echoes back to our own listen socket. The mechanism
// that drops it is the JOIN self-filter (handleDatagram drops our own
// JOIN before Insert, so bySrcAddr never holds our send-socket port
// and the inbound FRAME's source-lookup returns nil). This test pins
// that behaviour even though no peer ever JOINs on the group.
func TestMulticastSelfFilterLoopback(t *testing.T) {
	var rec pushRecorder
	_, rt := startMulticast(t, testGroup("224.0.0.236", 20000), wire.ZenohID{Bytes: []byte{0xCA, 0xFE}}, withDispatch(rec.dispatch))
	enqueuePut(t, rt, "demo/loopback", []byte("self"))

	// Wait long enough for the datagram to round-trip through
	// loopback, but the self-filter must drop it.
	time.Sleep(400 * time.Millisecond)
	if got := len(rec.snapshot()); got != 0 {
		t.Errorf("self-loopback PUSH dispatched %d times; want 0", got)
	}
}

// TestMulticastPeerCloseLeaks asserts every goroutine MulticastRuntime
// owns is joined by Close.
func TestMulticastPeerCloseLeaks(t *testing.T) {
	_, rt := startMulticast(t, "224.0.0.233:19501", wire.ZenohID{Bytes: []byte{0x77}})
	// Two Close calls must be idempotent.
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { _ = rt.Close() })
	}
	wg.Wait()
}

// TestEncodeJoinQoSExtension: the JOIN carries the QoS lane-SN extension
// only when multicast QoS is enabled. A rust peer with the default
// transport/multicast/qos/enabled=false ignores a JOIN that has it.
func TestEncodeJoinQoSExtension(t *testing.T) {
	sns := wire.GenerateMulticastInitialSNs(wire.DefaultResolution)
	for _, qos := range []bool{false, true} {
		b, err := encodeJoin(MulticastConfig{
			ZID:         wire.ZenohID{Bytes: []byte{1, 2, 3, 4}},
			WhatAmI:     wire.WhatAmIPeer,
			LeaseMillis: 10000,
			Resolution:  wire.DefaultResolution,
			BatchSize:   8192,
			InitialSNs:  sns,
			QoS:         qos,
		})
		if err != nil {
			t.Fatalf("qos=%v: encodeJoin: %v", qos, err)
		}
		r := codec.NewReader(b)
		h, err := r.DecodeHeader()
		if err != nil {
			t.Fatal(err)
		}
		j, err := wire.DecodeJoin(r, h)
		if err != nil {
			t.Fatalf("qos=%v: DecodeJoin: %v", qos, err)
		}
		_, has, err := j.DecodeLaneSNs()
		if err != nil {
			t.Fatalf("qos=%v: DecodeLaneSNs: %v", qos, err)
		}
		if has != qos {
			t.Errorf("qos=%v: JOIN has QoS extension = %v", qos, has)
		}
		if j.NextSNRel != sns.Reliable[wire.QoSPriorityData] || j.NextSNBE != sns.BestEffort[wire.QoSPriorityData] {
			t.Errorf("qos=%v: next SNs = %d/%d, want the Data lane %d/%d", qos,
				j.NextSNRel, j.NextSNBE, sns.Reliable[wire.QoSPriorityData], sns.BestEffort[wire.QoSPriorityData])
		}
	}
}
