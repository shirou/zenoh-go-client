package session

import (
	"fmt"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// declareRecorder is an EntityReplayTarget that decodes the DECLAREs sent
// to it.
type declareRecorder chan string

func (r declareRecorder) Enqueue(item transport.OutboundItem) bool {
	rd := codec.NewReader(item.NetworkMsg.Encoded)
	h, err := rd.DecodeHeader()
	if err != nil {
		r <- err.Error()
		return true
	}
	d, err := wire.DecodeDeclare(rd, h)
	if err != nil {
		r <- err.Error()
		return true
	}
	switch b := d.Body.(type) {
	case *wire.DeclareEntity:
		m := fmt.Sprintf("%d: declare %#x id=%d %s", d.InterestID, b.Kind, b.EntityID, b.KeyExpr.Suffix)
		for _, e := range b.Extensions {
			if e.Header.ID == wire.QueryableInfoExtID && e.Z64&1 != 0 {
				m += " complete"
			}
		}
		r <- m
	case *wire.UndeclareEntity:
		r <- fmt.Sprintf("undeclare %#x id=%d key=%q", b.Kind, b.EntityID, b.WireExpr.Suffix)
	case *wire.DeclareFinal:
		r <- fmt.Sprintf("%d: final", d.InterestID)
	}
	return true
}

// answers returns the sorted declarations before the DeclareFinal of
// interest id.
func (r declareRecorder) answers(t *testing.T, id uint32) []string {
	t.Helper()
	got := []string{}
	for {
		select {
		case m := <-r:
			if m == fmt.Sprintf("%d: final", id) {
				slices.Sort(got)
				return got
			}
			got = append(got, m)
		case <-time.After(3 * time.Second):
			t.Fatalf("no DeclareFinal; got %q", got)
		}
	}
}

func TestInterestAnswer(t *testing.T) {
	s := New(WithMultiRuntime(), WithNamespace("ns"))
	s.RegisterSubscriber(1, mustKE(t, "a/1"), func(PushSample) {}, LocalityAny)
	s.RegisterSubscriber(2, mustKE(t, "b/1"), func(PushSample) {}, LocalityAny)
	s.RegisterSubscriber(3, mustKE(t, "a/2"), func(PushSample) {}, LocalitySessionLocal)
	s.RegisterQueryable(4, mustKE(t, "a/3"), func(QueryReceived) {}, false, LocalityAny)
	if err := s.DeclareToken(5, mustKE(t, "a/4")); err != nil {
		t.Fatal(err)
	}
	s.tokens.byID[6] = localToken{ke: mustKE(t, "a/5")} // still being announced

	all := wire.InterestFilter{KeyExprs: true, Subscribers: true, Queryables: true, Tokens: true}
	aggregated := all
	aggregated.Aggregate = true // of tokens, there is none
	restricted := &wire.WireExpr{Suffix: "ns/a/*"}
	for i, tc := range []struct {
		mode   wire.InterestMode
		filter wire.InterestFilter
		ke     *wire.WireExpr
		want   []string
	}{
		{wire.InterestModeCurrentFuture, all, restricted, []string{"declare 0x2 id=1 ns/a/1", "declare 0x4 id=4 ns/a/3", "declare 0x6 id=5 ns/a/4"}},
		{wire.InterestModeCurrentFuture, wire.InterestFilter{Subscribers: true}, nil, []string{"declare 0x2 id=1 ns/a/1", "declare 0x2 id=2 ns/b/1"}},
		{wire.InterestModeCurrent, wire.InterestFilter{Tokens: true}, restricted, []string{"declare 0x6 id=0 ns/a/4", "declare 0x6 id=0 ns/a/5"}},
		{wire.InterestModeCurrent, aggregated, restricted, []string{"declare 0x2 id=0 ns/a/*", "declare 0x4 id=0 ns/a/*", "declare 0x6 id=0 ns/a/4", "declare 0x6 id=0 ns/a/5"}},
		{wire.InterestModeCurrent, all, &wire.WireExpr{Suffix: "a/*"}, nil},
		{wire.InterestModeCurrent, all, &wire.WireExpr{Scope: 9, Mapping: true}, nil},
	} {
		id := uint32(10 + i)
		rec := make(declareRecorder, 16)
		feed(t, s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, rec),
			&wire.Interest{InterestID: id, Mode: tc.mode, Filter: tc.filter, KeyExpr: tc.ke})
		want := []string{}
		for _, w := range tc.want {
			want = append(want, fmt.Sprintf("%d: %s", id, w))
		}
		if got := rec.answers(t, id); !slices.Equal(got, want) {
			t.Errorf("case %d:\n got %q\nwant %q", i, got, want)
		}
	}

	// Future alone and Final need no answer.
	rec := make(declareRecorder, 16)
	d := s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, rec)
	feed(t, d, &wire.Interest{InterestID: 20, Mode: wire.InterestModeFuture, Filter: all})
	feed(t, d, &wire.Interest{InterestID: 20, Mode: wire.InterestModeFinal})
	feed(t, d, &wire.Interest{InterestID: 21, Mode: wire.InterestModeCurrent, Filter: wire.InterestFilter{Aggregate: true}})
	if got := rec.answers(t, 21); len(got) != 0 {
		t.Errorf("answers without a Current part: %q", got)
	}
}

