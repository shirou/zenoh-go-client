package session

import (
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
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
