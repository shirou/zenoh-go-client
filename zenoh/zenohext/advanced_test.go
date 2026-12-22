package zenohext

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

const testTimeout = 5 * time.Second

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(testTimeout):
		t.Fatalf("no %s within %v", what, testTimeout)
		panic("unreachable")
	}
}

// expectPayloads reads one sample per wanted payload and compares.
func expectPayloads(t *testing.T, ch <-chan zenoh.Sample, want ...string) {
	t.Helper()
	var got []string
	for range want {
		got = append(got, receive(t, ch, fmt.Sprintf("sample after %q", got)).Payload().String())
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func expectNothing[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Errorf("unexpected %s: %+v", what, v)
	case <-time.After(100 * time.Millisecond):
	}
}

func mustKeyExpr(t *testing.T, s string) zenoh.KeyExpr {
	t.Helper()
	ke, err := zenoh.NewKeyExpr(s)
	if err != nil {
		t.Fatal(err)
	}
	return ke
}

func open(t *testing.T, cfg zenoh.Config) *zenoh.Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()
	cfg.Scouting = zenoh.ScoutingConfig{MulticastMode: zenoh.MulticastOff}
	s, err := zenoh.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func freeEndpoint(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return "tcp/" + l.Addr().String()
}

// openPair opens two peers linked to each other.
func openPair(t *testing.T) (a, b *zenoh.Session) {
	t.Helper()
	endpoint := freeEndpoint(t)
	b = open(t, zenoh.Config{Mode: zenoh.ModePeer, ListenEndpoints: []string{endpoint}})
	a = open(t, zenoh.Config{Mode: zenoh.ModePeer, Endpoints: []string{endpoint}})
	for deadline := time.Now().Add(testTimeout); len(a.PeersZId()) == 0 || len(b.PeersZId()) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the peers did not connect")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return a, b
}

func declarePub(t *testing.T, s *zenoh.Session, key string, opts *AdvancedPublisherOptions) *AdvancedPublisher {
	t.Helper()
	p, err := Ext(s).DeclareAdvancedPublisher(mustKeyExpr(t, key), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Drop)
	return p
}

func declareSub(t *testing.T, s *zenoh.Session, key string, opts *AdvancedSubscriberOptions) (*AdvancedSubscriber, <-chan zenoh.Sample, <-chan Miss) {
	t.Helper()
	a, err := Ext(s).DeclareAdvancedSubscriber(mustKeyExpr(t, key), zenoh.NewFifoChannel[zenoh.Sample](256), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Drop)
	l, err := a.DeclareSampleMissListener(zenoh.NewFifoChannel[Miss](16))
	if err != nil {
		t.Fatal(err)
	}
	return a, a.Handler().(<-chan zenoh.Sample), l.Handler().(<-chan Miss)
}

func put(t *testing.T, p *AdvancedPublisher, payloads ...string) {
	t.Helper()
	for _, s := range payloads {
		if err := p.Put(zenoh.NewZBytesFromString(s), nil); err != nil {
			t.Fatal(err)
		}
	}
}

// putBefore publishes samples and waits until session to has received them,
// so that a subscriber declared there next does not see them live.
func putBefore(t *testing.T, p *AdvancedPublisher, to *zenoh.Session, payloads ...string) {
	t.Helper()
	probe, err := to.DeclareSubscriber(p.KeyExpr(), zenoh.NewFifoChannel[zenoh.Sample](16))
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Drop()
	put(t, p, payloads...)
	expectPayloads(t, probe.Handler().(<-chan zenoh.Sample), payloads...)
}

// lose publishes samples that reach the cache but not the other session.
func lose(t *testing.T, p *AdvancedPublisher, payloads ...string) {
	t.Helper()
	p.defaults.AllowedDestination = zenoh.LocalitySessionLocal
	defer func() { p.defaults.AllowedDestination = zenoh.LocalityAny }()
	put(t, p, payloads...)
}

func cacheOf(n int) *AdvancedPublisherCacheOptions {
	return &AdvancedPublisherCacheOptions{MaxSamples: n}
}

var missDetection = &AdvancedPublisherSampleMissDetectionOptions{}

func TestHistory(t *testing.T) {
	for _, tc := range []struct {
		name     string
		numbered *AdvancedPublisherSampleMissDetectionOptions
		history  AdvancedSubscriberHistoryOptions
		want     []string
	}{
		{"numbered", missDetection, AdvancedSubscriberHistoryOptions{}, []string{"2", "3", "4", "live"}},
		{"timestamped", nil, AdvancedSubscriberHistoryOptions{}, []string{"2", "3", "4", "live"}},
		{"numbered, max", missDetection, AdvancedSubscriberHistoryOptions{MaxSamples: 2}, []string{"3", "4", "live"}},
		{"timestamped, max", nil, AdvancedSubscriberHistoryOptions{MaxSamples: 1}, []string{"4", "live"}},
		{"recent", missDetection, AdvancedSubscriberHistoryOptions{MaxAge: time.Hour}, []string{"2", "3", "4", "live"}},
		{"too old", missDetection, AdvancedSubscriberHistoryOptions{MaxAge: time.Nanosecond}, []string{"live"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := openPair(t)
			p := declarePub(t, a, "demo/adv", &AdvancedPublisherOptions{Cache: cacheOf(3), SampleMissDetection: tc.numbered})
			putBefore(t, p, b, "1", "2", "3", "4")
			sub, samples, misses := declareSub(t, b, "demo/**", &AdvancedSubscriberOptions{History: &tc.history})
			expectPayloads(t, samples, tc.want[:len(tc.want)-1]...)
			waitIdle(t, sub)
			put(t, p, "live")
			expectPayloads(t, samples, "live")
			expectNothing(t, samples, "sample")
			expectNothing(t, misses, "miss")
		})
	}
}

// waitIdle waits until the subscriber has no query in flight and its
// session told the other one about it.
func waitIdle(t *testing.T, a *AdvancedSubscriber) {
	t.Helper()
	for deadline := time.Now().Add(testTimeout); ; time.Sleep(5 * time.Millisecond) {
		a.mu.Lock()
		n := a.stream.globalQueries
		for _, s := range a.stream.sources {
			n += s.queries
		}
		a.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d queries still in flight", n)
		}
	}
}

