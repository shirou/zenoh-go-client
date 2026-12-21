package transport

import (
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
	"go.ymotongpoo.com/pbt"
)

// The property in this file feeds a random sequence of messages through a
// Batcher and reads the batches back the way the session reader does:
// FRAME bodies are split into messages and FRAGMENTs go through a
// Reassembler. The Batcher treats message bytes as opaque, so the test
// gives each message a Z32 length prefix to split FRAME bodies, and
// starts the payload with the message's index to identify it. The real
// reader is processBatch in internal/session/reader.go.

type batcherOp struct {
	FlushCall bool // a Batcher.FlushAll call carrying no message
	Size      int  // payload bytes after the 4-byte index
	Priority  wire.QoSPriority
	Reliable  bool
	Express   bool
	FlushAll  bool // OutboundMessage.FlushAll
}

type batcherScenario struct {
	BatchSize int
	AttachQoS bool
	SNMask    uint64
	InitialSN uint64
	Ops       []batcherOp
}

var genBatcherScenario = pbt.Custom("batcherScenario", func(t *pbt.T) batcherScenario {
	s := batcherScenario{
		BatchSize: pbt.IntRange(fragmentOverhead+8, 128).Draw(t, "batch_size"),
		AttachQoS: pbt.Bool().Draw(t, "attach_qos"),
		// 0 means the full 64-bit range; 0xFF makes wrap-around common;
		// 0x0FFFFFFF wraps only when the initial SN starts near the top.
		SNMask: pbt.SampledFrom([]uint64{0, 0xFF, 0x0FFFFFFF}).Draw(t, "sn_mask"),
	}
	mask := effectiveMask(s.SNMask)
	s.InitialSN = pbt.OneOf(
		pbt.Uint64Range(0, mask),
		pbt.Map(pbt.Uint64Range(0, 3), func(k uint64) uint64 { return mask - k }),
	).Draw(t, "initial_sn")
	// Mostly small messages on few lanes, so frames fill up and sometimes
	// land exactly on the batch size; sizes up to three batches make some
	// messages fragment.
	genSize := pbt.Frequency(
		pbt.W(3, pbt.IntRange(0, 4)),
		pbt.W(1, pbt.IntRange(0, 3*s.BatchSize)),
	)
	genPriority := pbt.Frequency(
		pbt.W(3, pbt.Just(wire.QoSPriorityData)),
		pbt.W(1, pbt.Map(pbt.IntegerRange[uint8](0, 7), func(p uint8) wire.QoSPriority { return wire.QoSPriority(p) })),
	)
	genOp := pbt.Custom("batcherOp", func(t *pbt.T) batcherOp {
		if pbt.Frequency(pbt.W(1, pbt.Just(true)), pbt.W(9, pbt.Just(false))).Draw(t, "flush_call") {
			return batcherOp{FlushCall: true}
		}
		return batcherOp{
			Size:     genSize.Draw(t, "size"),
			Priority: genPriority.Draw(t, "priority"),
			Reliable: pbt.Bool().Draw(t, "reliable"),
			Express:  pbt.Frequency(pbt.W(1, pbt.Just(true)), pbt.W(4, pbt.Just(false))).Draw(t, "express"),
			FlushAll: pbt.Frequency(pbt.W(1, pbt.Just(true)), pbt.W(4, pbt.Just(false))).Draw(t, "flush_all"),
		}
	})
	s.Ops = pbt.SliceOfN(genOp, 0, 40).Draw(t, "ops")
	return s
})

func TestBatcherDeliversEveryMessage(t *testing.T) {
	pbt.Check(t, func(t *pbt.T) {
		s := genBatcherScenario.Draw(t, "scenario")
		fragmented := false
		for _, op := range s.Ops {
			if !op.FlushCall && 4+op.Size+codec.SizeZ64(uint64(4+op.Size)) > s.BatchSize-fragmentOverhead {
				fragmented = true
			}
		}
		t.Cover(fragmented, 30, "some message fragments")
		t.Cover(s.SNMask == 0xFF, 20, "8-bit sequence numbers")
		full := checkBatcherScenario(t, s)
		t.Cover(full, 2, "a batch is exactly the batch size")
	}, pbt.CheckCoverage())
}

