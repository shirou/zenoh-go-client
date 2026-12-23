package session

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/session/handshake"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// addPeer registers a link to the node zid whose queue holds n messages
// and that nothing drains.
func addPeer(s *Session, zid byte, n int) (*Runtime, chan transport.OutboundItem) {
	outQ := make(chan transport.OutboundItem, n)
	rt := &Runtime{
		OutQ:       outQ,
		LinkClosed: make(chan struct{}),
		Result:     &handshake.Result{PeerZID: wire.ZenohID{Bytes: []byte{zid}}},
	}
	s.RegisterRuntime([]byte{zid}, rt)
	return rt, outQ
}

func dataQoS(block, bestEffort bool) SendQoS {
	return SendQoS{QoS: wire.QoS{Priority: wire.QoSPriorityData, DontDrop: block}, BestEffort: bestEffort}
}

var testPush = &wire.Push{KeyExpr: wire.WireExpr{Suffix: "a"}, Body: &wire.PutBody{}}

func TestCongestionDropsDroppableMessages(t *testing.T) {
	for _, tc := range []struct {
		name string
		qos  SendQoS
	}{
		{"drop", dataQoS(false, false)},
		{"best effort with block", dataQoS(true, true)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New()
			_, outQ := addPeer(s, 1, 1)
			for range 2 { // the second finds the queue full
				if err := s.Broadcast(t.Context(), testPush, nil, nil, tc.qos); err != nil {
					t.Fatal(err)
				}
			}
			if got := s.Stats().TxDropped; got != 1 {
				t.Errorf("TxDropped = %d, want 1", got)
			}
			if got := (<-outQ).NetworkMsg.Reliable; got == tc.qos.BestEffort {
				t.Errorf("Reliable = %v with BestEffort = %v", got, tc.qos.BestEffort)
			}
		})
	}
}

// closeSignals are the two ways a link shows that nothing sends any more:
// its reader exited, or its writer did while the reader was still busy.
var closeSignals = map[string]func(*Runtime, chan struct{}){
	"reader exited": func(rt *Runtime, c chan struct{}) { rt.LinkClosed = c },
	"writer exited": func(rt *Runtime, c chan struct{}) { rt.writerDone = c },
}

// A link that is closed takes nothing, though its queue has room. Each send
// is repeated because a select that also sees the room picks at random.
func TestSendOnClosedLinkFails(t *testing.T) {
	for name, setSignal := range closeSignals {
		t.Run(name, func(t *testing.T) {
			const rounds = 32
			s := New()
			rt, outQ := addPeer(s, 1, 3*rounds)
			closed := make(chan struct{})
			close(closed)
			setSignal(rt, closed)
			for range rounds {
				for _, qos := range []SendQoS{dataQoS(false, false), dataQoS(true, false)} {
					if err := s.Broadcast(t.Context(), testPush, nil, nil, qos); !errors.Is(err, ErrConnectionLost) {
						t.Fatalf("Broadcast with DontDrop=%v = %v, want ErrConnectionLost", qos.DontDrop, err)
					}
				}
				if rt.Enqueue(transport.OutboundItem{}) {
					t.Fatal("Enqueue succeeded")
				}
			}
			if len(outQ) != 0 {
				t.Errorf("%d messages queued", len(outQ))
			}
		})
	}
}

// Sends waiting for room in the queue give up when the link closes. If
// they did not, the reader could wait for its own exit.
func TestLinkCloseEndsWaitingSends(t *testing.T) {
	for name, setSignal := range closeSignals {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := New()
				rt, _ := addPeer(s, 1, 0)
				closed := make(chan struct{})
				setSignal(rt, closed)
				broadcast := make(chan error, 1)
				enqueue := make(chan bool, 1)
				go func() { broadcast <- s.Broadcast(t.Context(), testPush, nil, nil, dataQoS(true, false)) }()
				go func() { enqueue <- rt.Enqueue(transport.OutboundItem{}) }()
				synctest.Wait() // both wait for room
				close(closed)
				if err := <-broadcast; !errors.Is(err, ErrConnectionLost) {
					t.Errorf("Broadcast = %v, want ErrConnectionLost", err)
				}
				if <-enqueue {
					t.Error("Enqueue succeeded")
				}
			})
		})
	}
}

func TestCongestionBlocksOtherMessages(t *testing.T) {
	s := New()
	_, outQ := addPeer(s, 1, 1)
	qos := dataQoS(true, false)
	if err := s.Broadcast(t.Context(), testPush, nil, nil, qos); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := s.Broadcast(ctx, testPush, nil, nil, qos); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Broadcast on a full queue = %v, want it to wait for ctx", err)
	}
	sent := make(chan error, 1)
	go func() { sent <- s.Broadcast(t.Context(), testPush, nil, nil, qos) }()
	<-outQ
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if got := s.Stats().TxDropped; got != 0 {
		t.Errorf("TxDropped = %d, want 0", got)
	}
}