// dropOnSend undeclares subscriber 1 while its declaration is being sent.
type dropOnSend struct {
	declareRecorder
	s *Session
}

func (d dropOnSend) Enqueue(item transport.OutboundItem) bool {
	d.s.UnregisterSubscriber(1)
	return d.declareRecorder.Enqueue(item)
}

func TestInterestAnswerRacesUndeclare(t *testing.T) {
	for mode, want := range map[wire.InterestMode][]string{
		wire.InterestModeCurrentFuture: {"2: declare 0x2 id=1 a", `undeclare 0x3 id=1 key=""`},
		wire.InterestModeCurrent:       {"2: declare 0x2 id=0 a"},
	} {
		s := New(WithMultiRuntime())
		s.RegisterSubscriber(1, mustKE(t, "a"), func(PushSample) {}, LocalityAny)
		rec := make(declareRecorder, 16)
		feed(t, s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, dropOnSend{rec, s}),
			&wire.Interest{InterestID: 2, Mode: mode, Filter: wire.InterestFilter{Subscribers: true}})
		if got := rec.answers(t, 2); !slices.Equal(got, want) {
			t.Errorf("mode %v: got %q, want %q", mode, got, want)
		}
	}
}

// A peer that does not read its answers can neither start a goroutine per
// INTEREST nor grow the queue without limit.
func TestInterestQueueIsBounded(t *testing.T) {
	var q interestQueue
	var running atomic.Int32
	release := make(chan struct{})
	done := make(chan int, maxPendingInterests)
	for i := range maxPendingInterests {
		if err := q.add(func() error {
			if running.Add(1) != 1 {
				t.Error("two answers at the same time")
			}
			<-release
			running.Add(-1)
			done <- i
			return nil
		}); err != nil {
			t.Fatalf("answer %d: %v", i, err)
		}
	}
	if q.add(func() error { return nil }) == nil {
		t.Error("the queue has no limit")
	}
	close(release)
	for want := range maxPendingInterests {
		if got := <-done; got != want {
			t.Fatalf("answer %d ran in place of %d", got, want)
		}
	}
}

// Once the link is down, no answer is worked out any more.
func TestInterestQueueStopsWithLink(t *testing.T) {
	var q interestQueue
	started, release := make(chan struct{}), make(chan struct{})
	_ = q.add(func() error {
		close(started)
		<-release
		return ErrConnectionLost
	})
	<-started
	unwanted := func() error { t.Error("an answer after the link went down"); return nil }
	_ = q.add(unwanted)
	close(release)
	for {
		q.mu.Lock()
		failed := q.failed
		q.mu.Unlock()
		if failed {
			break
		}
		runtime.Gosched()
	}
	if err := q.add(unwanted); err != nil || len(q.pending) != 0 {
		t.Errorf("add after the failure = %v with %d pending", err, len(q.pending))
	}
}

