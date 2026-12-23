package zenoh

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func nextKeyLog(t *testing.T, router *mockRouter) string {
	t.Helper()
	return receive(t, router.keyLog, "further D_KEYEXPR / U_KEYEXPR / PUSH / REQUEST")
}

// expectAliasDeclared reads a D_KEYEXPR for key and returns its id.
func expectAliasDeclared(t *testing.T, router *mockRouter, key string) uint16 {
	t.Helper()
	e := nextKeyLog(t, router)
	var id uint16
	var got string
	if _, err := fmt.Sscanf(e, "D_KEYEXPR %d %s", &id, &got); err != nil || got != key || id == 0 {
		t.Fatalf("router saw %q, want a D_KEYEXPR for %s", e, key)
	}
	return id
}

func expectKeyLog(t *testing.T, router *mockRouter, want string) {
	t.Helper()
	if e := nextKeyLog(t, router); e != want {
		t.Fatalf("router saw %q, want %q", e, want)
	}
}

func TestPublisherNamesKeyByAlias(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/alias/pub")
	pub, err := sess.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := expectAliasDeclared(t, router, "demo/alias/pub")
	aliased := fmt.Sprintf("PUSH %d/1/", id)

	if err := pub.Put(NewZBytesFromString("v"), nil); err != nil {
		t.Fatal(err)
	}
	expectKeyLog(t, router, aliased)
	if err := pub.Delete(nil); err != nil {
		t.Fatal(err)
	}
	expectKeyLog(t, router, aliased)
	// A plain Session.Put does not carry the publisher's declaration.
	if err := sess.Put(ke, NewZBytesFromString("v"), nil); err != nil {
		t.Fatal(err)
	}
	expectKeyLog(t, router, "PUSH 0/0/demo/alias/pub")

	// A second publisher on the key shares the alias: no new D_KEYEXPR,
	// and dropping the first keeps it alive for the second.
	pub2, err := sess.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	pub.Drop()
	if err := pub2.Put(NewZBytesFromString("v"), nil); err != nil {
		t.Fatal(err)
	}
	expectKeyLog(t, router, aliased)
	pub2.Drop()
	expectKeyLog(t, router, fmt.Sprintf("U_KEYEXPR %d", id))
}

// A link that has not been sent the D_KEYEXPR, such as a new one not yet
// caught up, gets the full key.
func TestPublisherSendsFullKeyOnUndeclaredLink(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/alias/undeclared")
	pub, err := sess.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	expectAliasDeclared(t, router, "demo/alias/undeclared")
	sess.snapshotAllRuntimes()[0].ForgetAlias(pub.alias.alias)
	if err := pub.Put(NewZBytesFromString("v"), nil); err != nil {
		t.Fatal(err)
	}
	expectKeyLog(t, router, "PUSH 0/0/demo/alias/undeclared")
}

func TestDisableKeyAliases(t *testing.T) {
	router, sess := openMockSession(t, func(cfg *Config) { cfg.DisableKeyAliases = true })

	ke, _ := NewKeyExpr("demo/alias/disabled")
	pub, err := sess.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pub.Put(NewZBytesFromString("v"), nil); err != nil {
		t.Fatal(err)
	}
	expectKeyLog(t, router, "PUSH 0/0/demo/alias/disabled")
	pub.Drop()
}

