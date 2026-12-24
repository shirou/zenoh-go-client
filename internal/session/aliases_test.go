package session

import (
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/session/handshake"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

func feed(t *testing.T, d transport.InboundDispatch, msg codec.Encoder) {
	t.Helper()
	_, r, h := encodeToBuffer(t, msg)
	if err := d(h, r); err != nil {
		t.Fatal(err)
	}
}

func putTo(we wire.WireExpr) *wire.Push {
	return &wire.Push{KeyExpr: we, Body: &wire.PutBody{Payload: []byte("x")}}
}

func subscribeAll(t *testing.T, s *Session) <-chan string {
	t.Helper()
	got := make(chan string, 8)
	s.RegisterSubscriber(1, mustKE(t, "**"), func(p PushSample) { got <- p.KeyExpr }, LocalityAny)
	return got
}

func expectKeys(t *testing.T, got <-chan string, want ...string) {
	t.Helper()
	for _, w := range want {
		select {
		case k := <-got:
			if k != w {
				t.Errorf("delivered key %q, want %q", k, w)
			}
		default:
			t.Fatalf("no sample delivered, want %q", w)
		}
	}
	select {
	case k := <-got:
		t.Errorf("unexpected extra sample on %q", k)
	default:
	}
}

// Two peers pick their ExprIds independently, so the same id from two
// links must resolve to each link's own key.
func TestRemoteAliasesArePerLink(t *testing.T) {
	s := New()
	got := subscribeAll(t, s)
	a := s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, nil)
	b := s.networkDispatcher(wire.ZenohID{Bytes: []byte{2}}, nil)
	feed(t, a, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 1, Suffix: "from/a"}})
	feed(t, b, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 1, Suffix: "from/b"}})

	sender := wire.WireExpr{Scope: 1, Mapping: true}
	feed(t, a, putTo(sender))
	feed(t, b, putTo(sender))
	expectKeys(t, got, "from/a", "from/b")
}

// Multicast peers also pick ids independently, and a peer that comes back
// after its lease expired gets a new dispatcher, with an empty table.
func TestMulticastAliasesArePerPeer(t *testing.T) {
	s := New()
	got := subscribeAll(t, s)
	zidA := wire.ZenohID{Bytes: []byte{1}}
	a := s.multicastDispatcherForPeer(zidA)
	b := s.multicastDispatcherForPeer(wire.ZenohID{Bytes: []byte{2}})
	feed(t, a, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 1, Suffix: "from/a"}})
	feed(t, b, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 1, Suffix: "from/b"}})
	sender := wire.WireExpr{Scope: 1, Mapping: true}
	feed(t, a, putTo(sender))
	feed(t, b, putTo(sender))
	expectKeys(t, got, "from/a", "from/b")

	feed(t, s.multicastDispatcherForPeer(zidA), putTo(sender))
	expectKeys(t, got)
}

// A D_KEYEXPR scope is in the receiver's mapping (D_KEYEXPR has no M
// flag), and its key is resolved at declare time: U_KEYEXPR of the scope
// leaves it intact, and U_KEYEXPR removes only the id it names.
func TestRemoteAliasScopedDeclare(t *testing.T) {
	s := New()
	got := subscribeAll(t, s)
	d := s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, nil)
	own, _ := s.AcquireLocalAlias("ours")
	feed(t, d, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: own.ID, Suffix: "theirs"}})
	feed(t, d, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 9, Scope: own.ID, Suffix: "/leaf"}})
	feed(t, d, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 10, Scope: 77, Suffix: "unknown"}})
	feed(t, d, putTo(wire.WireExpr{Scope: 9, Mapping: true}))
	feed(t, d, putTo(wire.WireExpr{Scope: 10, Mapping: true}))
	expectKeys(t, got, "ours/leaf")

	feed(t, d, &wire.Declare{Body: &wire.UndeclareKeyExpr{ExprID: own.ID}})
	feed(t, d, putTo(wire.WireExpr{Scope: own.ID, Mapping: true}))
	feed(t, d, putTo(wire.WireExpr{Scope: 9, Mapping: true}))
	expectKeys(t, got, "ours/leaf")
}

