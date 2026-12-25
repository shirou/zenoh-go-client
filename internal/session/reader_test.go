package session

import (
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// The reference transport packs several FRAMEs (and other transport
// messages) into one batch: a new FRAME header is opened mid-batch whenever
// the reliability or priority of the next message differs, and KEEPALIVE may
// trail the data. The reader must dispatch every network message, treating
// the first non-network header byte as the frame boundary.
func TestProcessBatchMultipleFramesPerBatch(t *testing.T) {
	w := codec.NewWriter(64)

	// Reliable FRAME carrying one RESPONSE_FINAL.
	if err := (&wire.Frame{Reliable: true, SeqNum: 10}).EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	if err := (&wire.ResponseFinal{RequestID: 1}).EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	// Best-effort FRAME carrying two more.
	if err := (&wire.Frame{Reliable: false, SeqNum: 20}).EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	if err := (&wire.ResponseFinal{RequestID: 2}).EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	if err := (&wire.ResponseFinal{RequestID: 3}).EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	// Trailing KEEPALIVE in the same batch.
	if err := (&wire.KeepAlive{}).EncodeTo(w); err != nil {
		t.Fatal(err)
	}

	cfg, got := recordRequestIDs()
	if err := processBatch(cfg, w.Bytes()); err != nil {
		t.Fatalf("processBatch: %v", err)
	}
	if want := []uint32{1, 2, 3}; !slices.Equal(*got, want) {
		t.Errorf("dispatched request ids = %v, want %v", *got, want)
	}
}

// A reassembled body holds nothing but network messages, so a transport
// header in it is corruption, not the end of a FRAME.
func TestProcessBatchRejectsTransportMessageInFragment(t *testing.T) {
	body := codec.NewWriter(16)
	if err := (&wire.ResponseFinal{RequestID: 1}).EncodeTo(body); err != nil {
		t.Fatal(err)
	}
	if err := (&wire.KeepAlive{}).EncodeTo(body); err != nil {
		t.Fatal(err)
	}
	w := codec.NewWriter(64)
	if err := (&wire.Fragment{Reliable: true, SeqNum: 1, Body: body.Bytes()}).EncodeTo(w); err != nil {
		t.Fatal(err)
	}

	cfg, got := recordRequestIDs()
	if err := processBatch(cfg, w.Bytes()); err == nil {
		t.Error("processBatch accepted a KEEPALIVE inside a reassembled body")
	}
	if want := []uint32{1}; !slices.Equal(*got, want) {
		t.Errorf("dispatched request ids = %v, want %v", *got, want)
	}
}

// recordRequestIDs returns a reader config that accepts RESPONSE_FINAL
// messages only, and the request ids it has dispatched.
func recordRequestIDs() (ReaderConfig, *[]uint32) {
	got := new([]uint32)
	return ReaderConfig{
		Reassembler:    transport.NewReassembler(1<<20, 0),
		Logger:         slog.Default(),
		LastRecvUnixMs: &atomic.Int64{},
		Dispatch: func(h codec.Header, r *codec.Reader) error {
			rf, err := wire.DecodeResponseFinal(r, h)
			if err != nil {
				return err
			}
			*got = append(*got, rf.RequestID)
			return nil
		},
	}, got
}

// batchLink delivers one batch and then EOF.
type batchLink struct {
	link.Link
	batch []byte
	reads int
}

func (l *batchLink) ReadBatch(buf []byte) (int, error) {
	l.reads++
	if l.reads > 1 {
		return 0, io.EOF
	}
	return copy(buf, l.batch), nil
}

// TestStreamSkipsRestOfTooLargeMessage: what follows the fragment that exceeds
// the limit is not taken for a message, and the next message arrives.
func TestStreamSkipsRestOfTooLargeMessage(t *testing.T) {
	fragment := func(sn uint64, more bool, body []byte) []byte {
		b, err := codec.EncodeToBytes(&wire.Fragment{Reliable: true, More: more, SeqNum: sn, Body: body})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	message := func(id uint32) []byte {
		b, err := codec.EncodeToBytes(&wire.ResponseFinal{RequestID: id})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	cfg, got := recordRequestIDs()
	cfg.Reassembler = transport.NewReassembler(8, 0)
	for i, b := range [][]byte{
		fragment(1, true, make([]byte, 9)),
		fragment(2, true, make([]byte, 1)),
		fragment(3, false, message(9)),
		fragment(4, false, message(1)),
	} {
		if err := processBatch(cfg, b); err != nil {
			t.Errorf("batch %d: %v", i, err)
		}
	}
	if !slices.Equal(*got, []uint32{1}) {
		t.Errorf("dispatched %v, want [1]", *got)
	}
}

// A datagram link survives a malformed batch, but not a peer that exceeds a
// limit.
func TestReaderEndsDatagramLinkOverLimit(t *testing.T) {
	w := codec.NewWriter(16)
	if err := (&wire.Frame{Reliable: true, SeqNum: 1}).EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	if err := (&wire.ResponseFinal{RequestID: 1}).EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	for err, reads := range map[error]int{
		errors.New("malformed"): 2,
		errTooManyInterests:     1,
		errTooManyAggregates:    1,
	} {
		cfg, _ := recordRequestIDs()
		l := &batchLink{batch: w.Bytes()}
		cfg.Link = l
		cfg.Order = transport.NewLaneOrder(1, 1<<28-1)
		cfg.Dispatch = func(codec.Header, *codec.Reader) error { return err }
		readerLoop(cfg, nil)
		if l.reads != reads {
			t.Errorf("%v: %d reads, want %d", err, l.reads, reads)
		}
	}
}