// expressSentAlone reports whether the last of the batches sent during
// an Express Enqueue ends the message: a FRAME holding only msg, or the
// last FRAGMENT of it.
func expressSentAlone(sent [][]byte, msg []byte) bool {
	if len(sent) == 0 {
		return false
	}
	last := sent[len(sent)-1]
	r := codec.NewReader(last)
	h, err := r.DecodeHeader()
	if err != nil {
		return false
	}
	switch h.ID {
	case wire.IDTransportFrame:
		if _, err := wire.DecodeFrame(r, h); err != nil {
			return false
		}
		return string(r.Bytes()) == string(msg)
	case wire.IDTransportFragment:
		f, err := wire.DecodeFragment(r, h)
		return err == nil && !f.More && len(f.Body) > 0 && string(msg[len(msg)-min(len(msg), len(f.Body)):]) == string(f.Body)
	}
	return false
}

// effectiveMask is the sequence-number mask a Batcher built with mask
// uses, written out here rather than taken from normalizeSNMask so a
// bug there shows up as a sequence-number mismatch.
func effectiveMask(mask uint64) uint64 {
	if mask == 0 {
		return math.MaxUint64
	}
	return mask
}

func encodeTestMessage(index, size int) []byte {
	payload := make([]byte, 4+size)
	binary.LittleEndian.PutUint32(payload, uint32(index))
	for i := range size {
		payload[4+i] = byte(index + i)
	}
	w := codec.NewWriter(len(payload) + 5)
	if err := w.EncodeBytesZ32(payload); err != nil {
		panic(err)
	}
	return w.Bytes()
}

