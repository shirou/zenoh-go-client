package session

import (
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/session/handshake"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// TestBroadcastFarewellClose: a graceful close tells every live peer that
// the whole session is going away (Session flag set).
func TestBroadcastFarewellClose(t *testing.T) {
	s := New()
	queues := []chan transport.OutboundItem{
		make(chan transport.OutboundItem, 1), // farewellTo never blocks
		make(chan transport.OutboundItem, 1),
	}
	for i, q := range queues {
		s.RegisterRuntime([]byte{byte(i + 1)}, &Runtime{OutQ: q, LinkClosed: make(chan struct{})})
	}

	s.BroadcastFarewellClose()

	for i, q := range queues {
		var item transport.OutboundItem
		select {
		case item = <-q:
		default:
			t.Fatalf("link %d: no CLOSE queued", i)
		}
		r := codec.NewReader(item.RawBatch)
		h, err := r.DecodeHeader()
		if err != nil {
			t.Fatal(err)
		}
		if h.ID != wire.IDTransportClose {
			t.Fatalf("link %d: queued message ID = %#x, want CLOSE", i, h.ID)
		}
		cl, err := wire.DecodeClose(r, h)
		if err != nil {
			t.Fatal(err)
		}
		if !cl.Session || cl.Reason != wire.CloseReasonGeneric {
			t.Errorf("link %d: CLOSE = {Session:%v Reason:%#x}, want {Session:true Reason:%#x}",
				i, cl.Session, cl.Reason, wire.CloseReasonGeneric)
		}
	}
}

// TestBroadcastFarewellCloseSkipsClosedLink: a link whose reader already
// exited gets no CLOSE, even when its queue has room.
func TestBroadcastFarewellCloseSkipsClosedLink(t *testing.T) {
	// select picks at random between a ready send and a closed
	// LinkClosed, so one call would let a missing LinkClosed check pass
	// about half the time; repeating it makes that vanishingly rare.
	const rounds = 32
	s := New()
	q := make(chan transport.OutboundItem, rounds)
	closed := make(chan struct{})
	close(closed)
	s.RegisterRuntime([]byte{0x01}, &Runtime{OutQ: q, LinkClosed: closed})

	for range rounds {
		s.BroadcastFarewellClose()
	}

	if len(q) != 0 {
		t.Errorf("%d CLOSEs queued on a closed link", len(q))
	}
}

// TestBroadcastFollowsReplacedLink: a message meant for a link that has been
// retired since the snapshot was taken goes to its replacement instead.
func TestBroadcastFollowsReplacedLink(t *testing.T) {
	const rounds = 32 // a select picks at random
	s := New(WithMultiRuntime())
	newLink := func(retired chan struct{}) (*Runtime, chan transport.OutboundItem) {
		q := make(chan transport.OutboundItem, rounds)
		return &Runtime{
			OutQ:    q,
			Result:  &handshake.Result{PeerZID: wire.ZenohID{Bytes: []byte{1}}},
			retired: retired,
		}, q
	}
	gone := make(chan struct{})
	close(gone)
	old, oldQ := newLink(gone)
	rt, q := newLink(make(chan struct{}))
	s.RegisterRuntime([]byte{1}, rt)

	for range rounds {
		reached, err := s.broadcast(t.Context(), []*Runtime{old}, putTo(wire.WireExpr{Suffix: "a"}), nil, nil, SendQoS{})
		if err != nil || len(reached) != 1 || reached[0] != rt {
			t.Fatalf("reached %v (%v), want the new link", reached, err)
		}
	}
	if len(oldQ) != 0 || len(q) != rounds {
		t.Errorf("%d messages on the old link and %d on the new one, want 0 and %d", len(oldQ), len(q), rounds)
	}
}

// TestRetireWaitsForSenders: a sender that has found the link in use may queue
// its message after Retire has begun. It is still sent, and before the CLOSE.
func TestRetireWaitsForSenders(t *testing.T) {
	got := make(chan byte, 8)
	_, rt := startClient(t, 60_000, func(peer link.Link) {
		buf := make([]byte, codec.MaxBatchSize)
		for {
			n, err := peer.ReadBatch(buf)
			if err != nil {
				return
			}
			h, _ := codec.NewReader(buf[:n]).DecodeHeader()
			got <- h.ID
			if h.ID == wire.IDTransportClose {
				_ = peer.Close()
			}
		}
	})
	msg, err := codec.EncodeToBytes(putTo(wire.WireExpr{Suffix: "a"}))
	if err != nil {
		t.Fatal(err)
	}

	rt.sendMu.RLock()
	go rt.Retire()
	<-rt.retired
	time.Sleep(20 * time.Millisecond) // for a Retire that does not wait
	rt.OutQ <- SendQoS{}.outbound(msg)
	rt.sendMu.RUnlock()

	<-rt.Done()
	if len(got) != 2 || <-got != wire.IDTransportFrame || <-got != wire.IDTransportClose {
		t.Error("the peer did not get the message and then the CLOSE")
	}
}