// A key that is no valid key expression costs its own message only.
func TestUnsupportedKeyIsSkipped(t *testing.T) {
	s := New()
	got := subscribeAll(t, s)
	d := s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, nil)
	feed(t, d, putTo(wire.WireExpr{Suffix: "a//b"}))
	feed(t, d, putTo(wire.WireExpr{Suffix: "a/b"}))
	expectKeys(t, got, "a/b")
}

// REQUEST goes through the same alias table as PUSH.
func TestRequestResolvesRemoteAlias(t *testing.T) {
	s := New()
	got := make(chan QueryReceived, 1)
	s.RegisterQueryable(1, mustKE(t, "**"), func(q QueryReceived) { got <- q }, false, LocalityAny)
	d := s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, nil)
	feed(t, d, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 7, Suffix: "demo/q"}})
	feed(t, d, &wire.Request{RequestID: 3, KeyExpr: wire.WireExpr{Scope: 7, Mapping: true}, Body: &wire.QueryBody{}})
	select {
	case q := <-got:
		if q.KeyExpr != "demo/q" {
			t.Errorf("query key %q, want demo/q", q.KeyExpr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach the queryable")
	}
}

// A clear M flag names the receiver's mapping: zenohd refers to a key we
// declared by our own id.
func TestReceiverMappingUsesOwnAliases(t *testing.T) {
	s := New()
	got := subscribeAll(t, s)
	d := s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, nil)
	own, _ := s.AcquireLocalAlias("ours/key")
	feed(t, d, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: own.ID, Suffix: "theirs/key"}})

	feed(t, d, putTo(wire.WireExpr{Scope: own.ID, Suffix: "/sub"}))
	feed(t, d, putTo(wire.WireExpr{Scope: own.ID, Mapping: true}))
	expectKeys(t, got, "ours/key/sub", "theirs/key")

	// zenohd may still name the key by the id until it sees our
	// U_KEYEXPR, so it resolves until the id is given to another key.
	s.ReleaseLocalAlias(own)
	s.FreeLocalAlias(own)
	feed(t, d, putTo(wire.WireExpr{Scope: own.ID}))
	s.localAliases.last = own.ID - 1
	if next, _ := s.AcquireLocalAlias("next/key"); next.ID != own.ID {
		t.Fatalf("reacquired id %d, want %d", next.ID, own.ID)
	}
	feed(t, d, putTo(wire.WireExpr{Scope: own.ID}))
	expectKeys(t, got, "ours/key", "next/key")
}

// TestDataDispatcher: on a link that is given up at once, data arrives, also
// under a key that was declared there, and nothing else has any effect.
func TestDataDispatcher(t *testing.T) {
	s := New(WithMultiRuntime())
	got := subscribeAll(t, s)
	s.RegisterQueryable(2, mustKE(t, "**"), func(QueryReceived) { t.Error("a query was taken") }, false, LocalityAny)
	s.RegisterLivelinessSubscriber(3, mustKE(t, "**"), false, func(LivelinessEvent) { t.Error("a token was taken") })
	d := s.DataDispatcherForPeer(&Runtime{Result: &handshake.Result{PeerZID: wire.ZenohID{Bytes: []byte{1}}}})

	w := codec.NewWriter(256)
	if err := (&wire.Frame{Reliable: true, SeqNum: 1}).EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	for _, msg := range []codec.Encoder{
		&wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 1, Suffix: "a"}},
		&wire.Declare{Body: wire.NewDeclareToken(1, wire.WireExpr{Suffix: "token"})},
		&wire.Interest{InterestID: 1, Mode: wire.InterestModeCurrent},
		&wire.Request{RequestID: 1, KeyExpr: wire.WireExpr{Suffix: "b"}, Body: &wire.QueryBody{}},
		putTo(wire.WireExpr{Scope: 1, Mapping: true}),
	} {
		if err := msg.EncodeTo(w); err != nil {
			t.Fatal(err)
		}
	}
	cfg := ReaderConfig{
		Reassembler:    transport.NewReassembler(1<<20, 0),
		Logger:         slog.Default(),
		LastRecvUnixMs: &atomic.Int64{},
		Dispatch:       d,
	}
	if err := processBatch(cfg, w.Bytes()); err != nil {
		t.Fatal(err)
	}
	expectKeys(t, got, "a")
}
