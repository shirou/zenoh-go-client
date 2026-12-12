package transport

import (
	"sync/atomic"

	"github.com/shirou/zenoh-go-client/internal/link"
)

// TrafficStats holds cumulative traffic counters. Every method is safe
// for concurrent use and does nothing on a nil receiver, so code paths
// built without counters (tests, tools) need no special case.
type TrafficStats struct {
	txBytes, txBatches atomic.Uint64
	rxBytes, rxBatches atomic.Uint64
	txDropped          atomic.Uint64
	priorities         [8]priorityCounters
}

type priorityCounters struct {
	txMessages, txBytes atomic.Uint64
	rxMessages, rxBytes atomic.Uint64
}

// TrafficSnapshot is a point-in-time copy of TrafficStats.
type TrafficSnapshot struct {
	TxBytes, TxBatches uint64
	RxBytes, RxBatches uint64
	TxDropped          uint64
	Priorities         [8]PrioritySnapshot
}

// PrioritySnapshot holds the network-message counters of one priority.
type PrioritySnapshot struct {
	TxMessages, TxBytes uint64
	RxMessages, RxBytes uint64
}

// AddTxBatch counts one batch of n bytes written to a link.
func (t *TrafficStats) AddTxBatch(n int) {
	if t == nil {
		return
	}
	t.txBatches.Add(1)
	t.txBytes.Add(uint64(n))
}

// AddRxBatch counts one batch of n bytes read from a link.
func (t *TrafficStats) AddRxBatch(n int) {
	if t == nil {
		return
	}
	t.rxBatches.Add(1)
	t.rxBytes.Add(uint64(n))
}

// AddTxMessages counts msgs network messages, n bytes in all, written
// to a link on priority p.
func (t *TrafficStats) AddTxMessages(p uint8, msgs, n int) {
	if t == nil || int(p) >= len(t.priorities) {
		return
	}
	t.priorities[p].txMessages.Add(uint64(msgs))
	t.priorities[p].txBytes.Add(uint64(n))
}

// AddRxMessage counts one network message of n bytes received on
// priority p.
func (t *TrafficStats) AddRxMessage(p uint8, n int) {
	if t == nil || int(p) >= len(t.priorities) {
		return
	}
	t.priorities[p].rxMessages.Add(1)
	t.priorities[p].rxBytes.Add(uint64(n))
}

// AddTxDropped counts n network messages discarded without being sent.
func (t *TrafficStats) AddTxDropped(n int) {
	if t == nil {
		return
	}
	t.txDropped.Add(uint64(n))
}

// Snapshot copies the counters. Each value is read atomically, but the
// set is not one consistent cut: traffic may move between reads.
func (t *TrafficStats) Snapshot() TrafficSnapshot {
	var s TrafficSnapshot
	if t == nil {
		return s
	}
	s.TxBytes, s.TxBatches = t.txBytes.Load(), t.txBatches.Load()
	s.RxBytes, s.RxBatches = t.rxBytes.Load(), t.rxBatches.Load()
	s.TxDropped = t.txDropped.Load()
	for i := range t.priorities {
		p := &t.priorities[i]
		s.Priorities[i] = PrioritySnapshot{
			TxMessages: p.txMessages.Load(), TxBytes: p.txBytes.Load(),
			RxMessages: p.rxMessages.Load(), RxBytes: p.rxBytes.Load(),
		}
	}
	return s
}

// countingLink counts the batches that pass through a link.Link.
type countingLink struct {
	link.Link
	stats *TrafficStats
}

// NewCountingLink wraps l so every batch it reads or writes is counted in
// stats. Wrap the raw link, beneath any compression, so the counts are
// the bytes that cross the network.
func NewCountingLink(l link.Link, stats *TrafficStats) link.Link {
	return &countingLink{Link: l, stats: stats}
}

func (c *countingLink) WriteBatch(b []byte) error {
	if err := c.Link.WriteBatch(b); err != nil {
		return err
	}
	c.stats.AddTxBatch(len(b))
	return nil
}

func (c *countingLink) ReadBatch(buf []byte) (int, error) {
	n, err := c.Link.ReadBatch(buf)
	if err == nil {
		c.stats.AddRxBatch(n)
	}
	return n, err
}