// An entity undeclared while the replay is under way must not stay
// declared at the peer.
func TestReplayRacesUndeclare(t *testing.T) {
	s := New(WithMultiRuntime())
	s.RegisterSubscriber(1, mustKE(t, "a"), func(PushSample) {}, LocalityAny)
	rec := make(declareRecorder, 16)
	if err := s.ReplayTo(dropOnSend{rec, s}); err != nil {
		t.Fatal(err)
	}
	close(rec)
	var got []string
	for m := range rec {
		got = append(got, m)
	}
	if want := []string{"0: declare 0x2 id=1 a", `undeclare 0x3 id=1 key=""`}; !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
}

// zenoh-rust peers wait for the DeclareFinal of interest 0 after connecting.
func TestReplayEndsInitialInterest(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []Option
		peer wire.WhatAmI
		want bool
	}{
		{"peer to peer", []Option{WithMultiRuntime()}, wire.WhatAmIPeer, true},
		{"peer to router", []Option{WithMultiRuntime()}, wire.WhatAmIRouter, false},
		{"client to router", nil, wire.WhatAmIRouter, false},
	} {
		s := New(tc.opts...)
		s.RegisterSubscriber(1, mustKE(t, "a"), func(PushSample) {}, LocalityAny)
		rt, outQ := addPeer(s, 1, 8)
		rt.Result.PeerWhatAmI = tc.peer
		if err := s.ReplayTo(rt); err != nil {
			t.Fatal(err)
		}
		close(outQ)
		rec := make(declareRecorder, 8)
		for item := range outQ {
			rec.Enqueue(item)
		}
		close(rec)
		var got []string
		for m := range rec {
			got = append(got, m)
		}
		want := []string{"0: declare 0x2 id=1 a"}
		if tc.want {
			want = append(want, "0: final")
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: sent %q, want %q", tc.name, got, want)
		}
	}
}

// The first notification, and the end of a liveliness Get, wait for every
// node asked, whether it answers or goes away.
func TestFinalOfEveryResponder(t *testing.T) {
	s := New(WithMultiRuntime())
	s.RegisterMatching(1, mustKE(t, "a"), MatchingSubscribers)
	coll := &collectListener{}
	s.AttachMatchingListener(1, coll.deliver, nil)
	tokens := s.RegisterLivelinessQuery(2, 1)
	early, x, y := new(Runtime), new(Runtime), new(Runtime)
	s.matchingResponderDone(1, early)
	s.livelinessGets.responderDone(2, early)
	s.armMatching(1, []*Runtime{early, x, y})
	s.livelinessGets.arm(2, []*Runtime{early, x, y})
	s.matchingResponderDone(1, x)
	s.livelinessGets.responderDone(2, x)
	select {
	case <-tokens:
		t.Fatal("liveliness Get ended before the last answer")
	default:
	}
	if got := coll.snapshot(); len(got) != 0 {
		t.Fatalf("notified before the last answer: %v", got)
	}
	s.responderGone(y)
	if _, ok := <-tokens; ok {
		t.Error("unexpected token")
	}
	if got := coll.snapshot(); len(got) != 1 || got[0].Matching {
		t.Errorf("notifications = %v, want one false", got)
	}
}

// Without the end of its channel, the goroutine behind a Get never exits.
func TestCancelQueriesEndsEveryGet(t *testing.T) {
	s := New()
	replies := s.RegisterGet(1, mustKE(t, "a"), false, 1)
	tokens := s.RegisterLivelinessQuery(1, 1)
	s.CancelQueries()
	for name, ch := range map[string]<-chan InboundReply{"Get": replies, "liveliness Get": tokens} {
		if !isClosed(ch) {
			t.Errorf("the %s did not end", name)
		}
	}
}