func decodeQueued(t *testing.T, item transport.OutboundItem) (codec.Header, *codec.Reader) {
	t.Helper()
	r := codec.NewReader(item.NetworkMsg.Encoded)
	h, err := r.DecodeHeader()
	if err != nil {
		t.Fatal(err)
	}
	return h, r
}

// Peers number their requests independently, so a reply sent to another
// peer than the one that asked could answer an unrelated query there.
func TestRepliesGoToTheRequesterWithTheQuerysQoS(t *testing.T) {
	s := New()
	_, asker := addPeer(s, 1, 4)
	_, other := addPeer(s, 2, 4)
	ke := mustKE(t, "a/b")
	s.RegisterQueryable(1, ke, func(q QueryReceived) {
		res := &wire.Response{RequestID: q.RequestID, KeyExpr: wire.WireExpr{Suffix: "a/b"},
			Body: &wire.ReplyBody{Inner: &wire.PutBody{}}}
		if err := s.SendReply(&q, ke, res, true); err != nil {
			t.Error(err)
		}
		s.FinishQuery(&q)
	}, false, LocalityAny)

	want := wire.QoS{Priority: wire.QoSPriorityRealTime, DontDrop: true}
	feed(t, s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, nil), &wire.Request{
		RequestID: 7, KeyExpr: wire.WireExpr{Suffix: "a/b"},
		Extensions: []codec.Extension{want.Ext()}, Body: &wire.QueryBody{},
	})

	if len(other) != 0 {
		t.Errorf("%d messages went to a peer that did not ask", len(other))
	}
	if len(asker) != 2 {
		t.Fatalf("%d messages queued for the requester, want a reply and a final", len(asker))
	}
	item := <-asker
	h, r := decodeQueued(t, item)
	res, err := wire.DecodeResponse(r, h)
	if err != nil {
		t.Fatal(err)
	}
	wantReply := want
	wantReply.Express = true // asked for by the reply
	if got := wire.FindQoS(res.Extensions); got != wantReply || item.NetworkMsg.Priority != want.Priority {
		t.Errorf("reply QoS = %+v on lane %d, want %+v", got, item.NetworkMsg.Priority, wantReply)
	}
	item = <-asker
	h, r = decodeQueued(t, item)
	rf, err := wire.DecodeResponseFinal(r, h)
	if err != nil {
		t.Fatal(err)
	}
	if got := wire.FindQoS(rf.Extensions); rf.RequestID != 7 || got != want || item.NetworkMsg.Priority != want.Priority {
		t.Errorf("final = %+v with QoS %+v on lane %d", rf, got, item.NetworkMsg.Priority)
	}
}

func isClosed(ch <-chan InboundReply) bool {
	select {
	case _, ok := <-ch:
		return !ok
	default:
		return false
	}
}

func TestGetCompletesWhenEveryResponderIsDone(t *testing.T) {
	request := func(s *Session, id uint32, dest Locality) <-chan InboundReply {
		ch := s.RegisterGet(id, mustKE(t, "a"), false, 1)
		req := &wire.Request{RequestID: id, KeyExpr: wire.WireExpr{Suffix: "a"}, Body: &wire.QueryBody{}}
		if err := s.SendRequest(t.Context(), req, nil, nil, dataQoS(true, false), dest); err != nil {
			t.Fatal(err)
		}
		return ch
	}
	final := func(s *Session, zid byte, id uint32) {
		feed(t, s.NetworkDispatcherForPeer(s.RuntimeFor([]byte{zid})), &wire.ResponseFinal{RequestID: id})
	}

	t.Run("finals of every peer and of this session", func(t *testing.T) {
		s := New()
		addPeer(s, 1, 4)
		addPeer(s, 2, 4)
		ch := request(s, 1, LocalityAny)
		final(s, 1, 1)
		final(s, 1, 1) // a repeated final counts once
		s.DispatchQuery(QueryReceived{RequestID: 1, ParsedKeyExpr: mustKE(t, "a")})
		if isClosed(ch) {
			t.Fatal("the Get ended before the second peer finished")
		}
		final(s, 2, 1)
		if !isClosed(ch) {
			t.Error("the Get is still open after everyone finished")
		}
	})
	t.Run("a peer whose link closed", func(t *testing.T) {
		s := New()
		rt, _ := addPeer(s, 1, 4)
		ch := request(s, 1, LocalityRemote)
		s.UnregisterRuntime([]byte{1}, rt)
		if !isClosed(ch) {
			t.Error("the Get waits for a peer that is gone")
		}
	})
	t.Run("a final that overtakes the bookkeeping", func(t *testing.T) {
		s := New()
		rt, _ := addPeer(s, 1, 4)
		ch := s.RegisterGet(1, mustKE(t, "a"), false, 1)
		final(s, 1, 1)
		if isClosed(ch) {
			t.Fatal("the Get ended before its request was sent")
		}
		s.gets.arm(1, []*Runtime{rt})
		if !isClosed(ch) {
			t.Error("the early final was lost")
		}
	})
	t.Run("a peer that comes back on another link", func(t *testing.T) {
		s := New(WithMultiRuntime())
		old, _ := addPeer(s, 1, 4)
		onOld := request(s, 1, LocalityRemote)
		early := s.RegisterGet(2, mustKE(t, "a"), false, 1)
		addPeer(s, 1, 4)
		onNew := request(s, 3, LocalityRemote)
		s.UnregisterRuntime([]byte{1}, old)
		s.gets.arm(2, []*Runtime{s.RuntimeFor([]byte{1})})
		if !isClosed(onOld) {
			t.Error("the Get waits for the old link")
		}
		if isClosed(early) || isClosed(onNew) {
			t.Error("the end of the old link ended a Get on the new one")
		}
	})
	t.Run("a link that closed before the Get", func(t *testing.T) {
		s := New(WithMultiRuntime())
		closed := make(chan struct{})
		close(closed)
		ch := s.RegisterGet(1, mustKE(t, "a"), false, 1)
		s.gets.arm(1, []*Runtime{{LinkClosed: closed}})
		if !isClosed(ch) {
			t.Error("the Get waits for a closed link")
		}
	})
	t.Run("a request dropped on every link", func(t *testing.T) {
		s := New()
		addPeer(s, 1, 0)
		ch := s.RegisterGet(1, mustKE(t, "a"), false, 1)
		req := &wire.Request{RequestID: 1, KeyExpr: wire.WireExpr{Suffix: "a"}, Body: &wire.QueryBody{}}
		if err := s.SendRequest(t.Context(), req, nil, nil, dataQoS(false, false), LocalityRemote); err != nil {
			t.Fatal(err)
		}
		if !isClosed(ch) {
			t.Error("the Get waits although nobody got the request")
		}
	})
}