func TestQuerierNamesKeyByAlias(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/alias/querier")
	q, err := sess.DeclareQuerier(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := expectAliasDeclared(t, router, "demo/alias/querier")

	replies, err := q.Get(nil)
	if err != nil {
		t.Fatal(err)
	}
	expectKeyLog(t, router, fmt.Sprintf("REQUEST %d/1/", id))
	req := receive(t, router.requests, "REQUEST")
	router.injectResponseFinal(t, req.requestID)
	for range replies {
	}
	q.Drop()
	expectKeyLog(t, router, fmt.Sprintf("U_KEYEXPR %d", id))
}

// A replay that reaches an alias after its last holder released it
// declares nothing: the release saw nothing to undo on that link.
func TestReplayOfReleasedAliasSendsNothing(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/alias/replayed")
	a := sess.acquireAlias(ke)
	expectAliasDeclared(t, router, "demo/alias/replayed")
	rt := sess.snapshotAllRuntimes()[0]
	rt.ForgetAlias(a) // as on a new link not yet caught up
	sess.releaseAlias(a)

	if err := sess.inner.DeclareAliasOn(rt, a); err != nil {
		t.Fatal(err)
	}
	if err := sess.Put(ke, NewZBytesFromString("v"), nil); err != nil {
		t.Fatal(err)
	}
	expectKeyLog(t, router, "PUSH 0/0/demo/alias/replayed")
}

// syncHandler delivers on the sending goroutine, as a user Handler may.
type syncHandler[T any] func(T)

func (h syncHandler[T]) Attach() (func(T), func(), any) { return h, func() {}, nil }

// A handler that drops the publisher from inside its own Put must not
// deadlock; the alias is released once that Put is done.
func TestPublisherDroppedDuringOwnPut(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/alias/reentrant")
	pub, err := sess.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := expectAliasDeclared(t, router, "demo/alias/reentrant")
	sub, err := sess.DeclareSubscriber(ke, syncHandler[Sample](func(Sample) { pub.Drop() }))
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()

	done := make(chan error, 1)
	go func() { done <- pub.Put(NewZBytesFromString("v"), nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Put did not return")
	}
	expectKeyLog(t, router, fmt.Sprintf("PUSH %d/1/", id))
	expectKeyLog(t, router, fmt.Sprintf("U_KEYEXPR %d", id))
	if err := pub.Put(NewZBytesFromString("v"), nil); !errors.Is(err, ErrAlreadyDropped) {
		t.Errorf("Put after Drop = %v, want ErrAlreadyDropped", err)
	}
}

// A new link has none of our aliases until replay declares them again.
func TestAliasRedeclaredAfterReconnect(t *testing.T) {
	router, sess := openMockSession(t, fastReconnect)

	ke, _ := NewKeyExpr("demo/alias/reconnect")
	pub, err := sess.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Drop()
	id := expectAliasDeclared(t, router, "demo/alias/reconnect")

	router.currentConn().Close()
	if again := expectAliasDeclared(t, router, "demo/alias/reconnect"); again != id {
		t.Errorf("alias id changed across reconnect: %d → %d", id, again)
	}
	if err := pub.Put(NewZBytesFromString("v"), nil); err != nil {
		t.Fatal(err)
	}
	expectKeyLog(t, router, fmt.Sprintf("PUSH %d/1/", id))
}

// TestAliasesBetweenGoPeers runs aliases through real sessions: a client
// publishes and queries by alias, and a client that connects after the
// peer declared its publisher is caught up by replay.
func TestAliasesBetweenGoPeers(t *testing.T) {
	endpoint := "tcp/" + peerListenAddr(t)
	client, peer := openClientPeer(t, endpoint, Config{}, Config{})
	toPeer, _ := NewKeyExpr("demo/alias/to-peer")
	atPeer := make(chan string, 4)
	sub, err := peer.DeclareSubscriber(toPeer, Closure[Sample]{
		Call: func(s Sample) { atPeer <- s.KeyExpr().String() },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()
	queried, _ := NewKeyExpr("demo/alias/queried")
	qbl, err := peer.DeclareQueryable(queried, func(q *Query) {
		_ = q.Reply(q.KeyExpr(), NewZBytesFromString("answer"), nil)
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer qbl.Drop()

	clientPub, err := client.DeclarePublisher(toPeer, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientPub.Drop()
	if !client.snapshotAllRuntimes()[0].HasAlias(clientPub.alias.alias) {
		t.Fatal("client publisher's alias is not declared on its link")
	}
	if err := clientPub.Put(NewZBytesFromString("v"), nil); err != nil {
		t.Fatal(err)
	}
	expectSampleKey(t, atPeer, "demo/alias/to-peer")

	querier, err := client.DeclareQuerier(queried, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer querier.Drop()
	replies, err := querier.Get(nil)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for r := range replies {
		if s, ok := r.Sample(); !ok || s.KeyExpr().String() != "demo/alias/queried" {
			t.Errorf("reply = %+v, want a sample on demo/alias/queried", r)
		}
		n++
	}
	if n != 1 {
		t.Errorf("got %d replies, want 1", n)
	}

	// The peer declares a publisher now, then a second client connects:
	// its link gets the alias by replay.
	fromPeer, _ := NewKeyExpr("demo/alias/from-peer")
	peerPub, err := peer.DeclarePublisher(fromPeer, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer peerPub.Drop()
	late := mustOpen(t, Config{Endpoints: []string{endpoint}})
	atLate := make(chan string, 4)
	lsub, err := late.DeclareSubscriber(fromPeer, Closure[Sample]{
		Call: func(s Sample) { atLate <- s.KeyExpr().String() },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer lsub.Drop()
	waitRuntimes(t, peer, 2)
	if err := waitForCondition(2*time.Second, func() bool {
		for _, rt := range peer.snapshotAllRuntimes() {
			if !rt.HasAlias(peerPub.alias.alias) {
				return false
			}
		}
		return true
	}); err != nil {
		t.Fatal("replay never declared the peer's alias on the late link")
	}
	if err := peerPub.Put(NewZBytesFromString("v"), nil); err != nil {
		t.Fatal(err)
	}
	expectSampleKey(t, atLate, "demo/alias/from-peer")
}

func expectSampleKey(t *testing.T, got <-chan string, want string) {
	t.Helper()
	if k := receive(t, got, "sample on "+want); k != want {
		t.Errorf("sample on %q, want %q", k, want)
	}
}

// TestDeclareKeyExpr: Put, Delete and Get name a declared key by its id until
// it is undeclared, and by the full key after that.
func TestDeclareKeyExpr(t *testing.T) {
	const key = "demo/alias/declared"
	router, sess := openMockSession(t)
	plain := mustKeyExpr(t, key)
	ke, err := sess.DeclareKeyExpr(plain)
	if err != nil {
		t.Fatal(err)
	}
	if ke.String() != key {
		t.Errorf("declared key = %q, want %q", ke, key)
	}
	id := expectAliasDeclared(t, router, key)
	aliased := fmt.Sprintf("PUSH %d/1/", id)

	put := func(k KeyExpr, want string) {
		t.Helper()
		if err := sess.Put(k, NewZBytesFromString("v"), nil); err != nil {
			t.Fatal(err)
		}
		expectKeyLog(t, router, want)
	}
	put(ke, aliased)
	put(plain, "PUSH 0/0/"+key)
	if err := sess.Delete(ke, nil); err != nil {
		t.Fatal(err)
	}
	expectKeyLog(t, router, aliased)
	replies, err := sess.Get(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	expectKeyLog(t, router, fmt.Sprintf("REQUEST %d/1/", id))
	router.injectResponseFinal(t, receive(t, router.requests, "REQUEST").requestID)
	expectRepliesClosed(t, replies)

	// A key made from it is another key.
	joined, err := ke.Join("more")
	if err != nil {
		t.Fatal(err)
	}
	put(joined, "PUSH 0/0/"+key+"/more")

	if err := sess.UndeclareKeyExpr(ke); err != nil {
		t.Fatal(err)
	}
	expectKeyLog(t, router, fmt.Sprintf("U_KEYEXPR %d", id))
	put(ke, "PUSH 0/0/"+key)
	if err := sess.UndeclareKeyExpr(ke); !errors.Is(err, ErrAlreadyDropped) {
		t.Errorf("second UndeclareKeyExpr = %v, want ErrAlreadyDropped", err)
	}
	if err := sess.UndeclareKeyExpr(plain); err == nil {
		t.Error("UndeclareKeyExpr accepted a key that was never declared")
	}
}

// TestDeclaredKeyExprInOtherSession: the id means nothing to another session,
// which sends the full key.
func TestDeclaredKeyExprInOtherSession(t *testing.T) {
	_, declarer := openMockSession(t)
	ke, err := declarer.DeclareKeyExpr(mustKeyExpr(t, "demo/alias/foreign"))
	if err != nil {
		t.Fatal(err)
	}
	router, other := openMockSession(t)
	if a, _ := other.useDeclaredAlias(ke); a != nil {
		t.Error("another session took the alias")
	}
	if err := other.Put(ke, NewZBytesFromString("v"), nil); err != nil {
		t.Fatal(err)
	}
	expectKeyLog(t, router, "PUSH 0/0/demo/alias/foreign")
	if err := other.UndeclareKeyExpr(ke); err == nil {
		t.Error("UndeclareKeyExpr accepted a key declared by another session")
	}
}
