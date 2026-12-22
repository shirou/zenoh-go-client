package transport

import (
	"bytes"
	"sync"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

func newCapturingBatcher(t *testing.T, batchSize int, attachQoS bool) (*Batcher, *[][]byte) {
	t.Helper()
	var captured [][]byte
	b := NewBatcher(batchSize, attachQoS, 100, 0, func(batch []byte) error {
		captured = append(captured, bytes.Clone(batch))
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
	r := codec.NewReader((*out)[0])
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
	sn1 := mustReadFrameSN(t, (*out)[0])
	sn2 := mustReadFrameSN(t, (*out)[1])
	if sn2 != sn1+1 {
		t.Errorf("seq_num: %d then %d, want increment by exactly 1", sn1, sn2)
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

// TestBatcherNoQoSExtension: when AttachQoS=false, the FRAME header has Z=0
// and the batch lacks the QoS extension bytes.
func TestBatcherNoQoSExtension(t *testing.T) {
	b, out := newCapturingBatcher(t, 256, false)

	_ = b.Enqueue(&OutboundMessage{Encoded: []byte{0xFF}, Priority: wire.QoSPriorityData, Reliable: true})
	_ = b.FlushAll()

	if len(*out) != 1 {
		t.Fatalf("expected 1 flush, got %d", len(*out))
	}
	r := codec.NewReader((*out)[0])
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
		h, err := codec.NewReader(c).DecodeHeader()
		if err != nil {
			t.Fatal(err)
		}
		if h.ID == wire.IDTransportFragment {
			fragments++
		}
		if h.F1 {
			reliable = append(reliable, mustReadFrameSN(t, c))
		} else {
			bestEffort = append(bestEffort, mustReadFrameSN(t, c))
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

// TestBatcherConcurrentLargePayloads: several goroutines enqueue oversize
// messages on each of a few priorities at the same time. The fragments of
// one message must reach the sink without another message of the same lane
// between them, so reassembling the batches must yield every payload.
func TestBatcherConcurrentLargePayloads(t *testing.T) {
	const (
		sendersPerLane = 4
		payloadSize    = 16 * 1024
		batchSize      = 1024
	)
	priorities := []wire.QoSPriority{wire.QoSPriorityData, wire.QoSPriorityInteractiveHigh}

	var mu sync.Mutex
	var batches [][]byte
	b := NewBatcher(batchSize, true, 0, 0, func(batch []byte) error {
		mu.Lock()
		defer mu.Unlock()
		batches = append(batches, bytes.Clone(batch))
		return nil
	})

	// The first two bytes of each payload identify its lane and sender.
	payload := func(p wire.QoSPriority, sender int) []byte {
		return bytes.Repeat([]byte{byte(p), byte(sender)}, payloadSize/2)
	}
	var wg sync.WaitGroup
	for _, p := range priorities {
		for sender := range sendersPerLane {
			wg.Go(func() {
				if err := b.Enqueue(&OutboundMessage{
					Encoded:  payload(p, sender),
					Priority: p,
					Reliable: true,
				}); err != nil {
					t.Errorf("Enqueue priority %d sender %d: %v", p, sender, err)
				}
			})
		}
	}
	wg.Wait()

	r := NewReassembler(payloadSize*2, 0)
	completed := map[[2]byte]bool{}
	for _, batch := range batches {
		rd := codec.NewReader(batch)
		h, err := rd.DecodeHeader()
		if err != nil {
			t.Fatalf("decode batch header: %v", err)
		}
		if h.ID != wire.IDTransportFragment {
			t.Fatalf("expected FRAGMENT, got id=%#x", h.ID)
		}
		frag, err := wire.DecodeFragment(rd, h)
		if err != nil {
			t.Fatalf("decode FRAGMENT: %v", err)
		}
		lane := LaneKey{
			Priority: LanePriorityFromExts(frag.Extensions),
			Reliable: frag.Reliable,
		}
		out, err := r.Push(lane, frag.SeqNum, frag.More, frag.Body)
		if err != nil {
			t.Fatalf("reassemble priority=%d sn=%d: %v", lane.Priority, frag.SeqNum, err)
		}
		if out == nil {
			continue
		}
		if out[0] != lane.Priority || !bytes.Equal(out, payload(wire.QoSPriority(lane.Priority), int(out[1]))) {
			t.Errorf("priority %d: reassembled %d bytes that match no message sent on it", lane.Priority, len(out))
		}
		completed[[2]byte{out[0], out[1]}] = true
	}
	if want := len(priorities) * sendersPerLane; len(completed) != want {
		t.Errorf("reassembled %d distinct messages, want %d", len(completed), want)
	}
}
