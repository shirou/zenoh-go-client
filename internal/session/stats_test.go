package session

import (
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/session/handshake"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// stubLink accepts every write, or fails each with writeErr, and keeps
// reads blocked until Close, so the runtime stays up until the test
// closes the link.
type stubLink struct {
	writeErr error
	once     sync.Once
	closed   chan struct{}
}

func newStubLink(writeErr error) *stubLink {
	return &stubLink{writeErr: writeErr, closed: make(chan struct{})}
}

func (l *stubLink) ReadBatch([]byte) (int, error) { <-l.closed; return 0, io.EOF }
func (l *stubLink) WriteBatch([]byte) error       { return l.writeErr }
func (l *stubLink) Close() error                  { l.once.Do(func() { close(l.closed) }); return nil }
func (l *stubLink) RemoteLocator() locator.Locator {
	return locator.Locator{Scheme: locator.SchemeTCP, Address: "127.0.0.1:0"}
}
func (l *stubLink) LocalAddress() string { return "" }

func stubResult() *handshake.Result {
	return &handshake.Result{
		PeerZID:              wire.ZenohID{Bytes: []byte{0x02}},
		PeerWhatAmI:          wire.WhatAmIPeer,
		NegotiatedBatchSize:  1024,
		NegotiatedResolution: wire.DefaultResolution,
	}
}

func waitStats(s *Session, cond func(transport.TrafficSnapshot) bool) transport.TrafficSnapshot {
	deadline := time.Now().Add(2 * time.Second)
	for !cond(s.Stats()) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	return s.Stats()
}

// TestWriterCountsDroppedMessages: once a write fails, the message it
// carried and every one queued after it count as dropped, none as sent.
func TestWriterCountsDroppedMessages(t *testing.T) {
	s := New()
	if err := s.BeginHandshake(); err != nil {
		t.Fatal(err)
	}
	link := newStubLink(errors.New("broken pipe"))
	defer link.Close()
	rt, err := s.Run(RunConfig{Link: link, Result: stubResult()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	enqueue := func(express bool) {
		t.Helper()
		msg := &transport.OutboundMessage{Encoded: []byte{0x1d}, Priority: wire.QoSPriorityData, Express: express}
		if !rt.Enqueue(transport.OutboundItem{NetworkMsg: msg}) {
			t.Fatal("Enqueue failed")
		}
	}
	// The first write fails inside the batcher, which counts its message.
	enqueue(true)
	if got := waitStats(s, func(st transport.TrafficSnapshot) bool { return st.TxDropped >= 1 }); got.TxDropped != 1 {
		t.Fatalf("TxDropped after the failed write = %d, want 1", got.TxDropped)
	}
	// The writer now discards without the batcher and counts those.
	const n = 5
	for range n - 1 {
		enqueue(false)
	}
	got := waitStats(s, func(st transport.TrafficSnapshot) bool { return st.TxDropped >= n })
	if got.TxDropped != n || got.TxBatches != 0 || got.Priorities[wire.QoSPriorityData].TxMessages != 0 {
		t.Errorf("TxDropped = %d, TxBatches = %d, Data = %+v; want %d dropped and nothing sent",
			got.TxDropped, got.TxBatches, got.Priorities[wire.QoSPriorityData], n)
	}
}

// TestWriterSurvivesInvalidPriority: a message the batcher refuses for
// its priority is dropped on its own; the link stays usable.
func TestWriterSurvivesInvalidPriority(t *testing.T) {
	s := New()
	if err := s.BeginHandshake(); err != nil {
		t.Fatal(err)
	}
	link := newStubLink(nil)
	defer link.Close()
	rt, err := s.Run(RunConfig{Link: link, Result: stubResult()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for _, p := range []wire.QoSPriority{wire.QoSPriorityBackground + 1, wire.QoSPriorityData} {
		msg := &transport.OutboundMessage{Encoded: []byte{0x1d}, Priority: p, Express: true}
		if !rt.Enqueue(transport.OutboundItem{NetworkMsg: msg}) {
			t.Fatal("Enqueue failed")
		}
	}
	got := waitStats(s, func(st transport.TrafficSnapshot) bool {
		return st.Priorities[wire.QoSPriorityData].TxMessages >= 1
	})
	if got.TxDropped != 1 || got.Priorities[wire.QoSPriorityData].TxMessages != 1 {
		t.Errorf("TxDropped = %d, Data = %+v; want the bad message dropped and the next one sent",
			got.TxDropped, got.Priorities[wire.QoSPriorityData])
	}
}

// TestStatsAccumulateAcrossReconnect: the counters belong to the
// Session, so a second Run after a reconnect adds to them.
func TestStatsAccumulateAcrossReconnect(t *testing.T) {
	s := New()
	defer s.Close()
	send := func(rt *Runtime) {
		t.Helper()
		if !rt.Enqueue(transport.OutboundItem{NetworkMsg: &transport.OutboundMessage{Encoded: []byte{0x1d}, Priority: wire.QoSPriorityData, Express: true}}) {
			t.Fatal("Enqueue failed")
		}
	}
	for i := 1; i <= 2; i++ {
		if i > 1 {
			if err := s.EnterReconnecting(); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.BeginHandshake(); err != nil {
			t.Fatal(err)
		}
		link := newStubLink(nil)
		rt, err := s.Run(RunConfig{Link: link, Result: stubResult()})
		if err != nil {
			t.Fatal(err)
		}
		send(rt)
		got := waitStats(s, func(st transport.TrafficSnapshot) bool {
			return st.Priorities[wire.QoSPriorityData].TxMessages >= uint64(i)
		})
		if got.TxBatches != uint64(i) || got.Priorities[wire.QoSPriorityData].TxMessages != uint64(i) {
			t.Fatalf("after link %d: TxBatches = %d, Data = %+v; want %d of each",
				i, got.TxBatches, got.Priorities[wire.QoSPriorityData], i)
		}
		link.Close()
		select {
		case <-rt.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("runtime did not stop after its link closed")
		}
	}
}

// TestMulticastCountsQueueFullDrops: a network message refused by a full
// multicast queue counts as dropped; other items do not.
func TestMulticastCountsQueueFullDrops(t *testing.T) {
	var stats transport.TrafficStats
	rt := &MulticastRuntime{
		outQ:       make(chan transport.OutboundItem), // no reader: always full
		linkClosed: make(chan struct{}),
		stats:      &stats,
		logger:     slog.New(slog.DiscardHandler),
	}
	if rt.Enqueue(transport.OutboundItem{NetworkMsg: &transport.OutboundMessage{Encoded: []byte{0x1d}}}) {
		t.Fatal("Enqueue on a full queue succeeded")
	}
	rt.Enqueue(transport.OutboundItem{RawBatch: []byte{0x01}})
	if got := stats.Snapshot().TxDropped; got != 1 {
		t.Errorf("TxDropped = %d, want 1", got)
	}
}
