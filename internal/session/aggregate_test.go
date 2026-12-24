package session

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// drain returns what was sent so far. Changes among the local entities are
// sent before the call that makes them returns.
func (r declareRecorder) drain() []string {
	got := []string{}
	for {
		select {
		case m := <-r:
			got = append(got, m)
		default:
			return got
		}
	}
}

func checkSent(t *testing.T, step string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: sent %q, want %q", step, got, want)
	}
}

func TestAggregateFollowsSubscribers(t *testing.T) {
	s := New(WithMultiRuntime(), WithNamespace("ns"))
	rec := make(declareRecorder, 16)
	d := s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, rec)
	add := func(id uint32, key string) {
		s.RegisterSubscriber(id, mustKE(t, key), func(PushSample) {}, LocalityAny)
		if err := s.SendDeclareSubscriber(id, mustKE(t, key)); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(id uint32, key string) {
		s.UnregisterSubscriber(id)
		if err := s.SendUndeclareSubscriber(id, mustKE(t, key)); err != nil {
			t.Fatal(err)
		}
	}
	for s.ids.AllocSubsID() < 100 { // the aggregate's id is then 101
	}

	interest := &wire.Interest{
		InterestID: 7,
		Mode:       wire.InterestModeCurrentFuture,
		Filter:     wire.InterestFilter{KeyExprs: true, Subscribers: true, Aggregate: true},
		KeyExpr:    &wire.WireExpr{Suffix: "ns/a/*"},
	}
	feed(t, d, interest)
	checkSent(t, "no subscriber", rec.answers(t, 7))
	add(1, "b")
	checkSent(t, "another key", rec.drain())
	add(2, "a/1")
	checkSent(t, "first match", rec.drain(), "0: declare 0x2 id=101 ns/a/*")
	add(3, "**")
	remove(2, "a/1")
	checkSent(t, "one of two matches gone", rec.drain())
	remove(3, "**")
	checkSent(t, "last match gone", rec.drain(), `undeclare 0x3 id=101 key="ns/a/*"`)

	add(4, "a/2")
	add(5, "a/3")
	rec.drain()
	feed(t, d, interest)
	checkSent(t, "repeated", rec.answers(t, 7), "7: declare 0x2 id=102 ns/a/*", `undeclare 0x3 id=101 key="ns/a/*"`)
	feed(t, d, &wire.Interest{InterestID: 7, Mode: wire.InterestModeFinal})
	feed(t, d, &wire.Interest{InterestID: 8, Mode: wire.InterestModeCurrent, Filter: interest.Filter, KeyExpr: interest.KeyExpr})
	checkSent(t, "Final, then Current only", rec.answers(t, 8), "8: declare 0x2 id=0 ns/a/*", `undeclare 0x3 id=102 key="ns/a/*"`)
	remove(4, "a/2")
	remove(5, "a/3")
	checkSent(t, "after the Final", rec.drain())
}

// Without a Current part the other node is not told about the matches there
// are, so their end is no news either.
func TestAggregateFutureOnly(t *testing.T) {
	s := New(WithMultiRuntime())
	rec := make(declareRecorder, 16)
	d := s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, rec)
	subscribers := wire.InterestFilter{Subscribers: true, Aggregate: true}
	s.RegisterSubscriber(1, mustKE(t, "a/1"), func(PushSample) {}, LocalityAny)
	for _, id := range []uint32{7, 8} {
		feed(t, d, &wire.Interest{InterestID: id, Mode: wire.InterestModeFuture, Filter: subscribers, KeyExpr: &wire.WireExpr{Suffix: "a/*"}})
	}
	feed(t, d, &wire.Interest{InterestID: 7, Mode: wire.InterestModeFinal})
	s.UnregisterSubscriber(1)
	if err := s.SendUndeclareSubscriber(1, mustKE(t, "a/1")); err != nil {
		t.Fatal(err)
	}
	feed(t, d, &wire.Interest{InterestID: 9, Mode: wire.InterestModeCurrent, Filter: subscribers, KeyExpr: &wire.WireExpr{Suffix: "a/*"}})
	checkSent(t, "nothing declared", rec.answers(t, 9))
}

// gatedTarget holds back the first message.
type gatedTarget struct {
	declareRecorder
	first *sync.Once
	gate  chan struct{}
}

func (g gatedTarget) Enqueue(item transport.OutboundItem) bool {
	g.first.Do(func() { <-g.gate })
	return g.declareRecorder.Enqueue(item)
}

// A subscriber that comes and goes before the INTEREST is answered must not
// stay declared.
func TestAggregateChangesBeforeAnswer(t *testing.T) {
	s := New(WithMultiRuntime())
	rec := make(declareRecorder, 16)
	g := gatedTarget{rec, new(sync.Once), make(chan struct{})}
	d := s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, g)
	feed(t, d, &wire.Interest{InterestID: 6, Mode: wire.InterestModeCurrent})
	feed(t, d, &wire.Interest{
		InterestID: 7,
		Mode:       wire.InterestModeCurrentFuture,
		Filter:     wire.InterestFilter{Subscribers: true, Aggregate: true},
		KeyExpr:    &wire.WireExpr{Suffix: "a/*"},
	})
	// The answer to 6 is stuck, that to 7 waits behind it.
	s.RegisterSubscriber(1, mustKE(t, "a/1"), func(PushSample) {}, LocalityAny)
	updated := make(chan error, 1)
	go func() { updated <- s.SendDeclareSubscriber(1, mustKE(t, "a/1")) }()
	select {
	case err := <-updated:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the update was sent before the answer")
	}
	s.UnregisterSubscriber(1)
	close(g.gate)
	rec.answers(t, 6)
	checkSent(t, "answer", rec.answers(t, 7))
	if err := s.SendUndeclareSubscriber(1, mustKE(t, "a/1")); err != nil {
		t.Fatal(err)
	}
	checkSent(t, "after the answer", rec.drain())
}

