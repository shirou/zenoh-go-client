package transport

import (
	"bytes"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

type capturedBatch struct {
	bytes []byte
}

func newCapturingBatcher(t *testing.T, batchSize int, attachQoS bool) (*Batcher, *[]capturedBatch) {
	t.Helper()
	var captured []capturedBatch
	b := NewBatcher(batchSize, attachQoS, 100, 0, func(batch []byte) error {
		captured = append(captured, capturedBatch{bytes: bytes.Clone(batch)})
		return nil
	})
	return b, &captured
}

// TestBatcherGroupsMessagesPerLane: three messages on the same lane should
// be flushed in one FRAME.
func TestBatcherGroupsMessagesPerLane(t *testing.T) {
	b, out := newCapturingBatcher(t, 1024, true)

	for range 3 {
		if err := b.Enqueue(&OutboundMessage{
			Encoded:  []byte{0xAA, 0xBB, 0xCC},
			Priority: wire.QoSPriorityData,
			Reliable: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.FlushAll(); err != nil {
		t.Fatal(err)
	}

	if len(*out) != 1 {
		t.Fatalf("expected 1 flush, got %d", len(*out))
	}
	// FRAME header + seq_num + QoS ext + 3 × 3 bytes body.
	// We don't assert exact length; instead verify the header ID is FRAME
	// and seq_num decodes correctly.
	r := codec.NewReader((*out)[0].bytes)
	h, _ := r.DecodeHeader()
	if h.ID != wire.IDTransportFrame {
		t.Errorf("header id = %#x, want FRAME", h.ID)
	}
	if !h.F1 {
		t.Error("R flag should be set on reliable lane")
	}
	if !h.Z {
		t.Error("Z flag should be set when QoS ext attached")
	}
	sn, err := r.DecodeZ64()
	if err != nil {
		t.Fatal(err)
	}
	if sn != 100 {
		t.Errorf("seq_num = %d, want initial 100", sn)
	}
}

// TestBatcherSeqNumIncrements: flushing twice advances seq_num by 1.
func TestBatcherSeqNumIncrements(t *testing.T) {
	b, out := newCapturingBatcher(t, 256, true)

	body := []byte{0x01}
	_ = b.Enqueue(&OutboundMessage{Encoded: body, Priority: wire.QoSPriorityData, Reliable: true})
	_ = b.FlushAll()
	_ = b.Enqueue(&OutboundMessage{Encoded: body, Priority: wire.QoSPriorityData, Reliable: true})
	_ = b.FlushAll()

	if len(*out) != 2 {
		t.Fatalf("expected 2 flushes, got %d", len(*out))
	}

	sn1 := mustReadFrameSN(t, (*out)[0].bytes)
	sn2 := mustReadFrameSN(t, (*out)[1].bytes)
	if sn2 != sn1+1 {
		t.Errorf("seq_num: %d then %d, want increment", sn1, sn2)
	}
}

// TestBatcherIdleFlushEmitsNothing: once a lane has flushed, further
// FlushAll calls with nothing queued must neither write to the sink nor
// burn a sequence number. (Regression: a stale bodyStart after the first
// flush made every subsequent flush emit a zero-length batch.)
func TestBatcherIdleFlushEmitsNothing(t *testing.T) {
	b, out := newCapturingBatcher(t, 256, true)

	body := []byte{0x01}
	_ = b.Enqueue(&OutboundMessage{Encoded: body, Priority: wire.QoSPriorityData, Reliable: true})
	_ = b.FlushAll()
	_ = b.FlushAll()
	_ = b.FlushAll()

	if len(*out) != 1 {
		t.Fatalf("expected 1 flush, got %d", len(*out))
	}

	// The next real message must use the very next seq_num.
	_ = b.Enqueue(&OutboundMessage{Encoded: body, Priority: wire.QoSPriorityData, Reliable: true})
	_ = b.FlushAll()
	sn1 := mustReadFrameSN(t, (*out)[0].bytes)
	sn2 := mustReadFrameSN(t, (*out)[1].bytes)
	if sn2 != sn1+1 {
		t.Errorf("seq_num: %d then %d, want increment by exactly 1", sn1, sn2)
	}
}

// TestBatcherSeqNumWrapsAtMask: lane SNs wrap at the negotiated FrameSN
// resolution instead of growing past it (the peer rejects SNs above the
// mask it negotiated).
func TestBatcherSeqNumWrapsAtMask(t *testing.T) {
	const mask = uint64(1)<<28 - 1 // default 28-bit FrameSN resolution
	var captured []capturedBatch
	b := NewBatcher(256, true, mask, mask, func(batch []byte) error {
		captured = append(captured, capturedBatch{bytes: bytes.Clone(batch)})
		return nil
	})

	body := []byte{0x01}
	_ = b.Enqueue(&OutboundMessage{Encoded: body, Priority: wire.QoSPriorityData, Reliable: true})
	_ = b.FlushAll()
	_ = b.Enqueue(&OutboundMessage{Encoded: body, Priority: wire.QoSPriorityData, Reliable: true})
	_ = b.FlushAll()

	if len(captured) != 2 {
		t.Fatalf("expected 2 flushes, got %d", len(captured))
	}
	if sn := mustReadFrameSN(t, captured[0].bytes); sn != mask {
		t.Errorf("first seq_num = %d, want %d", sn, mask)
	}
	if sn := mustReadFrameSN(t, captured[1].bytes); sn != 0 {
		t.Errorf("second seq_num = %d, want wrap to 0", sn)
	}
}

// TestBatcherLanesIndependent: two priorities on the same reliability
// produce two separate FRAMEs, each with its own seq_num.
func TestBatcherLanesIndependent(t *testing.T) {
	b, out := newCapturingBatcher(t, 1024, true)

	_ = b.Enqueue(&OutboundMessage{Encoded: []byte{1}, Priority: wire.QoSPriorityDataHigh, Reliable: true})
	_ = b.Enqueue(&OutboundMessage{Encoded: []byte{2}, Priority: wire.QoSPriorityDataLow, Reliable: true})
	_ = b.FlushAll()

	if len(*out) != 2 {
		t.Fatalf("expected 2 FRAMEs (one per lane), got %d", len(*out))
	}
	// Both lanes use the same initial SN (100) because each lane is
	// independent; they don't share a counter.
	sn0 := mustReadFrameSN(t, (*out)[0].bytes)
	sn1 := mustReadFrameSN(t, (*out)[1].bytes)
	if sn0 != 100 || sn1 != 100 {
		t.Errorf("per-lane initial SN: got %d %d, want both 100", sn0, sn1)
	}
}

// TestBatcherOverflowSplits: a message that doesn't fit in the open FRAME
// triggers a flush and starts a new batch.
//
// Sizes are tuned so each 40-byte message fits alone (≤ batchSize-fragmentOverhead
// so it doesn't trigger fragmentation) but two together overflow.
func TestBatcherOverflowSplits(t *testing.T) {
	b, out := newCapturingBatcher(t, 64, true)

	body := make([]byte, 40)
	for range 3 {
		if err := b.Enqueue(&OutboundMessage{Encoded: body, Priority: wire.QoSPriorityData, Reliable: true}); err != nil {
			t.Fatal(err)
		}
	}
	_ = b.FlushAll()

	if len(*out) != 3 {
		t.Errorf("expected 3 flushes, got %d", len(*out))
	}
}

// TestBatcherExpressImmediate: an express message flushes prior content
// and emits the express message in its own FRAME.
func TestBatcherExpressImmediate(t *testing.T) {
	b, out := newCapturingBatcher(t, 1024, true)

	_ = b.Enqueue(&OutboundMessage{Encoded: []byte{0x10}, Priority: wire.QoSPriorityData, Reliable: true})
	// Next message is express → two flushes: the pending one, then itself.
	_ = b.Enqueue(&OutboundMessage{Encoded: []byte{0x20}, Priority: wire.QoSPriorityData, Reliable: true, Express: true})

	if len(*out) != 2 {
		t.Fatalf("expected 2 flushes after express, got %d", len(*out))
	}
}

// A FlushAll message follows what is pending on other lanes; a plain
// express one flushes only its own lane.
func TestBatcherFlushAllWritesOtherLanesFirst(t *testing.T) {
	b, out := newCapturingBatcher(t, 1024, true)
	_ = b.Enqueue(&OutboundMessage{Encoded: []byte{0x10}, Priority: wire.QoSPriorityData})
	_ = b.Enqueue(&OutboundMessage{Encoded: []byte{0x20}, Priority: wire.QoSPriorityControl, Reliable: true, Express: true, FlushAll: true})

	if len(*out) != 2 {
		t.Fatalf("expected 2 flushes, got %d", len(*out))
	}
	for i, want := range []byte{0x10, 0x20} {
		batch := (*out)[i].bytes
		if got := batch[len(batch)-1]; got != want {
			t.Errorf("batch %d ends with %#x, want %#x", i, got, want)
		}
	}
}

// TestBatcherNoQoSExtension: when AttachQoS=false, the FRAME header has Z=0
// and the batch lacks the QoS extension bytes.
func TestBatcherNoQoSExtension(t *testing.T) {
	b, out := newCapturingBatcher(t, 256, false)

	_ = b.Enqueue(&OutboundMessage{Encoded: []byte{0xFF}, Priority: wire.QoSPriorityData, Reliable: true})
	_ = b.FlushAll()

	if len(*out) != 1 {
		t.Fatalf("expected 1 flush, got %d", len(*out))
	}
	r := codec.NewReader((*out)[0].bytes)
	h, _ := r.DecodeHeader()
	if h.Z {
		t.Error("Z should be 0 when QoS ext disabled")
	}
}

func mustReadFrameSN(t *testing.T, batch []byte) uint64 {
	t.Helper()
	r := codec.NewReader(batch)
	if _, err := r.DecodeHeader(); err != nil {
		t.Fatal(err)
	}
	sn, err := r.DecodeZ64()
	if err != nil {
		t.Fatal(err)
	}
	return sn
}

// TestBatcherWithoutQoSSharesDataLane: without QoS the peer has one
// sequence-number space per reliability, so messages of any priority,
// fragmented or not, must share the Data lane of their reliability.
func TestBatcherWithoutQoSSharesDataLane(t *testing.T) {
	b, out := newCapturingBatcher(t, 64, false)
	var stats TrafficStats
	b.SetStats(&stats)

	msgs := []*OutboundMessage{
		{Encoded: []byte{0x01}, Priority: wire.QoSPriorityRealTime, Reliable: true, Express: true},
		{Encoded: []byte{0x01}, Priority: wire.QoSPriorityBackground, Reliable: true, Express: true},
		{Encoded: []byte{0x01}, Priority: wire.QoSPriorityRealTime, Express: true},       // best-effort
		{Encoded: make([]byte, 200), Priority: wire.QoSPriorityRealTime, Reliable: true}, // fragmented
		// After the fragments, so a seq_num they used is not reused.
		{Encoded: []byte{0x01}, Priority: wire.QoSPriorityBackground, Reliable: true, Express: true},
	}
	for _, m := range msgs {
		if err := b.Enqueue(m); err != nil {
			t.Fatal(err)
		}
	}
	var reliable, bestEffort []uint64
	fragments := 0
	for _, c := range *out {
		h, err := codec.NewReader(c.bytes).DecodeHeader()
		if err != nil {
			t.Fatal(err)
		}
		if h.ID == wire.IDTransportFragment {
			fragments++
		}
		if h.F1 {
			reliable = append(reliable, mustReadFrameSN(t, c.bytes))
		} else {
			bestEffort = append(bestEffort, mustReadFrameSN(t, c.bytes))
		}
	}
	if fragments < 2 {
		t.Fatalf("got %d FRAGMENTs, want the large message split", fragments)
	}
	for i := 1; i < len(reliable); i++ {
		if reliable[i] != reliable[i-1]+1 {
			t.Errorf("reliable seq_nums %v, want one consecutive sequence", reliable)
			break
		}
	}
	if len(bestEffort) != 1 || bestEffort[0] != 100 {
		t.Errorf("best-effort seq_nums %v, want [100]: a sequence of its own", bestEffort)
	}
	if got := stats.Snapshot().Priorities[wire.QoSPriorityData].TxMessages; got != 5 {
		t.Errorf("Data TxMessages = %d, want all 5 messages counted as Data", got)
	}
}
