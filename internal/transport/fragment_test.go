package transport

import (
	"bytes"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/wire"
)

// TestFragmentReassembleRoundtrip: fragment a 3 KB message into ~512-byte
// chunks, feed each fragment to the reassembler, and verify we recover the
// original bytes.
func TestFragmentReassembleRoundtrip(t *testing.T) {
	const total = 3 * 1024
	msg := make([]byte, total)
	for i := range msg {
		msg[i] = byte(i * 7)
	}

	frag := &Fragmenter{MaxBodySize: 512}
	reassembler := NewReassembler(1<<20, 0)
	lane := LaneKey{Priority: uint8(wire.QoSPriorityData), Reliable: true}

	var completed []byte
	nextSN, err := frag.Fragment(msg, true, 100, nil, func(f *wire.Fragment) error {
		out, err := reassembler.Push(lane, f.SeqNum, f.More, f.Body)
		if err != nil {
			return err
		}
		if out != nil {
			completed = out
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(completed, msg) {
		t.Errorf("roundtrip mismatch: completed len=%d, want %d", len(completed), total)
	}
	// ceil(3072 / (512-16)) = ceil(6.21) = 7 fragments; next SN = 107.
	expectedNext := uint64(100 + 7)
	if nextSN != expectedNext {
		t.Errorf("nextSN = %d, want %d", nextSN, expectedNext)
	}
}

// TestFragmentSingleChunk: message smaller than MaxBodySize still produces
// one FRAGMENT with More=false.
func TestFragmentSingleChunk(t *testing.T) {
	frag := &Fragmenter{MaxBodySize: 1024}
	msg := []byte("tiny")
	var count int
	_, err := frag.Fragment(msg, true, 0, nil, func(f *wire.Fragment) error {
		count++
		if f.More {
			t.Error("single chunk should have More=false")
		}
		if !bytes.Equal(f.Body, msg) {
			t.Error("body mismatch")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("expected 1 fragment, got %d", count)
	}
}