// checkBatcherScenario runs the scenario and checks that:
//   - no batch exceeds the batch size;
//   - each lane's FRAMEs and FRAGMENTs carry consecutive sequence
//     numbers, wrapping at the mask, from the initial one;
//   - every message arrives once, unchanged, in its lane in enqueue
//     order;
//   - a message with FlushAll arrives after every message enqueued
//     before it, on any lane;
//   - an Express message has gone out alone when Enqueue returns.
//
// It reports whether some batch filled the batch size exactly, the
// boundary an off-by-one in the size checks would cross.
func checkBatcherScenario(t pbt.TB, s batcherScenario) (full bool) {
	t.Helper()
	mask := effectiveMask(s.SNMask)
	var batches [][]byte
	b := NewBatcher(s.BatchSize, s.AttachQoS, s.InitialSN, s.SNMask, func(batch []byte) error {
		batches = append(batches, slices.Clone(batch))
		return nil
	})

	var sent [][]byte
	sentLane := map[int]LaneKey{}
	flushAllIndex := map[int]bool{}
	for _, op := range s.Ops {
		if op.FlushCall {
			if err := b.FlushAll(); err != nil {
				t.Errorf("FlushAll: %v", err)
				return
			}
			continue
		}
		i := len(sent)
		msg := encodeTestMessage(i, op.Size)
		sent = append(sent, slices.Clone(msg))
		lane := LaneKey{Priority: uint8(op.Priority), Reliable: op.Reliable}
		if !s.AttachQoS {
			lane.Priority = uint8(wire.QoSPriorityData)
		}
		sentLane[i] = lane
		flushAllIndex[i] = op.FlushAll
		before := len(batches)
		if err := b.Enqueue(&OutboundMessage{
			Encoded:  msg,
			Priority: op.Priority,
			Reliable: op.Reliable,
			Express:  op.Express,
			FlushAll: op.FlushAll,
		}); err != nil {
			t.Errorf("Enqueue message %d: %v", i, err)
			return
		}
		if op.Express && !expressSentAlone(batches[before:], sent[i]) {
			t.Errorf("Express message %d was not sent alone before Enqueue returned", i)
			return
		}
	}
	if err := b.FlushAll(); err != nil {
		t.Errorf("final FlushAll: %v", err)
		return
	}

	nextSN := map[LaneKey]uint64{}
	var arrived []int
	laneOrder := map[LaneKey][]int{}
	delivered := make([]bool, len(sent))
	reasm := NewReassembler(1<<20, s.SNMask)
	deliver := func(lane LaneKey, msg []byte) error {
		r := codec.NewReader(msg)
		payload, err := r.DecodeBytesZ32()
		if err != nil || len(payload) < 4 {
			return fmt.Errorf("undecodable message % x: %v", msg, err)
		}
		i := int(binary.LittleEndian.Uint32(payload))
		if i >= len(sent) || string(msg) != string(sent[i]) {
			return fmt.Errorf("message %d arrived altered", i)
		}
		if sentLane[i] != lane {
			return fmt.Errorf("message %d arrived on lane %+v, sent on %+v", i, lane, sentLane[i])
		}
		if delivered[i] {
			return fmt.Errorf("message %d arrived twice", i)
		}
		delivered[i] = true
		arrived = append(arrived, i)
		laneOrder[lane] = append(laneOrder[lane], i)
		return nil
	}
	for n, batch := range batches {
		if len(batch) > s.BatchSize {
			t.Errorf("batch %d is %d bytes, over the batch size %d", n, len(batch), s.BatchSize)
			return
		}
		full = full || len(batch) == s.BatchSize
		r := codec.NewReader(batch)
		h, err := r.DecodeHeader()
		if err != nil {
			t.Errorf("batch %d: %v", n, err)
			return
		}
		var lane LaneKey
		var sn uint64
		switch h.ID {
		case wire.IDTransportFrame:
			f, err := wire.DecodeFrame(r, h)
			if err != nil {
				t.Errorf("batch %d: %v", n, err)
				return
			}
			lane = LaneKey{Priority: LanePriorityFromExts(f.Extensions), Reliable: f.Reliable}
			sn = f.SeqNum
			if r.Len() == 0 {
				t.Errorf("batch %d is a FRAME with no messages", n)
				return
			}
			for r.Len() > 0 {
				start := r.Offset()
				if _, err := r.DecodeBytesZ32(); err != nil {
					t.Errorf("batch %d: FRAME body: %v", n, err)
					return
				}
				if err := deliver(lane, batch[start:r.Offset()]); err != nil {
					t.Errorf("batch %d: %v", n, err)
					return
				}
			}
		case wire.IDTransportFragment:
			f, err := wire.DecodeFragment(r, h)
			if err != nil {
				t.Errorf("batch %d: %v", n, err)
				return
			}
			lane = LaneKey{Priority: LanePriorityFromExts(f.Extensions), Reliable: f.Reliable}
			sn = f.SeqNum
			msg, err := reasm.Push(lane, f.SeqNum, f.More, f.Body)
			if err != nil {
				t.Errorf("batch %d: reassembly: %v", n, err)
				return
			}
			if msg != nil {
				if err := deliver(lane, msg); err != nil {
					t.Errorf("batch %d: %v", n, err)
					return
				}
			}
		default:
			t.Errorf("batch %d: unexpected header id %#x", n, h.ID)
			return
		}
		want, seen := nextSN[lane]
		if !seen {
			want = s.InitialSN
		}
		if sn != want {
			t.Errorf("batch %d on lane %+v has seq_num %d, want %d", n, lane, sn, want)
			return
		}
		nextSN[lane] = (sn + 1) & mask
	}

	if len(arrived) != len(sent) {
		t.Errorf("%d of %d messages arrived", len(arrived), len(sent))
		return
	}
	for lane, order := range laneOrder {
		if !slices.IsSorted(order) {
			t.Errorf("lane %+v delivered messages in order %v", lane, order)
			return
		}
	}
	pos := make([]int, len(sent))
	for p, i := range arrived {
		pos[i] = p
	}
	for i := range sent {
		if !flushAllIndex[i] {
			continue
		}
		for j := range i {
			if pos[j] > pos[i] {
				t.Errorf("message %d has FlushAll but arrived before earlier message %d", i, j)
				return
			}
		}
	}
	return full
}
