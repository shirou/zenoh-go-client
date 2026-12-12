package transport

import (
	"errors"
	"fmt"
	"sync"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// ErrInvalidPriority is returned by Enqueue for a message whose priority
// is out of range. Nothing was written, so the link is still usable.
// It is separate from zenoh.ErrInvalidPriority, which Put returns before
// a message ever reaches the batcher.
var ErrInvalidPriority = errors.New("batcher: invalid priority")

// BatchSink writes one fully-framed batch to the wire. Typically the
// Writer goroutine calls link.WriteBatch.
type BatchSink func(batch []byte) error

// OutboundMessage is a serialised NetworkMessage with enough metadata for
// the batcher to route it to the right QoS lane.
type OutboundMessage struct {
	Encoded  []byte // complete NetworkMessage bytes, ready to go in a FRAME body
	Priority wire.QoSPriority
	Reliable bool
	Express  bool // bypass batching: flush current batch, emit this alone
	// FlushAll writes every lane's pending batch before this message, so
	// it reaches the wire after everything enqueued ahead of it, whatever
	// their lanes.
	FlushAll bool
}

// Batcher collects OutboundMessage into FRAME bodies, one per QoS lane,
// and emits them to the underlying BatchSink.
//
// With QoS, each priority has its own pair of lanes. Without QoS the
// peer keeps one sequence-number space per reliability, so every message
// goes to the Data lanes regardless of the priority it asked for.
type Batcher struct {
	batchSize int
	attachQoS bool
	// snMask bounds every lane sequence number at the negotiated FrameSN
	// resolution: increments wrap with `& snMask`. A peer hard-errors the
	// transport when it sees an SN above the resolution it negotiated
	// (rust common/seq_num.rs precedes() bails on value & !mask != 0).
	snMask uint64
	// laneSeeds[priority][reliable] is the starting sequence number for
	// the lane at first use. Unicast Batchers fill every entry with the
	// single negotiated initialSN; multicast Batchers carry the 16
	// independent values advertised in JOIN.
	laneSeeds [8][2]uint64

	mu    sync.Mutex
	lanes [8][2]*lane
	sink  BatchSink

	stats *TrafficStats
}

// SetStats makes the batcher count every message passed to Enqueue in
// stats: as sent once the batch carrying it is written, or as dropped
// when that write fails or the message never reaches a batch. Call it
// before the first Enqueue.
func (b *Batcher) SetStats(stats *TrafficStats) { b.stats = stats }

// Stats returns the counters set by SetStats, or nil.
func (b *Batcher) Stats() *TrafficStats { return b.stats }

// NewBatcher constructs a Batcher with a single starting sequence number
// shared by every lane (unicast convention). snMask is the negotiated
// FrameSN mask (wire.Resolution.Mask); 0 means unbounded.
func NewBatcher(batchSize int, attachQoS bool, initialSN, snMask uint64, sink BatchSink) *Batcher {
	b := &Batcher{
		batchSize: batchSize,
		attachQoS: attachQoS,
		snMask:    normalizeSNMask(snMask),
		sink:      sink,
	}
	for p := range b.laneSeeds {
		b.laneSeeds[p][0] = initialSN
		b.laneSeeds[p][1] = initialSN
	}
	return b
}

// NewBatcherWithLaneSeeds constructs a Batcher with per-lane starting
// SNs. seeds[priority][0] is the best-effort lane, seeds[priority][1]
// the reliable lane — matching the [8][2]*lane layout used internally.
// Used by the multicast transport, which advertises 16 independent
// initial SNs in its JOIN.
func NewBatcherWithLaneSeeds(batchSize int, attachQoS bool, seeds [8][2]uint64, snMask uint64, sink BatchSink) *Batcher {
	return &Batcher{
		batchSize: batchSize,
		attachQoS: attachQoS,
		laneSeeds: seeds,
		snMask:    normalizeSNMask(snMask),
		sink:      sink,
	}
}

// normalizeSNMask maps the "unset" zero value to the full 64-bit mask so
// arithmetic can apply it unconditionally.
func normalizeSNMask(mask uint64) uint64 {
	if mask == 0 {
		return ^uint64(0)
	}
	return mask
}

type lane struct {
	priority wire.QoSPriority
	reliable bool
	seqNum   uint64
	// batch holds the FRAME header + seq_num + extensions + body-so-far.
	// Non-empty iff a FRAME is currently being built.
	batch     []byte
	bodyStart int // offset where NetworkMessage bodies begin
	// pendingMsgs is the number of messages in batch, so the flush that
	// writes or loses them can count them.
	pendingMsgs int
}

// Enqueue routes a message to its QoS lane and either appends it to the
// current batch or flushes and starts a new one.
//
// Express messages flush the existing lane batch, then send the message
// alone in a fresh FRAME and flush again.
//
// Messages too large to fit in a single batch are split into FRAGMENT
// transport messages on the same lane (sharing its seq_num space). Any
// FRAME currently building on the lane is flushed first to preserve order.
func (b *Batcher) Enqueue(msg *OutboundMessage) error {
	if !msg.Priority.IsValid() {
		b.stats.AddTxDropped(1)
		return fmt.Errorf("%w %d", ErrInvalidPriority, msg.Priority)
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	if msg.FlushAll {
		if err := b.flushAllLocked(); err != nil {
			b.stats.AddTxDropped(1)
			return err
		}
	}
	l := b.laneFor(msg.Priority, msg.Reliable)

	if len(msg.Encoded) > b.maxFrameBodySize() {
		if err := b.flushLocked(l); err != nil {
			b.stats.AddTxDropped(1)
			return err
		}
		return b.fragmentLocked(l, msg.Encoded)
	}

	if msg.Express {
		// Flush anything queued on this lane, then emit the express message
		// as a standalone FRAME and flush again.
		if err := b.flushLocked(l); err != nil {
			b.stats.AddTxDropped(1)
			return err
		}
		if err := b.appendToLane(l, msg.Encoded); err != nil {
			return err
		}
		return b.flushLocked(l)
	}

	// Normal path: if the message doesn't fit in the current batch, flush first.
	if len(l.batch) > 0 && len(l.batch)+len(msg.Encoded) > b.batchSize {
		if err := b.flushLocked(l); err != nil {
			b.stats.AddTxDropped(1)
			return err
		}
	}
	return b.appendToLane(l, msg.Encoded)
}

// maxFrameBodySize is the largest single NetworkMessage we still try to
// pack into a FRAME. Anything strictly larger is fragmented instead.
// Subtracts the FRAME header + seq_num + optional QoS-ext overhead so a
// message at or below this size is guaranteed to fit in a fresh FRAME on
// its own; multi-message FRAMEs still go through the normal flush-on-
// overflow path inside Enqueue.
func (b *Batcher) maxFrameBodySize() int { return b.batchSize - fragmentOverhead }

// fragmentLocked splits msgBytes into FRAGMENT transport messages on the
// lane and writes each as its own stream batch via b.sink. The lane's
// seq_num is advanced by the number of fragments emitted so subsequent
// FRAMEs on the lane keep monotonic seq_nums. Must be called with b.mu held.
//
// Fragmenter.MaxBodySize takes the full batchSize because the fragmenter
// internally subtracts its own per-fragment overhead — passing
// maxFrameBodySize() here would deduct it twice.
func (b *Batcher) fragmentLocked(l *lane, msgBytes []byte) error {
	var exts []codec.Extension
	if b.attachQoS {
		exts = []codec.Extension{
			codec.NewZ64Ext(wire.ExtIDQoS, true, wire.QoS{Priority: l.priority}.EncodeZ64()),
		}
	}
	// Single buffer reused across every fragment of this Enqueue. The sink
	// consumes the bytes synchronously so we can reset between iterations.
	scratch := make([]byte, 0, b.batchSize)
	f := Fragmenter{MaxBodySize: b.batchSize, SNMask: b.snMask}
	nextSN, err := f.Fragment(msgBytes, l.reliable, l.seqNum, exts, func(frag *wire.Fragment) error {
		w := codec.WriterFromSlice(scratch)
		if err := frag.EncodeTo(w); err != nil {
			return err
		}
		batch := w.Bytes()
		scratch = batch[:0]
		return b.sink(batch)
	})
	l.seqNum = nextSN
	if err != nil {
		// Fragments already written are lost too: the peer cannot
		// reassemble the message without the rest.
		b.stats.AddTxDropped(1)
		return err
	}
	b.stats.AddTxMessages(uint8(l.priority), 1, len(msgBytes))
	return nil
}

// FlushAll flushes every non-empty lane to the sink and returns the
// first error. It keeps going after an error so that no lane is left
// holding messages: each one is either written or counted as dropped.
func (b *Batcher) FlushAll() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.flushAllLocked()
}

func (b *Batcher) flushAllLocked() error {
	var first error
	for p := range b.lanes {
		for r := range b.lanes[p] {
			l := b.lanes[p][r]
			if l == nil {
				continue
			}
			if err := b.flushLocked(l); err != nil && first == nil {
				first = err
			}
		}
	}
	return first
}

// appendToLane opens a FRAME (header + seq_num + ext) if none is in flight,
// then appends the NetworkMessage bytes to the body section.
func (b *Batcher) appendToLane(l *lane, body []byte) error {
	if len(l.batch) == 0 {
		if err := b.openFrame(l); err != nil {
			b.stats.AddTxDropped(1)
			return err
		}
	}
	l.batch = append(l.batch, body...)
	l.pendingMsgs++
	return nil
}

// openFrame writes a fresh FRAME header + seq_num + optional QoS ext into
// l.batch. After this, bodies can be appended directly.
//
// Uses l.batch as its own scratch buffer (reset to zero length first) to
// avoid allocating a fresh codec.Writer every flush.
func (b *Batcher) openFrame(l *lane) error {
	l.batch = l.batch[:0]
	w := codec.WriterFromSlice(l.batch)
	h := codec.Header{
		ID: wire.IDTransportFrame,
		F1: l.reliable,
		Z:  b.attachQoS,
	}
	w.EncodeHeader(h)
	w.EncodeZ64(l.seqNum)
	if b.attachQoS {
		ext := codec.NewZ64Ext(wire.ExtIDQoS, true, wire.QoS{Priority: l.priority}.EncodeZ64())
		if err := w.EncodeExtension(ext); err != nil {
			return err
		}
	}
	l.batch = w.Bytes()
	l.bodyStart = len(l.batch)
	return nil
}

// flushLocked writes l.batch to the sink if it has a non-empty body, then
// resets. Must be called with b.mu held.
func (b *Batcher) flushLocked(l *lane) error {
	if len(l.batch) == 0 || len(l.batch) == l.bodyStart {
		// No FRAME open, or opened with no body bytes appended.
		l.batch = l.batch[:0]
		l.bodyStart = 0
		l.pendingMsgs = 0
		return nil
	}
	err := b.sink(l.batch)
	if err != nil {
		b.stats.AddTxDropped(l.pendingMsgs)
	} else {
		b.stats.AddTxMessages(uint8(l.priority), l.pendingMsgs, len(l.batch)-l.bodyStart)
	}
	l.seqNum = (l.seqNum + 1) & b.snMask
	l.batch = l.batch[:0]
	l.bodyStart = 0
	l.pendingMsgs = 0
	return err
}

func (b *Batcher) laneFor(p wire.QoSPriority, reliable bool) *lane {
	if !b.attachQoS {
		p = wire.QoSPriorityData
	}
	pi := int(p) & 0x07
	ri := 0
	if reliable {
		ri = 1
	}
	if b.lanes[pi][ri] == nil {
		b.lanes[pi][ri] = &lane{
			priority: wire.QoSPriority(pi),
			reliable: reliable,
			seqNum:   b.laneSeeds[pi][ri],
			batch:    make([]byte, 0, b.batchSize),
		}
	}
	return b.lanes[pi][ri]
}
