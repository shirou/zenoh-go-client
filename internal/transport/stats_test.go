package transport

import (
	"errors"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/wire"
)

// failingLink fails every write.
type failingLink struct{ queueLink }

func (*failingLink) WriteBatch([]byte) error { return errors.New("broken pipe") }

func TestCountingLinkCountsOnlyTransferredBatches(t *testing.T) {
	var stats TrafficStats
	q := &queueLink{}
	l := NewCountingLink(q, &stats)
	for _, b := range [][]byte{make([]byte, 10), make([]byte, 30)} {
		if err := l.WriteBatch(b); err != nil {
			t.Fatal(err)
		}
	}
	buf := make([]byte, 64)
	if _, err := l.ReadBatch(buf); err != nil {
		t.Fatal(err)
	}
	if err := NewCountingLink(&failingLink{}, &stats).WriteBatch(make([]byte, 99)); err == nil {
		t.Fatal("failing write succeeded")
	}
	_, _ = l.ReadBatch(buf) // the queue still holds one batch
	_, _ = l.ReadBatch(buf) // and now none: io.EOF, not counted

	got := stats.Snapshot()
	if got.TxBatches != 2 || got.TxBytes != 40 {
		t.Errorf("tx = %d batches / %d bytes, want 2 / 40", got.TxBatches, got.TxBytes)
	}
	if got.RxBatches != 2 || got.RxBytes != 40 {
		t.Errorf("rx = %d batches / %d bytes, want 2 / 40", got.RxBatches, got.RxBytes)
	}
}

// TestBatcherCountsMessagesPerPriority: a message counts once on its
// priority when it is written, whether it goes into a FRAME or is split
// into FRAGMENTs.
func TestBatcherCountsMessagesPerPriority(t *testing.T) {
	var stats TrafficStats
	b := NewBatcher(256, true, 0, 0, func([]byte) error { return nil })
	b.SetStats(&stats)
	msgs := []*OutboundMessage{
		{Encoded: make([]byte, 1000), Priority: wire.QoSPriorityRealTime}, // fragmented
		{Encoded: make([]byte, 10), Priority: wire.QoSPriorityRealTime},
		{Encoded: make([]byte, 20), Priority: wire.QoSPriorityBackground, Express: true},
	}
	for _, m := range msgs {
		if err := b.Enqueue(m); err != nil {
			t.Fatal(err)
		}
	}
	if got := stats.Snapshot().Priorities[wire.QoSPriorityRealTime]; got.TxMessages != 1 {
		t.Errorf("RealTime before flush = %+v, want only the fragmented message: the batched one is not written yet", got)
	}
	if err := b.FlushAll(); err != nil {
		t.Fatal(err)
	}
	got := stats.Snapshot()
	if p := got.Priorities[wire.QoSPriorityRealTime]; p.TxMessages != 2 || p.TxBytes != 1010 {
		t.Errorf("RealTime = %+v, want 2 messages / 1010 bytes", p)
	}
	if p := got.Priorities[wire.QoSPriorityBackground]; p.TxMessages != 1 || p.TxBytes != 20 {
		t.Errorf("Background = %+v, want 1 message / 20 bytes", p)
	}
}

// TestBatcherCountsLostMessagesAsDropped: every message whose batch
// fails to write, or that never reaches a batch because an earlier
// flush failed, counts as dropped and not as sent.
func TestBatcherCountsLostMessagesAsDropped(t *testing.T) {
	var stats TrafficStats
	b := NewBatcher(64, true, 0, 0, func([]byte) error { return errors.New("broken pipe") })
	b.SetStats(&stats)
	small := func() *OutboundMessage {
		return &OutboundMessage{Encoded: make([]byte, 25), Priority: wire.QoSPriorityData}
	}
	// Two messages wait in the lane's batch; the third does not fit, so
	// its Enqueue flushes them, the write fails, and all three are lost.
	for range 2 {
		if err := b.Enqueue(small()); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Enqueue(small()); err == nil {
		t.Fatal("Enqueue over a failing sink succeeded")
	}
	// A fragmented message whose first fragment fails is lost whole.
	if err := b.Enqueue(&OutboundMessage{Encoded: make([]byte, 200), Priority: wire.QoSPriorityData}); err == nil {
		t.Fatal("fragmented Enqueue over a failing sink succeeded")
	}
	// Batched messages on three lanes, all lost by one FlushAll: the
	// first failing lane must not leave the others holding theirs.
	for _, p := range []wire.QoSPriority{wire.QoSPriorityControl, wire.QoSPriorityRealTime, wire.QoSPriorityData} {
		if err := b.Enqueue(&OutboundMessage{Encoded: make([]byte, 25), Priority: p}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.FlushAll(); err == nil {
		t.Fatal("FlushAll over a failing sink succeeded")
	}

	got := stats.Snapshot()
	if got.TxDropped != 7 {
		t.Errorf("TxDropped = %d, want 7", got.TxDropped)
	}
	for p, ps := range got.Priorities {
		if ps.TxMessages != 0 {
			t.Errorf("priority %d = %+v, want nothing counted as sent", p, ps)
		}
	}
}

func TestTrafficStatsNilIsNoop(t *testing.T) {
	var stats *TrafficStats
	stats.AddTxBatch(1)
	stats.AddRxMessage(0, 1)
	stats.AddTxDropped(1)
	if got := stats.Snapshot(); got != (TrafficSnapshot{}) {
		t.Errorf("nil snapshot = %+v", got)
	}
}