func TestCachedSampleKeepsItsMetadata(t *testing.T) {
	a, b := openPair(t)
	p := declarePub(t, a, "demo/adv", &AdvancedPublisherOptions{Cache: cacheOf(2), SampleMissDetection: missDetection})
	if err := p.Put(zenoh.NewZBytesFromString("x"), &AdvancedPublisherPutOptions{
		Encoding: zenoh.NewEncodingFromString("text/plain"), HasEncoding: true,
		Attachment: zenoh.NewZBytesFromString("att"), HasAttachment: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.Delete(nil); err != nil {
		t.Fatal(err)
	}
	_, samples, _ := declareSub(t, b, "demo/adv", &AdvancedSubscriberOptions{History: &AdvancedSubscriberHistoryOptions{}})

	s := receive(t, samples, "cached put")
	if s.KeyExpr().String() != "demo/adv" {
		t.Errorf("key = %s", s.KeyExpr())
	}
	if e, _ := s.Encoding(); e.String() != "text/plain" {
		t.Errorf("encoding = %v", e)
	}
	if att, _ := s.Attachment(); att.String() != "att" {
		t.Errorf("attachment = %q", att)
	}
	if si, ok := s.SourceInfo(); !ok || !si.Id().Equal(p.Id()) || si.Sn() != 0 {
		t.Errorf("source info = %+v, %v", si, ok)
	}
	if ts, ok := s.TimeStamp(); !ok || !ts.Id().Equal(a.ZId()) {
		t.Errorf("timestamp = %+v, %v", ts, ok)
	}
	if s = receive(t, samples, "cached delete"); s.Kind() != zenoh.SampleKindDelete {
		t.Errorf("second sample = %+v, want a delete", s)
	}
}

func TestLatePublisherHistory(t *testing.T) {
	for _, numbered := range []*AdvancedPublisherSampleMissDetectionOptions{missDetection, nil} {
		t.Run(fmt.Sprintf("numbered=%v", numbered != nil), func(t *testing.T) {
			a, b := openPair(t)
			_, samples, _ := declareSub(t, b, "demo/*", &AdvancedSubscriberOptions{
				History: &AdvancedSubscriberHistoryOptions{DetectLatePublishers: true},
			})
			p := declarePub(t, a, "demo/adv", &AdvancedPublisherOptions{Cache: cacheOf(5), SampleMissDetection: numbered})
			lose(t, p, "1", "2")
			// Detection starts after the history exists, as when a link to
			// an existing publisher comes up.
			eid := eidTimestamp
			if numbered != nil {
				eid = fmt.Sprint(p.Id().EntityId())
			}
			key, err := entityKey(p.KeyExpr(), entityPub, p.Id().ZId(), eid, mustKeyExpr(t, "meta/data"))
			if err != nil {
				t.Fatal(err)
			}
			p.cache.drop()
			if p.cache.queryable, err = a.DeclareQueryable(key, p.cache.answer, nil); err != nil {
				t.Fatal(err)
			}
			if p.token, err = a.Liveliness().DeclareToken(key, nil); err != nil {
				t.Fatal(err)
			}
			expectPayloads(t, samples, "1", "2")
		})
	}
}

func TestRecoveryOfLostSamples(t *testing.T) {
	a, b := openPair(t)
	p := declarePub(t, a, "demo/adv", &AdvancedPublisherOptions{Cache: cacheOf(3), SampleMissDetection: missDetection})
	_, samples, misses := declareSub(t, b, "demo/adv", &AdvancedSubscriberOptions{Recovery: &AdvancedSubscriberRecoveryOptions{}})
	put(t, p, "0")
	expectPayloads(t, samples, "0")

	lose(t, p, "1", "2")
	put(t, p, "3")
	expectPayloads(t, samples, "1", "2", "3")
	expectNothing(t, misses, "miss")

	// The cache no longer has the first two of these.
	lose(t, p, "4", "5", "6", "7")
	put(t, p, "8")
	expectPayloads(t, samples, "6", "7", "8")
	if m := receive(t, misses, "miss"); m.Nb != 2 || !m.Source.Equal(p.Id()) {
		t.Errorf("miss = %+v, want 2 samples of %v", m, p.Id())
	}
}

func TestMissesWithoutRecovery(t *testing.T) {
	a, b := openPair(t)
	p := declarePub(t, a, "demo/adv", &AdvancedPublisherOptions{SampleMissDetection: missDetection})
	_, samples, misses := declareSub(t, b, "demo/adv", nil)
	put(t, p, "0")
	expectPayloads(t, samples, "0")
	lose(t, p, "1", "2", "3")
	put(t, p, "4")
	expectPayloads(t, samples, "4")
	if m := receive(t, misses, "miss"); m.Nb != 3 {
		t.Errorf("miss = %+v, want 3 samples", m)
	}
}

func TestRecoveryOfTheLastSample(t *testing.T) {
	const period = 20 * time.Millisecond
	for _, tc := range []struct {
		name string
		pub  HeartbeatMode
		sub  LastSampleMissDetectionMode
	}{
		{"periodic heartbeat", HeartbeatModePeriodic(period), LastSampleMissDetectionModeHeartbeat()},
		{"sporadic heartbeat", HeartbeatModeSporadic(period), LastSampleMissDetectionModeHeartbeat()},
		{"periodic queries", HeartbeatModeNone(), LastSampleMissDetectionModePeriodicQueries(period)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := openPair(t)
			p := declarePub(t, a, "demo/adv", &AdvancedPublisherOptions{
				Cache: cacheOf(5), SampleMissDetection: &AdvancedPublisherSampleMissDetectionOptions{HeartbeatMode: tc.pub},
			})
			_, samples, misses := declareSub(t, b, "demo/**", &AdvancedSubscriberOptions{
				Recovery: &AdvancedSubscriberRecoveryOptions{LastSampleMissDetection: tc.sub},
			})
			put(t, p, "0")
			expectPayloads(t, samples, "0")
			lose(t, p, "1", "2")
			expectPayloads(t, samples, "1", "2")
			expectNothing(t, samples, "sample")
			expectNothing(t, misses, "miss")
		})
	}
}

func TestSameSession(t *testing.T) {
	a, _ := openPair(t)
	p := declarePub(t, a, "demo/adv", &AdvancedPublisherOptions{
		Cache: cacheOf(5), SampleMissDetection: &AdvancedPublisherSampleMissDetectionOptions{HeartbeatMode: HeartbeatModePeriodic(5 * time.Millisecond)},
	})
	put(t, p, "0", "1")
	_, samples, _ := declareSub(t, a, "demo/adv", &AdvancedSubscriberOptions{History: &AdvancedSubscriberHistoryOptions{}})
	expectPayloads(t, samples, "0", "1")

	// The keys the publisher uses itself stay out of a plain subscriber.
	plain, err := a.DeclareSubscriber(mustKeyExpr(t, "**"), zenoh.NewFifoChannel[zenoh.Sample](16))
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Drop()
	expectNothing(t, plain.Handler().(<-chan zenoh.Sample), "heartbeat")
}

func TestDetection(t *testing.T) {
	a, b := openPair(t)
	sub, _, _ := declareSub(t, b, "demo/**", &AdvancedSubscriberOptions{
		SubscriberDetection: true, SubscriberDetectionMetadata: mustKeyExpr(t, "s/1"),
	})
	live, err := sub.DetectPublishers(zenoh.NewFifoChannel[zenoh.Sample](4), &zenoh.LivelinessSubscriberOptions{History: true})
	if err != nil {
		t.Fatal(err)
	}
	defer live.Drop()
	p := declarePub(t, a, "demo/adv", &AdvancedPublisherOptions{PublisherDetection: true})
	ch := live.Handler().(<-chan zenoh.Sample)
	want := fmt.Sprintf("demo/adv/@adv/pub/%s/uhlc/_", a.ZId())
	if got := receive(t, ch, "token"); got.KeyExpr().String() != want || got.Kind() != zenoh.SampleKindPut {
		t.Errorf("token = %v on %s, want %s", got.Kind(), got.KeyExpr(), want)
	}
	p.Drop()
	if got := receive(t, ch, "token removal"); got.Kind() != zenoh.SampleKindDelete {
		t.Errorf("token = %v, want its removal", got.Kind())
	}
	if want := fmt.Sprintf("demo/**/@adv/sub/%s/%d/s/1", b.ZId(), sub.Id().EntityId()); sub.token.KeyExpr().String() != want {
		t.Errorf("subscriber token = %s, want %s", sub.token.KeyExpr(), want)
	}
}

func TestDropEndsEverything(t *testing.T) {
	a, b := openPair(t)
	p := declarePub(t, a, "demo/adv", &AdvancedPublisherOptions{
		Cache: cacheOf(5), SampleMissDetection: &AdvancedPublisherSampleMissDetectionOptions{HeartbeatMode: HeartbeatModePeriodic(time.Millisecond)},
	})
	sub, samples, misses := declareSub(t, b, "demo/adv", &AdvancedSubscriberOptions{
		History:  &AdvancedSubscriberHistoryOptions{DetectLatePublishers: true},
		Recovery: &AdvancedSubscriberRecoveryOptions{LastSampleMissDetection: LastSampleMissDetectionModePeriodicQueries(time.Millisecond)},
	})
	put(t, p, "0")
	expectPayloads(t, samples, "0")
	sub.Drop()
	sub.Drop()
	put(t, p, "1")
	if _, ok := <-samples; ok {
		t.Error("a sample arrived after Drop")
	}
	if _, ok := <-misses; ok {
		t.Error("a miss was reported after Drop")
	}
	if _, err := sub.DeclareSampleMissListener(zenoh.NewFifoChannel[Miss](1)); !errors.Is(err, zenoh.ErrAlreadyDropped) {
		t.Errorf("DeclareSampleMissListener after Drop = %v", err)
	}
	p.Drop()
	p.Drop()
	if err := p.Put(zenoh.NewZBytesFromString("2"), nil); !errors.Is(err, zenoh.ErrAlreadyDropped) {
		t.Errorf("Put after Drop = %v", err)
	}
}

// Drop waits for the callbacks, which may call Drop as well.
func TestDropFromCallbackDuringDrop(t *testing.T) {
	s, _ := openPair(t)
	ke := mustKeyExpr(t, "demo/adv")
	var returned atomic.Int32 // Drop calls in callbacks
	pub, err := Ext(s).DeclareAdvancedPublisher(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pub.DeclareMatchingListener(zenoh.Closure[zenoh.MatchingStatus]{Drop: func() {
		pub.Drop()
		returned.Add(1)
	}}); err != nil {
		t.Fatal(err)
	}
	var sub *AdvancedSubscriber
	sub, err = Ext(s).DeclareAdvancedSubscriber(ke, zenoh.Closure[zenoh.Sample]{Drop: func() {
		sub.Drop()
		returned.Add(1)
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, drop := range map[string]func(){"publisher": pub.Drop, "subscriber": sub.Drop} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			drop()
		}()
		receive(t, done, "return from Drop of the "+name)
	}
	if n := returned.Load(); n != 2 {
		t.Errorf("%d callbacks ran, want 2", n)
	}
}

func TestDropAfterSessionClose(t *testing.T) {
	a, b := openPair(t)
	p := declarePub(t, a, "demo/adv", &AdvancedPublisherOptions{
		Cache: cacheOf(5), PublisherDetection: true,
		SampleMissDetection: &AdvancedPublisherSampleMissDetectionOptions{HeartbeatMode: HeartbeatModePeriodic(time.Millisecond)},
	})
	sub, samples, _ := declareSub(t, b, "demo/adv", &AdvancedSubscriberOptions{
		History:             &AdvancedSubscriberHistoryOptions{DetectLatePublishers: true},
		Recovery:            &AdvancedSubscriberRecoveryOptions{LastSampleMissDetection: LastSampleMissDetectionModeHeartbeat()},
		SubscriberDetection: true,
	})
	put(t, p, "0")
	expectPayloads(t, samples, "0")
	_ = a.Close()
	_ = b.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Drop()
		sub.Drop()
	}()
	receive(t, done, "return from Drop")
}

func TestAdvancedPublisherTimestampInstrumentation(t *testing.T) {
	s := open(t, zenoh.Config{Mode: zenoh.ModePeer, ListenEndpoints: []string{freeEndpoint(t)}})
	ke := mustKeyExpr(t, "demo/adv/stack")
	sub, err := s.DeclareSubscriber(ke, zenoh.NewFifoChannel[zenoh.Sample](4))
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()
	send, receiveOnly := zenoh.TimestampInstrumentation{Send: true}, zenoh.TimestampInstrumentation{Receive: true}
	pub := declarePub(t, s, "demo/adv/stack", &AdvancedPublisherOptions{
		PublisherOptions: zenoh.PublisherOptions{TimestampInstrumentation: send},
	})
	for _, tc := range []struct {
		opts *AdvancedPublisherPutOptions
		want zenoh.TimestampInstrumentation
	}{
		{nil, send},
		{&AdvancedPublisherPutOptions{}, send},
		{&AdvancedPublisherPutOptions{TimestampInstrumentation: receiveOnly}, receiveOnly},
	} {
		if err := pub.Put(zenoh.NewZBytesFromString("x"), tc.opts); err != nil {
			t.Fatal(err)
		}
		stack, _ := receive(t, sub.Handler().(<-chan zenoh.Sample), "sample").TimestampStack()
		if got := stack.Instrumentation(); got != tc.want {
			t.Errorf("with %+v: instrumentation = %+v, want %+v", tc.opts, got, tc.want)
		}
	}
}
