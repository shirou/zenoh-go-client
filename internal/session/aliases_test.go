package session

import (
	"net"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

func feed(t *testing.T, d InboundDispatch, msg codec.Encoder) {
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
	s.RegisterSubscriber(1, mustKE(t, "**"), func(p PushSample) { got <- p.KeyExpr })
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
	a := s.NetworkDispatcherForPeer(wire.ZenohID{Bytes: []byte{1}})
	b := s.NetworkDispatcherForPeer(wire.ZenohID{Bytes: []byte{2}})
	feed(t, a, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 1, Suffix: "from/a"}})
	feed(t, b, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 1, Suffix: "from/b"}})

	sender := wire.WireExpr{Scope: 1, Mapping: true}
	feed(t, a, putTo(sender))
	feed(t, b, putTo(sender))
	expectKeys(t, got, "from/a", "from/b")
}

// Multicast peers also pick ids independently, and a peer whose lease
// expired comes back with an empty table.
func TestMulticastAliasesArePerPeer(t *testing.T) {
	s := New()
	got := subscribeAll(t, s)
	d := s.MulticastDispatcher()
	peers := NewMulticastPeerTable()
	join := func(src byte) *MulticastPeerEntry {
		e, _ := peers.Insert(&wire.Join{ZID: wire.ZenohID{Bytes: []byte{src}}, Lease: 1},
			&net.UDPAddr{IP: net.IPv4(127, 0, 0, src), Port: 7447})
		return e
	}
	send := func(src *MulticastPeerEntry, msg codec.Encoder) {
		_, r, h := encodeToBuffer(t, msg)
		if err := d(src, h, r); err != nil {
			t.Fatal(err)
		}
	}
	a, b := join(1), join(2)
	send(a, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 1, Suffix: "from/a"}})
	send(b, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 1, Suffix: "from/b"}})
	send(a, putTo(wire.WireExpr{Scope: 1, Mapping: true}))
	send(b, putTo(wire.WireExpr{Scope: 1, Mapping: true}))
	expectKeys(t, got, "from/a", "from/b")

	if len(peers.EvictExpired(time.Now().Add(time.Second))) != 2 {
		t.Fatal("peers did not expire")
	}
	send(join(1), putTo(wire.WireExpr{Scope: 1, Mapping: true}))
	expectKeys(t, got)
}

// A D_KEYEXPR scope is in the receiver's mapping (D_KEYEXPR has no M
// flag), and its key is resolved at declare time: U_KEYEXPR of the scope
// leaves it intact, and U_KEYEXPR removes only the id it names.
func TestRemoteAliasScopedDeclare(t *testing.T) {
	s := New()
	got := subscribeAll(t, s)
	d := s.NetworkDispatcherForPeer(wire.ZenohID{Bytes: []byte{1}})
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

// REQUEST goes through the same alias table as PUSH.
func TestRequestResolvesRemoteAlias(t *testing.T) {
	s := New()
	got := make(chan QueryReceived, 1)
	s.RegisterQueryable(1, mustKE(t, "**"), func(q QueryReceived) { got <- q }, false)
	d := s.NetworkDispatcherForPeer(wire.ZenohID{Bytes: []byte{1}})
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
	d := s.NetworkDispatcherForPeer(wire.ZenohID{Bytes: []byte{1}})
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
	s.regLocalAliases().last = own.ID - 1
	if next, _ := s.AcquireLocalAlias("next/key"); next.ID != own.ID {
		t.Fatalf("reacquired id %d, want %d", next.ID, own.ID)
	}
	feed(t, d, putTo(wire.WireExpr{Scope: own.ID}))
	expectKeys(t, got, "ours/key", "next/key")
}

func TestLocalAliasesAreSharedPerKey(t *testing.T) {
	s := New()
	a, created := s.AcquireLocalAlias("k")
	if !created || a.ID == 0 {
		t.Fatalf("first acquire = id %d, created %v", a.ID, created)
	}
	b, created := s.AcquireLocalAlias("k")
	if b != a || created {
		t.Fatalf("second acquire on the same key = %p (created %v), want %p", b, created, a)
	}
	other, _ := s.AcquireLocalAlias("other")
	if other.ID == a.ID {
		t.Fatalf("two keys share id %d", a.ID)
	}
	if s.ReleaseLocalAlias(a) {
		t.Error("first release reported the last hold")
	}
	if !s.ReleaseLocalAlias(a) {
		t.Error("second release did not report the last hold")
	}
	if s.ReleaseLocalAlias(a) {
		t.Error("release of a gone alias reported the last hold")
	}
	again, created := s.AcquireLocalAlias("k")
	if !created || again == a {
		t.Error("acquire after the last release reused the released alias")
	}
}

// Ids wrap past 0xFFFF, skipping 0, held ids, and released ids whose
// U_KEYEXPR may not be queued yet.
func TestLocalAliasIDsWrapPastInUse(t *testing.T) {
	s := New()
	first, _ := s.AcquireLocalAlias("first")
	second, _ := s.AcquireLocalAlias("second")
	if first.ID != 1 || second.ID != 2 {
		t.Fatalf("ids = %d, %d, want 1, 2", first.ID, second.ID)
	}
	s.ReleaseLocalAlias(second)
	s.regLocalAliases().last = 0xFFFF
	if next, _ := s.AcquireLocalAlias("third"); next.ID != 3 {
		t.Errorf("id after wrap = %d, want 3 (1 held, 2 not freed)", next.ID)
	}
	s.FreeLocalAlias(second)
	s.regLocalAliases().last = 0xFFFF
	if next, _ := s.AcquireLocalAlias("fourth"); next.ID != 2 {
		t.Errorf("id after free = %d, want 2", next.ID)
	}
}