// A key that an alias makes longer than a message can name gets an answer.
func TestAggregateOfTooLongKey(t *testing.T) {
	s := New(WithMultiRuntime())
	s.RegisterSubscriber(1, mustKE(t, "**"), func(PushSample) {}, LocalityAny)
	rec := make(declareRecorder, 16)
	d := s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, rec)
	feed(t, d, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 1, Suffix: strings.Repeat("a", 40000)}})
	feed(t, d, &wire.Interest{
		InterestID: 7,
		Mode:       wire.InterestModeCurrentFuture,
		Filter:     wire.InterestFilter{Subscribers: true, Aggregate: true},
		KeyExpr:    &wire.WireExpr{Scope: 1, Mapping: true, Suffix: "/" + strings.Repeat("b", 30000)},
	})
	checkSent(t, "too long", rec.answers(t, 7), "7: declare 0x2 id=1 **")
}

// The declaration of an aggregate is complete if one queryable covers the
// whole key.
func TestAggregateFollowsQueryables(t *testing.T) {
	s := New(WithMultiRuntime())
	rt, outQ := addPeer(s, 1, 16)
	rec := make(declareRecorder, 16)
	sent := func() []string {
		for len(outQ) > 0 {
			rec.Enqueue(<-outQ)
		}
		return rec.drain()
	}
	add := func(id uint32, key string) {
		t.Helper()
		s.RegisterQueryable(id, mustKE(t, key), func(QueryReceived) {}, true, LocalityAny)
		if err := s.SendDeclareQueryable(id, mustKE(t, key), true); err != nil {
			t.Fatal(err)
		}
	}
	for s.ids.AllocQblsID() < 100 { // the aggregate's id is then 101
	}

	feed(t, s.NetworkDispatcherForPeer(rt), &wire.Interest{
		InterestID: 7,
		Mode:       wire.InterestModeFuture,
		Filter:     wire.InterestFilter{Queryables: true, Aggregate: true},
		KeyExpr:    &wire.WireExpr{Suffix: "a/*"},
	})
	add(1, "a/1")
	checkSent(t, "a part of the key", sent(), "0: declare 0x4 id=1 a/1 complete", "0: declare 0x4 id=101 a/*")
	add(2, "a/**")
	checkSent(t, "the whole key", sent(), "0: declare 0x4 id=2 a/** complete", "0: declare 0x4 id=101 a/* complete")

	s.UnregisterQueryable(2)
	checkSent(t, "a part again", sent(), "0: declare 0x4 id=101 a/*")
	s.UnregisterQueryable(1)
	checkSent(t, "none", sent(), `undeclare 0x5 id=101 key="a/*"`)

	// Another link has its own interest 7, which outlives the first link.
	other := make(declareRecorder, 16)
	feed(t, s.networkDispatcher(wire.ZenohID{Bytes: []byte{2}}, other), &wire.Interest{
		InterestID: 7,
		Mode:       wire.InterestModeFuture,
		Filter:     wire.InterestFilter{Queryables: true, Aggregate: true},
		KeyExpr:    &wire.WireExpr{Suffix: "b/*"},
	})
	s.UnregisterRuntime(rt.PeerZIDBytes(), rt)
	if n := len(s.aggregates.byLink); n != 1 {
		t.Errorf("aggregates of %d links, want 1", n)
	}
	add(3, "b/1")
	checkSent(t, "other link", other.drain(), "0: declare 0x4 id=102 b/*")
}

// A subscriber whose own declaration cannot be sent may be part of an answer
// already when it is removed again.
func TestAggregateOfFailedSubscriber(t *testing.T) {
	s := New(WithMultiRuntime())
	addPeer(s, 1, 16)
	rec := make(declareRecorder, 16)
	d := s.networkDispatcher(wire.ZenohID{Bytes: []byte{2}}, rec)
	tooLong := mustKE(t, strings.Repeat("a", 1<<16))
	s.RegisterSubscriber(1, tooLong, func(PushSample) {}, LocalityAny)
	for s.ids.AllocSubsID() < 100 { // the aggregate's id is then 101
	}
	feed(t, d, &wire.Interest{
		InterestID: 7,
		Mode:       wire.InterestModeCurrentFuture,
		Filter:     wire.InterestFilter{Subscribers: true, Aggregate: true},
		KeyExpr:    &wire.WireExpr{Suffix: "**"},
	})
	checkSent(t, "answer", rec.answers(t, 7), "7: declare 0x2 id=101 **")
	if s.SendDeclareSubscriber(1, tooLong) == nil {
		t.Fatal("a key of 64 KiB was sent")
	}
	s.UnregisterSubscriber(1)
	checkSent(t, "removed", rec.drain(), `undeclare 0x3 id=101 key="**"`)
}

func TestAggregatesAreBounded(t *testing.T) {
	s := New(WithMultiRuntime())
	rec := make(declareRecorder)
	add := func(id uint32) error {
		_, err := s.newAggregates(&wire.Interest{
			InterestID: id,
			Mode:       wire.InterestModeFuture,
			Filter:     wire.InterestFilter{Subscribers: true, Aggregate: true},
		}, mustKE(t, "a"), rec)
		return err
	}
	for id := range uint32(maxAggregates) {
		if err := add(id); err != nil {
			t.Fatalf("INTEREST %d: %v", id, err)
		}
	}
	if add(maxAggregates) == nil {
		t.Error("there is no limit")
	}
	s.takeAggregates(rec, 0)
	if err := add(maxAggregates); err != nil {
		t.Errorf("after a Final: %v", err)
	}
}
