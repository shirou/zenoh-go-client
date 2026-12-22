package zenoh

import (
	"testing"
	"time"
)

// A peer can declare and publish before any other peer is there. A peer
// that connects later learns the declarations.
func TestPeerDeclaresBeforeConnect(t *testing.T) {
	ep := "tcp/" + peerListenAddr(t)
	a := openPeer(t, ep, Config{})
	ke := mustKeyExpr(t, "demo/a")
	if err := a.Put(ke, NewZBytesFromString("nobody"), nil); err != nil {
		t.Errorf("Put: %v", err)
	}
	sub, err := a.DeclareSubscriber(ke, NewFifoChannel[Sample](1), nil)
	if err != nil {
		t.Fatal(err)
	}
	declareQueryable(t, a, "demo/q", nil, func(q *Query) {
		_ = q.Reply(q.KeyExpr(), NewZBytesFromString("r"), nil)
	})
	if _, err := a.Liveliness().DeclareToken(mustKeyExpr(t, "alive/a"), nil); err != nil {
		t.Fatal(err)
	}
	pub, err := a.DeclarePublisher(mustKeyExpr(t, "demo/b"), nil)
	if err != nil {
		t.Fatal(err)
	}
	matching, err := pub.DeclareMatchingListener(NewFifoChannel[MatchingStatus](4))
	if err != nil {
		t.Fatal(err)
	}
	if m := receive(t, matching.Handler(), "status of a lone peer"); m.Matching {
		t.Error("a lone peer has a matching subscriber")
	}
	replies, err := a.Get(mustKeyExpr(t, "nobody"), nil)
	if err != nil {
		t.Fatal(err)
	}
	expectRepliesClosed(t, replies)

	b := mustOpen(t, Config{Mode: ModePeer, Endpoints: []string{ep}, Scouting: noScouting})
	alive, err := b.Liveliness().DeclareSubscriber(mustKeyExpr(t, "alive/*"), NewFifoChannel[Sample](1), &LivelinessSubscriberOptions{History: true})
	if err != nil {
		t.Fatal(err)
	}
	receive(t, alive.Handler().(<-chan Sample), "token")
	if _, err := b.DeclareSubscriber(mustKeyExpr(t, "demo/b"), NewFifoChannel[Sample](1), nil); err != nil {
		t.Fatal(err)
	}
	if m := receive(t, matching.Handler(), "matching subscriber"); !m.Matching {
		t.Error("the subscriber of the new peer does not match")
	}
	if err := b.Put(ke, NewZBytesFromString("x"), nil); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, sub.Handler().(<-chan Sample), "sample"); string(got.Payload().Bytes()) != "x" {
		t.Errorf("payload = %q", got.Payload().Bytes())
	}
	if replies, err = b.Get(mustKeyExpr(t, "demo/q"), nil); err != nil {
		t.Fatal(err)
	}
	receiveReply(t, replies, "demo/q")
}

// A publisher and a liveliness Get find what a connected peer declared
// before, and the Get ends well before its timeout.
func TestPeerAsksForExistingDeclarations(t *testing.T) {
	a, b := openMutualPeers(t)
	ke := mustKeyExpr(t, "demo/a")
	if _, err := b.DeclareSubscriber(ke, NewFifoChannel[Sample](1), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Liveliness().DeclareToken(ke, nil); err != nil {
		t.Fatal(err)
	}
	seen, err := a.Liveliness().DeclareSubscriber(ke, NewFifoChannel[Sample](1), &LivelinessSubscriberOptions{History: true})
	if err != nil {
		t.Fatal(err)
	}
	receive(t, seen.Handler().(<-chan Sample), "token")

	pub, err := a.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	l, err := pub.DeclareMatchingListener(NewFifoChannel[MatchingStatus](1))
	if err != nil {
		t.Fatal(err)
	}
	if m := receive(t, l.Handler(), "matching status"); !m.Matching {
		t.Error("the existing subscriber does not match")
	}
	replies, err := a.Liveliness().Get(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	receiveReply(t, replies, "demo/a")
	expectRepliesClosed(t, replies)
}

// When a peer goes away, its tokens and subscribers go too, and a Get that
// another peer still answers goes on.
func TestPeerLeaves(t *testing.T) {
	epB, epC := "tcp/"+peerListenAddr(t), "tcp/"+peerListenAddr(t)
	b := openPeer(t, epB, Config{})
	c := openPeer(t, epC, Config{})
	ke := mustKeyExpr(t, "demo/a")
	if _, err := b.DeclareSubscriber(ke, NewFifoChannel[Sample](1), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Liveliness().DeclareToken(ke, nil); err != nil {
		t.Fatal(err)
	}
	asked, answer := make(chan struct{}), make(chan struct{})
	declareQueryable(t, c, "demo/q", nil, func(q *Query) {
		close(asked)
		<-answer
		_ = q.Reply(q.KeyExpr(), NewZBytesFromString("r"), nil)
	})

	a := mustOpen(t, Config{Mode: ModePeer, Endpoints: []string{epB, epC}, Scouting: noScouting})
	waitRuntimes(t, a, 2)
	alive, err := a.Liveliness().DeclareSubscriber(ke, NewFifoChannel[Sample](4), &LivelinessSubscriberOptions{History: true})
	if err != nil {
		t.Fatal(err)
	}
	receive(t, alive.Handler().(<-chan Sample), "token")
	pub, err := a.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	matching, err := pub.DeclareMatchingListener(NewFifoChannel[MatchingStatus](4))
	if err != nil {
		t.Fatal(err)
	}
	if m := receive(t, matching.Handler(), "matching status"); !m.Matching {
		t.Error("the subscriber does not match")
	}
	replies, err := a.Get(mustKeyExpr(t, "demo/q"), nil)
	if err != nil {
		t.Fatal(err)
	}
	receive(t, asked, "query")

	_ = b.Close()
	if s := receive(t, alive.Handler().(<-chan Sample), "end of the token"); s.Kind() != SampleKindDelete {
		t.Errorf("kind = %v, want Delete", s.Kind())
	}
	if m := receive(t, matching.Handler(), "end of the match"); m.Matching {
		t.Error("the subscriber of the lost peer still matches")
	}
	waitRuntimes(t, a, 1)
	select {
	case r, ok := <-replies:
		t.Errorf("the Get ended with the wrong peer: %v %v", r, ok)
	case <-time.After(50 * time.Millisecond):
	}
	close(answer)
	receiveReply(t, replies, "demo/q")
	expectRepliesClosed(t, replies)
}

// Close ends a Get that only a queryable of the same session still answers.
func TestPeerCloseEndsLocalGet(t *testing.T) {
	a := openPeer(t, "tcp/"+peerListenAddr(t), Config{})
	asked, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	declareQueryable(t, a, "demo/q", nil, func(*Query) {
		close(asked)
		<-release
	})
	replies, err := a.Get(mustKeyExpr(t, "demo/q"), nil)
	if err != nil {
		t.Fatal(err)
	}
	receive(t, asked, "query")
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	expectRepliesClosed(t, replies)
}

// receiveReply checks that the next reply is a sample on key.
func receiveReply(t *testing.T, replies <-chan Reply, key string) {
	t.Helper()
	if r := receive(t, replies, "reply"); !r.IsOk() || r.KeyExpr().String() != key {
		t.Errorf("got reply %+v, want a sample on %q", r, key)
	}
}
