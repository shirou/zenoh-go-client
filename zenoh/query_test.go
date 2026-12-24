package zenoh

import (
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

func declareQueryable(t *testing.T, s *Session, key string, opts *QueryableOptions, h QueryHandler) *Queryable {
	t.Helper()
	q, err := s.DeclareQueryable(mustKeyExpr(t, key), h, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(q.Drop)
	return q
}

// Every optional part of a query crosses a real link, and the reply comes
// back with the query's QoS.
func TestQueryCarriesValueSourceInfoAndQoS(t *testing.T) {
	client, peer := openClientPeer(t, "tcp/"+peerListenAddr(t), Config{}, Config{})
	src := NewSourceInfo(NewEntityGlobalId(client.ZId(), 9), 1234)
	replySrc := NewSourceInfo(NewEntityGlobalId(peer.ZId(), 3), 5)
	ts := peer.NewTimestamp()
	declareQueryable(t, peer, "demo/value", nil, func(q *Query) {
		if p, ok := q.Payload(); !ok || p.String() != "question" {
			t.Errorf("Payload = %q, %v", p, ok)
		}
		if e, ok := q.Encoding(); !ok || e.String() != "text/plain;utf-8" {
			t.Errorf("Encoding = %v, %v", e, ok)
		}
		if si, ok := q.SourceInfo(); !ok || !si.Id().Equal(src.Id()) || si.Sn() != src.Sn() {
			t.Errorf("SourceInfo = %+v, %v; want %+v", si, ok, src)
		}
		if q.Priority() != PriorityInteractiveHigh || q.CongestionControl() != CongestionControlBlock || q.IsExpress() {
			t.Errorf("QoS = %v %v express=%v", q.Priority(), q.CongestionControl(), q.IsExpress())
		}
		if err := q.Reply(q.KeyExpr(), NewZBytesFromString("answer"), &QueryReplyOptions{
			IsExpress: true, TimeStamp: ts, HasTimeStamp: true, SourceInfo: replySrc, HasSourceInfo: true,
		}); err != nil {
			t.Error(err)
		}
	})

	replies, err := client.Get(mustKeyExpr(t, "demo/value"), &GetOptions{
		Payload: NewZBytesFromString("question"), HasPayload: true,
		Encoding: NewEncodingFromString("text/plain;utf-8"), HasEncoding: true,
		SourceInfo: src, HasSourceInfo: true,
		Priority: PriorityInteractiveHigh, HasPriority: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := receive(t, replies, "reply")
	s, ok := r.Sample()
	if !ok || s.Payload().String() != "answer" {
		t.Fatalf("reply = %+v", r)
	}
	if s.Priority() != PriorityInteractiveHigh || s.CongestionControl() != CongestionControlBlock || !s.IsExpress() {
		t.Errorf("reply QoS = %v %v express=%v", s.Priority(), s.CongestionControl(), s.IsExpress())
	}
	if got, ok := s.TimeStamp(); !ok || got.Time() != ts.Time() || !got.Id().Equal(peer.ZId()) {
		t.Errorf("reply timestamp = %+v, %v", got, ok)
	}
	if si, ok := s.SourceInfo(); !ok || !si.Id().Equal(replySrc.Id()) || si.Sn() != 5 {
		t.Errorf("reply SourceInfo = %+v, %v", si, ok)
	}
	expectRepliesClosed(t, replies)
}

func TestQueryValuePresence(t *testing.T) {
	router, sess := openMockSession(t)
	ke := mustKeyExpr(t, "demo/value")
	for _, tc := range []struct {
		name    string
		opts    *GetOptions
		want    bool
		enc     uint32
		payload string
	}{
		{"none", nil, false, 0, ""},
		{"payload only", &GetOptions{Payload: NewZBytesFromString("p"), HasPayload: true}, true, 0, "p"},
		{"empty payload", &GetOptions{HasPayload: true}, true, 0, ""},
		{"encoding only", &GetOptions{Encoding: Encoding{id: 7}, HasEncoding: true}, true, 7, ""},
	} {
		replies, err := sess.Get(ke, tc.opts)
		if err != nil {
			t.Fatal(err)
		}
		req := receive(t, router.requests, "REQUEST")
		enc, payload, ok := (&wire.QueryBody{Extensions: req.bodyExts}).Value()
		if ok != tc.want || enc.ID != tc.enc || string(payload) != tc.payload {
			t.Errorf("%s: value = %+v, %q, %v", tc.name, enc, payload, ok)
		}
		// Get blocks on congestion by default, and says so.
		if q := wire.FindQoS(req.extensions); q != (wire.QoS{Priority: wire.QoSPriorityData, DontDrop: true}) {
			t.Errorf("%s: request QoS = %+v", tc.name, q)
		}
		router.injectResponseFinal(t, req.requestID)
		expectRepliesClosed(t, replies)
	}
}

// openLonePeer opens a peer that no other node is connected to.
func openLonePeer(t *testing.T) *Session {
	t.Helper()
	return openPeer(t, "tcp/"+peerListenAddr(t), Config{})
}

func TestGetReachesQueryablesOfTheSameSession(t *testing.T) {
	client, peer := openClientPeer(t, "tcp/"+peerListenAddr(t), Config{}, Config{})
	answer := func(s string) QueryHandler {
		return func(q *Query) {
			if err := q.Reply(q.KeyExpr(), NewZBytesFromString(s), nil); err != nil {
				t.Error(err)
			}
		}
	}
	declareQueryable(t, client, "demo/both", nil, answer("local"))
	declareQueryable(t, client, "demo/**", &QueryableOptions{AllowedOrigin: LocalityRemote}, answer("not for own queries"))
	declareQueryable(t, peer, "demo/both", nil, answer("remote"))

	for _, tc := range []struct {
		dest Locality
		want []string
	}{
		{LocalityAny, []string{"local", "remote"}},
		{LocalitySessionLocal, []string{"local"}},
		{LocalityRemote, []string{"remote"}},
	} {
		replies, err := client.Get(mustKeyExpr(t, "demo/both"), &GetOptions{
			AllowedDestination: tc.dest, Consolidation: ConsolidationNone, HasConsolidation: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		got := collect(t, replies)
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%v: replies = %q, want %q", tc.dest, got, tc.want)
		}
	}
}

func TestSessionLocalTrafficNeedsNoLink(t *testing.T) {
	s := openLonePeer(t)
	ke := mustKeyExpr(t, "demo/local")
	fifo := NewFifoChannel[Sample](4)
	sub, err := s.DeclareSubscriber(ke, fifo, &SubscriberOptions{AllowedOrigin: LocalitySessionLocal})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()
	if err := s.Put(ke, NewZBytesFromString("v"), &PutOptions{AllowedDestination: LocalitySessionLocal}); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, sub.Handler().(<-chan Sample), "sample").Payload().String(); got != "v" {
		t.Errorf("payload = %q", got)
	}

	declareQueryable(t, s, "demo/local", &QueryableOptions{AllowedOrigin: LocalitySessionLocal}, func(q *Query) {
		_ = q.ReplyErr(NewZBytesFromString("bad"), nil)
	})
	replies, err := s.Get(ke, &GetOptions{AllowedDestination: LocalitySessionLocal})
	if err != nil {
		t.Fatal(err)
	}
	if msg, _, ok := receive(t, replies, "reply").Err(); !ok || msg.String() != "bad" {
		t.Errorf("error reply = %q, %v", msg, ok)
	}
	expectRepliesClosed(t, replies)
}

// A query ends even when its handler panics, and the next one is handled.
func TestQueryHandlerPanicIsAnErrorReply(t *testing.T) {
	s := openLonePeer(t)
	declareQueryable(t, s, "demo/panic", nil, func(q *Query) { panic("boom") })
	for range 2 {
		replies, err := s.Get(mustKeyExpr(t, "demo/panic"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, ok := receive(t, replies, "reply").Err(); !ok {
			t.Error("the reply is not an error")
		}
		expectRepliesClosed(t, replies)
	}
}

func expectRejected(t *testing.T, replies <-chan Reply) {
	t.Helper()
	if msg, _, ok := receive(t, replies, "reply").Err(); !ok || msg.String() != "queryable is overloaded" {
		t.Errorf("error reply = %q, %v", msg, ok)
	}
	expectRepliesClosed(t, replies)
}

// A query that finds the queue full ends at once, with an error, instead of
// leaving the querier to its timeout.
func TestQueryableRejectsQueriesWhenFull(t *testing.T) {
	s := openLonePeer(t)
	started, release := make(chan struct{}, 1), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	declareQueryable(t, s, "demo/full", nil, func(q *Query) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		_ = q.Reply(q.KeyExpr(), NewZBytesFromString("answer"), nil)
	})
	get := func() <-chan Reply {
		replies, err := s.Get(mustKeyExpr(t, "demo/full"), nil)
		if err != nil {
			t.Fatal(err)
		}
		return replies
	}
	accepted := []<-chan Reply{get()}
	receive(t, started, "first query")
	for range 32 {
		accepted = append(accepted, get())
	}
	// In a goroutine, because Get itself hangs if a full queue blocks.
	overflow, ke := make(chan (<-chan Reply), 1), mustKeyExpr(t, "demo/full")
	go func() {
		replies, err := s.Get(ke, nil)
		if err != nil {
			t.Error(err)
		}
		overflow <- replies
	}()
	expectRejected(t, receive(t, overflow, "Get beyond the queue"))
	unblock()
	for i, replies := range accepted {
		if got := collect(t, replies); !slices.Equal(got, []string{"answer"}) {
			t.Errorf("query %d got %q", i, got)
		}
	}
}

func declareQueryableWithHandler(t *testing.T, s *Session, key string, h Handler[*Query]) *Queryable {
	t.Helper()
	q, err := s.DeclareQueryableWithHandler(mustKeyExpr(t, key), h, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(q.Drop)
	return q
}

func mustGet(t *testing.T, s *Session, key string) <-chan Reply {
	t.Helper()
	replies, err := s.Get(mustKeyExpr(t, key), nil)
	if err != nil {
		t.Fatal(err)
	}
	return replies
}

// Queries can be answered in any order, and after the queryable is gone, even
// when they were still in the channel then. Each one lasts until its own Drop.
func TestQueriesAnsweredLater(t *testing.T) {
	client, peer := openClientPeer(t, "tcp/"+peerListenAddr(t), Config{}, Config{})
	qbl := declareQueryableWithHandler(t, peer, "demo/later/*", NewFifoChannel[*Query](4))
	first := mustGet(t, client, "demo/later/1")
	q1 := receive(t, qbl.Handler(), "first query")
	second := mustGet(t, client, "demo/later/2")
	if err := waitForCondition(2*time.Second, func() bool { return len(qbl.Handler()) == 1 }); err != nil {
		t.Fatal("the second query did not arrive")
	}
	qbl.Drop()
	q2 := receive(t, qbl.Handler(), "second query")
	if _, ok := <-qbl.Handler(); ok {
		t.Error("the channel is open after Queryable.Drop")
	}

	answer := func(q *Query, replies <-chan Reply, want string) {
		t.Helper()
		if err := q.Reply(q.KeyExpr(), NewZBytesFromString(want), nil); err != nil {
			t.Fatal(err)
		}
		q.Drop()
		q.Drop()
		if got := collect(t, replies); !slices.Equal(got, []string{want}) {
			t.Errorf("replies = %q, want %q", got, want)
		}
		if err := q.Reply(q.KeyExpr(), NewZBytesFromString("late"), nil); !errors.Is(err, ErrAlreadyDropped) {
			t.Errorf("Reply after Drop = %v, want ErrAlreadyDropped", err)
		}
	}
	answer(q2, second, "two")
	answer(q1, first, "one")
}

// A callback hands its queries to goroutines, which answer them all at the
// same time; one query is also answered from several of them.
func TestQueriesAnsweredInParallel(t *testing.T) {
	const queries, repliesPerQuery = 8, 4
	client, peer := openClientPeer(t, "tcp/"+peerListenAddr(t), Config{}, Config{})
	var arrived sync.WaitGroup
	arrived.Add(queries)
	declareQueryableWithHandler(t, peer, "demo/parallel/*", Closure[*Query]{Call: func(q *Query) {
		arrived.Done()
		go func() {
			defer q.Drop()
			arrived.Wait()
			var replies sync.WaitGroup
			for range repliesPerQuery {
				replies.Go(func() {
					if err := q.Reply(q.KeyExpr(), NewZBytesFromString(q.KeyExpr().String()), nil); err != nil {
						t.Error(err)
					}
				})
			}
			replies.Wait()
		}()
	}})
	gets := map[string]<-chan Reply{}
	for i := range queries {
		key := "demo/parallel/" + strconv.Itoa(i)
		replies, err := client.Get(mustKeyExpr(t, key), &GetOptions{Consolidation: ConsolidationNone, HasConsolidation: true})
		if err != nil {
			t.Fatal(err)
		}
		gets[key] = replies
	}
	for key, replies := range gets {
		if got, want := collect(t, replies), slices.Repeat([]string{key}, repliesPerQuery); !slices.Equal(got, want) {
			t.Errorf("replies on %s = %q", key, got)
		}
	}
}

// A query that a full channel drops ends with an error, and the others are
// still answered.
func TestQueryChannelsRejectWhatTheyDrop(t *testing.T) {
	for _, tc := range []struct {
		name     string
		handler  Handler[*Query]
		rejected int
	}{
		{"fifo", NewFifoChannel[*Query](1), 1},
		{"ring", NewRingChannel[*Query](1), 0},
		{"pointer to fifo", &FifoChannel[*Query]{Capacity: 1}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openLonePeer(t)
			qbl := declareQueryableWithHandler(t, s, "demo/overflow", tc.handler)
			gets := []<-chan Reply{mustGet(t, s, "demo/overflow"), mustGet(t, s, "demo/overflow")}
			expectRejected(t, gets[tc.rejected])
			receive(t, qbl.Handler(), "query").Drop()
			expectRepliesClosed(t, gets[1-tc.rejected])
		})
	}
}

// The router numbers its requests anew on every link, so an answer that comes
// after a reconnect must not go out on the new link.
func TestReplyAfterReconnectFails(t *testing.T) {
	router, s := openMockSession(t, fastReconnect)
	qbl := declareQueryableWithHandler(t, s, "demo/reconnect", NewFifoChannel[*Query](4))
	expectDeclared(t, router.declaredQ, "demo/reconnect")
	router.injectRequest(t, 1, "demo/reconnect", "")
	old := receive(t, qbl.Handler(), "query on the first link")

	_ = router.currentConn().Close()
	expectDeclared(t, router.declaredQ, "demo/reconnect")
	router.injectRequest(t, 1, "demo/reconnect", "")
	current := receive(t, qbl.Handler(), "query on the second link")

	if err := old.Reply(old.KeyExpr(), NewZBytesFromString("old"), nil); !errors.Is(err, ErrConnectionLost) {
		t.Errorf("Reply on a lost link = %v, want ErrConnectionLost", err)
	}
	old.Drop()
	if err := current.Reply(current.KeyExpr(), NewZBytesFromString("current"), nil); err != nil {
		t.Fatal(err)
	}
	if got := receive(t, router.responses, "RESPONSE"); string(got.payload) != "current" {
		t.Errorf("the router received %q, want the answer to the current query", got.payload)
	}
	if len(router.finals) != 0 {
		t.Error("dropping the old query ended the current one")
	}
	current.Drop()
	receive(t, router.finals, "RESPONSE_FINAL")
}

func TestReplyKeyMustMatchTheQuery(t *testing.T) {
	client, peer := openClientPeer(t, "tcp/"+peerListenAddr(t), Config{}, Config{})
	errs := make(chan error, 1)
	other := mustKeyExpr(t, "demo/other")
	declareQueryable(t, peer, "demo/key", nil, func(q *Query) {
		errs <- q.Reply(other, NewZBytesFromString("x"), nil)
	})
	for _, tc := range []struct {
		accept ReplyKeyExpr
		params string
		err    error
		want   []string
	}{
		{ReplyKeyExprMatchingQuery, "", ErrReplyKeyMismatch, nil},
		{ReplyKeyExprAny, "", nil, []string{"x"}},
		{ReplyKeyExprAny, "a=1", nil, []string{"x"}},
	} {
		replies, err := client.Get(mustKeyExpr(t, "demo/key"), &GetOptions{AcceptReplies: tc.accept, Parameters: tc.params})
		if err != nil {
			t.Fatal(err)
		}
		if err := receive(t, errs, "Reply result"); !errors.Is(err, tc.err) {
			t.Errorf("Reply = %v, want %v", err, tc.err)
		}
		if got := collect(t, replies); !slices.Equal(got, tc.want) {
			t.Errorf("replies = %q, want %q", got, tc.want)
		}
	}
}

// The querier does not rely on the replier to check the key.
func TestGetDropsRepliesOnOtherKeys(t *testing.T) {
	router, sess := openMockSession(t)
	replies, err := sess.Get(mustKeyExpr(t, "demo/a"), nil)
	if err != nil {
		t.Fatal(err)
	}
	req := receive(t, router.requests, "REQUEST")
	router.injectReply(t, req.requestID, "demo/b", "wrong")
	router.injectReply(t, req.requestID, "demo/a", "right")
	router.injectResponseFinal(t, req.requestID)
	if got := collect(t, replies); !slices.Equal(got, []string{"right"}) {
		t.Errorf("replies = %q", got)
	}
}

func TestSampleMetadata(t *testing.T) {
	client, peer := openClientPeer(t, "tcp/"+peerListenAddr(t), Config{}, Config{})
	ke := mustKeyExpr(t, "demo/meta")
	pub, err := client.DeclarePublisher(ke, &PublisherOptions{Priority: PriorityDataHigh, HasPriority: true})
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Drop()
	src := NewSourceInfo(pub.Id(), 7)
	ts := client.NewTimestamp()

	for name, s := range map[string]*Session{"local": client, "remote": peer} {
		ch := subscribe(t, s, ke.String())
		if err := pub.Put(NewZBytesFromString("v"), &PublisherOptions{
			CongestionControl: CongestionControlBlock, HasCongestion: true, IsExpress: true,
			TimeStamp: ts, HasTimeStamp: true, SourceInfo: src, HasSourceInfo: true,
		}); err != nil {
			t.Fatal(err)
		}
		got := receive(t, ch, name+" sample")
		if got.Priority() != PriorityDataHigh || got.CongestionControl() != CongestionControlBlock || !got.IsExpress() {
			t.Errorf("%s: QoS = %v %v express=%v", name, got.Priority(), got.CongestionControl(), got.IsExpress())
		}
		if g, ok := got.TimeStamp(); !ok || g.Time() != ts.Time() || !g.Id().Equal(client.ZId()) {
			t.Errorf("%s: timestamp = %+v, %v", name, g, ok)
		}
		if si, ok := got.SourceInfo(); !ok || !si.Id().Equal(pub.Id()) || si.Sn() != 7 {
			t.Errorf("%s: SourceInfo = %+v, %v", name, si, ok)
		}

		if err := pub.Delete(&PublisherOptions{SourceInfo: src, HasSourceInfo: true}); err != nil {
			t.Fatal(err)
		}
		got = receive(t, ch, name+" delete")
		if _, ok := got.SourceInfo(); !ok || got.Kind() != SampleKindDelete || got.CongestionControl() != CongestionControlDrop {
			t.Errorf("%s: delete = %+v", name, got)
		}
	}
}

// A sample from a publisher that sets nothing has the protocol defaults.
func TestSampleDefaultQoS(t *testing.T) {
	router, sess := openMockSession(t)
	samples := subscribe(t, sess, "demo/**")
	receive(t, router.declared, "D_SUBSCRIBER")
	router.inject(t, &wire.Push{KeyExpr: wire.WireExpr{Suffix: "demo/a"}, Body: &wire.PutBody{},
		Extensions: []codec.Extension{}})
	got := receive(t, samples, "sample")
	if got.Priority() != PriorityDefault || got.CongestionControl() != CongestionControlDrop || got.IsExpress() {
		t.Errorf("QoS = %v %v express=%v", got.Priority(), got.CongestionControl(), got.IsExpress())
	}
	if _, ok := got.SourceInfo(); ok {
		t.Error("the sample reports a SourceInfo it did not carry")
	}
}

func TestNewTimestamp(t *testing.T) {
	s := openLonePeer(t)
	before := time.Now()
	prev := s.NewTimestamp()
	if d := prev.SystemTime().Sub(before); d < -time.Microsecond || d > time.Second {
		t.Errorf("timestamp is %v away from the system clock", d)
	}
	if !prev.Id().Equal(s.ZId()) {
		t.Errorf("Id = %v, want %v", prev.Id(), s.ZId())
	}
	for range 1000 {
		next := s.NewTimestamp()
		if next.Time() <= prev.Time() {
			t.Fatalf("timestamp %d follows %d", next.Time(), prev.Time())
		}
		prev = next
	}
	at := time.Unix(1_700_000_000, 999_999_999)
	if d := at.Sub(NewTimeStamp(ntp64(at), s.ZId()).SystemTime()); d < 0 || d > time.Nanosecond {
		t.Errorf("NTP64 round trip is off by %v", d)
	}
}