func TestUnlimitedGetKeepsEveryReply(t *testing.T) {
	const n = 1000
	s := New()
	ch := s.RegisterGet(1, mustKE(t, "a"), false, -1)
	for range n {
		s.deliverReply(1, InboundReply{ParsedKeyExpr: mustKE(t, "a"), Put: &wire.PutBody{}})
	}
	s.CancelGet(1)
	got := 0
	for range ch {
		got++
	}
	if got != n {
		t.Errorf("read %d replies, want %d", got, n)
	}
}

func TestDispatchHonoursLocalityAndTarget(t *testing.T) {
	s := New()
	ke := mustKE(t, "a")
	var got []string
	for i, o := range []Locality{LocalityAny, LocalitySessionLocal, LocalityRemote} {
		name := []string{"any", "local", "remote"}[i]
		s.RegisterSubscriber(uint32(i), ke, func(PushSample) { got = append(got, name) }, o)
		s.RegisterQueryable(uint32(i), ke, func(QueryReceived) { got = append(got, name) }, o == LocalityAny, o)
	}
	check := func(what string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Errorf("%s reached %v, want %v", what, got, want)
		}
		for _, w := range want {
			found := false
			for _, g := range got {
				found = found || g == w
			}
			if !found {
				t.Errorf("%s reached %v, want %v", what, got, want)
			}
		}
		got = nil
	}
	s.dispatchPush(ke, PushSample{}, true)
	check("a local sample", "any", "local")
	s.dispatchPush(ke, PushSample{}, false)
	check("a remote sample", "any", "remote")
	s.dispatchQuery(QueryReceived{ParsedKeyExpr: ke})
	check("a local query", "any", "local")
	s.dispatchQuery(QueryReceived{ParsedKeyExpr: ke, Requester: "x"})
	check("a remote query", "any", "remote")
	s.dispatchQuery(QueryReceived{ParsedKeyExpr: ke, Target: wire.QueryTargetAllComplete})
	check("a query for complete queryables", "any")

	s.forEachSubscriber(func(id uint32, _ keyexpr.KeyExpr) { got = append(got, []string{"any", "local", "remote"}[id]) })
	check("the subscriber replay", "any", "remote")
	s.forEachQueryable(func(id uint32, _ keyexpr.KeyExpr, _ bool) { got = append(got, []string{"any", "local", "remote"}[id]) })
	check("the queryable replay", "any", "remote")
}

// Peers may leave at any time, so losing the only link is an error for a
// client but not for a peer.
func TestBroadcastOnLostLink(t *testing.T) {
	for _, tc := range []struct {
		opts []Option
		want error
	}{
		{nil, ErrConnectionLost},
		{[]Option{WithMultiRuntime()}, nil},
	} {
		s := New(tc.opts...)
		rt, _ := addPeer(s, 1, 0)
		closed := make(chan struct{})
		close(closed)
		rt.LinkClosed = closed
		if err := s.Broadcast(t.Context(), testPush, nil, nil, dataQoS(true, false)); !errors.Is(err, tc.want) {
			t.Errorf("Broadcast = %v, want %v", err, tc.want)
		}
	}
}
