package session

import (
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/session/handshake"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// TestProcessBatchDatagramLoss feeds batches that were lost, repeated or
// reordered on the way. Each fragmented message is one RESPONSE_FINAL split
// into its first byte and the rest.
func TestProcessBatchDatagramLoss(t *testing.T) {
	const snMask = 0xff
	encode := func(msgs ...codec.Encoder) []byte {
		w := codec.NewWriter(64)
		for _, m := range msgs {
			if err := m.EncodeTo(w); err != nil {
				t.Fatal(err)
			}
		}
		return w.Bytes()
	}
	frame := func(sn uint64, id uint32) []byte {
		return encode(&wire.Frame{Reliable: true, SeqNum: sn}, &wire.ResponseFinal{RequestID: id})
	}
	first := func(sn uint64, id uint32) []byte {
		body := encode(&wire.ResponseFinal{RequestID: id})
		return encode(&wire.Fragment{Reliable: true, More: true, SeqNum: sn, Body: body[:1]})
	}
	part := func(sn uint64, size int) []byte {
		return encode(&wire.Fragment{Reliable: true, More: true, SeqNum: sn, Body: make([]byte, size)})
	}
	last := func(sn uint64, id uint32) []byte {
		body := encode(&wire.ResponseFinal{RequestID: id})
		return encode(&wire.Fragment{Reliable: true, SeqNum: sn, Body: body[1:]})
	}

	for _, tc := range []struct {
		name    string
		batches [][]byte
		want    []uint32
	}{
		{"in order across the wrap", [][]byte{frame(254, 1), first(255, 2), last(0, 2), frame(1, 3)}, []uint32{1, 2, 3}},
		{"repeated and late frames", [][]byte{frame(254, 1), frame(254, 1), frame(1, 2), frame(0, 9)}, []uint32{1, 2}},
		// Reassembly stops at 8 bytes here.
		{"message too large", [][]byte{part(254, 8), part(255, 1), last(0, 9), first(1, 2), last(2, 2)}, []uint32{2}},
		{"first batch late", [][]byte{frame(255, 1), frame(254, 9)}, []uint32{1}},
		{"start of a message lost", [][]byte{frame(254, 1), last(0, 9), first(1, 2), last(2, 2)}, []uint32{1, 2}},
		{"end of a message lost", [][]byte{first(254, 9), frame(0, 1), first(1, 2), last(2, 2)}, []uint32{1, 2}},
		// The second message is lost too, since its first fragment might
		// as well continue the message before.
		{"end lost before a fragment", [][]byte{first(254, 9), first(0, 9), last(1, 9), first(2, 1), last(3, 1)}, []uint32{1}},
		{"frame lost before a fragment that is not the last", [][]byte{first(255, 9), frame(1, 1), first(2, 2), last(3, 2)}, []uint32{1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, got := recordRequestIDs()
			cfg.Order = transport.NewLaneOrder(254, snMask)
			cfg.Reassembler = transport.NewReassembler(8, snMask)
			for i, b := range tc.batches {
				if err := processBatch(cfg, b); err != nil {
					t.Errorf("batch %d: %v", i, err)
				}
			}
			if !slices.Equal(*got, tc.want) {
				t.Errorf("dispatched %v, want %v", *got, tc.want)
			}
		})
	}
}

// datagramPipe is a DatagramLink whose peer is the test.
type datagramPipe struct {
	in        chan []byte
	out       chan []byte
	closed    chan struct{}
	closeOnce sync.Once

	failWrites atomic.Bool
}

func (p *datagramPipe) ReadBatch(buf []byte) (int, error) {
	select {
	case d := <-p.in:
		return copy(buf, d), nil
	case <-p.closed:
		return 0, net.ErrClosed
	}
}

func (p *datagramPipe) WriteBatch(b []byte) error {
	if p.failWrites.Load() {
		return errors.New("write failed")
	}
	p.out <- slices.Clone(b)
	return nil
}

func (p *datagramPipe) Close() error {
	p.closeOnce.Do(func() { close(p.closed) })
	return nil
}

func (p *datagramPipe) RemoteLocator() locator.Locator { return locator.Locator{} }
func (p *datagramPipe) LocalAddress() string           { return "" }
func (p *datagramPipe) DatagramMTU() int               { return 1024 }

// TestDatagramLinkLifetime: datagrams that make no sense do not end the link,
// whereas a CLOSE or a failed write does. The side that closes says so once,
// and is not answered.
func TestDatagramLinkLifetime(t *testing.T) {
	encode := func(m codec.Encoder) []byte {
		b, err := codec.EncodeToBytes(m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	closeMsg := encode(&wire.Close{Reason: wire.CloseReasonGeneric})
	for _, compression := range []bool{false, true} {
		for _, end := range []string{"peer closes", "shutdown", "graceful shutdown", "write fails"} {
			t.Run(fmt.Sprintf("%s compression=%t", end, compression), func(t *testing.T) {
				p := &datagramPipe{in: make(chan []byte), out: make(chan []byte, 4), closed: make(chan struct{})}
				got := make(chan uint32, 1)
				s := New(WithMultiRuntime())
				rt, err := s.Run(RunConfig{
					Link: p,
					Result: &handshake.Result{
						NegotiatedBatchSize:  1024,
						NegotiatedResolution: wire.DefaultResolution,
						PeerInitialSN:        5,
						CompressionEnabled:   compression,
					},
					Dispatch: func(*Runtime) transport.InboundDispatch {
						return func(h codec.Header, r *codec.Reader) error {
							rf, err := wire.DecodeResponseFinal(r, h)
							if err == nil {
								got <- rf.RequestID
							}
							return err
						}
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer rt.Shutdown()
				s.RegisterRuntime([]byte{9}, rt)
				send := func(b []byte) {
					t.Helper()
					select {
					case p.in <- b:
					case <-time.After(3 * time.Second):
						t.Fatal("nobody reads the link any more")
					}
				}
				frame := func(b []byte) []byte {
					if compression {
						return transport.UncompressedBatch(b)
					}
					return b
				}

				if compression {
					send([]byte{1, 0xff, 0xff, 0xff}) // not LZ4
				}
				send(frame([]byte{0xff, 0xff})) // not a transport message
				w := codec.NewWriter(16)
				for _, m := range []codec.Encoder{&wire.Frame{Reliable: true, SeqNum: 5}, &wire.ResponseFinal{RequestID: 7}} {
					if err := m.EncodeTo(w); err != nil {
						t.Fatal(err)
					}
				}
				send(frame(w.Bytes()))
				select {
				case id := <-got:
					if id != 7 {
						t.Errorf("request ID = %d, want 7", id)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("the frame after the bad datagrams was not dispatched")
				}

				want := [][]byte{frame(closeMsg)}
				switch end {
				case "peer closes":
					send(frame(closeMsg))
					want = nil
				case "shutdown":
					rt.Shutdown()
				case "graceful shutdown":
					s.BroadcastFarewellClose()
					rt.GracefulShutdown(3 * time.Second)
				case "write fails":
					p.failWrites.Store(true)
					rt.OutQ <- transport.OutboundItem{NetworkMsg: &transport.OutboundMessage{
						Encoded: []byte{0}, Reliable: true,
					}}
					want = nil
				}
				select {
				case <-rt.Done():
				case <-time.After(3 * time.Second):
					t.Fatal("the link did not end")
				}
				close(p.out)
				var sent [][]byte
				for b := range p.out {
					sent = append(sent, b)
				}
				if !reflect.DeepEqual(sent, want) {
					t.Errorf("sent % x, want % x", sent, want)
				}
			})
		}
	}
}
