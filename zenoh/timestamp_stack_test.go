package zenoh

import (
	"bytes"
	"slices"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

const (
	pointSend    = InterceptionPointSend
	pointReceive = InterceptionPointReceive
)

var sendReceive = TimestampInstrumentation{Send: true, Receive: true}

type wantRecord struct {
	point InterceptionPoint
	node  *Session
}

// checkStack checks which node took each timestamp of a stack and that time
// does not go backwards; all nodes of a test share one clock.
func checkStack(t *testing.T, what string, stack TimestampStack, ok bool, want ...wantRecord) {
	t.Helper()
	if !ok {
		t.Errorf("%s has no timestamp stack", what)
		return
	}
	records := stack.Records()
	if len(records) != len(want) {
		t.Errorf("%s: %d records, want %d: %+v", what, len(records), len(want), records)
		return
	}
	var last uint64
	for i, r := range records {
		ts, ok := r.TimeStamp()
		if !ok || r.Point() != want[i].point || ts.Id().String() != want[i].node.ZId().String() {
			t.Errorf("%s: record %d = %v by %v, want %v by %v", what, i, r.Point(), ts.Id(), want[i].point, want[i].node.ZId())
		}
		if ts.Time() < last {
			t.Errorf("%s: record %d is earlier than the one before", what, i)
		}
		last = ts.Time()
	}
}

func sampleChan(t *testing.T, s *Session, ke KeyExpr) <-chan Sample {
	t.Helper()
	ch := make(chan Sample, 8)
	sub, err := s.DeclareSubscriber(ke, Closure[Sample]{Call: func(s Sample) { ch <- s }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Drop)
	return ch
}

func TestTimestampStackPubSub(t *testing.T) {
	client, peer := openClientPeer(t, "tcp/"+peerListenAddr(t), Config{}, Config{})
	ke, err := NewKeyExpr("demo/stack")
	if err != nil {
		t.Fatal(err)
	}
	local, remote := sampleChan(t, client, ke), sampleChan(t, peer, ke)
	pub, err := client.DeclarePublisher(ke, &PublisherOptions{TimestampInstrumentation: sendReceive})
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Drop()

	for _, tc := range []struct {
		name          string
		send          func() error
		points        TimestampInstrumentation
		local, remote []wantRecord
	}{
		{
			"put", func() error {
				return client.Put(ke, NewZBytesFromString("x"), &PutOptions{TimestampInstrumentation: sendReceive})
			}, sendReceive,
			[]wantRecord{{pointSend, client}, {pointReceive, client}},
			[]wantRecord{{pointSend, client}, {pointReceive, peer}},
		},
		{
			"delete", func() error {
				return client.Delete(ke, &PutOptions{TimestampInstrumentation: TimestampInstrumentation{Receive: true}})
			}, TimestampInstrumentation{Receive: true},
			[]wantRecord{{pointReceive, client}},
			[]wantRecord{{pointReceive, peer}},
		},
		{
			"route only", func() error {
				return client.Put(ke, NewZBytesFromString("x"), &PutOptions{TimestampInstrumentation: TimestampInstrumentation{Route: true}})
			}, TimestampInstrumentation{Route: true}, nil, nil,
		},
		{
			"publisher default", func() error { return pub.Put(NewZBytesFromString("x"), &PublisherOptions{IsExpress: true}) },
			sendReceive,
			[]wantRecord{{pointSend, client}, {pointReceive, client}},
			[]wantRecord{{pointSend, client}, {pointReceive, peer}},
		},
		{
			"publisher override", func() error {
				return pub.Delete(&PublisherOptions{TimestampInstrumentation: TimestampInstrumentation{Send: true}})
			}, TimestampInstrumentation{Send: true},
			[]wantRecord{{pointSend, client}},
			[]wantRecord{{pointSend, client}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.send(); err != nil {
				t.Fatal(err)
			}
			for _, side := range []struct {
				name string
				ch   <-chan Sample
				want []wantRecord
			}{{"local", local, tc.local}, {"remote", remote, tc.remote}} {
				stack, ok := receive(t, side.ch, side.name+" sample").TimestampStack()
				checkStack(t, side.name+" sample", stack, ok, side.want...)
				if got := stack.Instrumentation(); got != tc.points {
					t.Errorf("%s sample: instrumentation = %+v, want %+v", side.name, got, tc.points)
				}
			}
		})
	}

	if err := client.Put(ke, NewZBytesFromString("x"), nil); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []<-chan Sample{local, remote} {
		if stack, ok := receive(t, ch, "sample").TimestampStack(); ok {
			t.Errorf("a plain sample has a timestamp stack: %+v", stack)
		}
	}
}

func TestTimestampStackQueryReply(t *testing.T) {
	client, peer := openClientPeer(t, "tcp/"+peerListenAddr(t), Config{}, Config{})
	ke, err := NewKeyExpr("demo/stack")
	if err != nil {
		t.Fatal(err)
	}
	type queryStack struct {
		stack TimestampStack
		ok    bool
	}
	queries := make(chan queryStack, 1)
	for _, s := range []*Session{client, peer} {
		qbl, err := s.DeclareQueryable(ke, func(q *Query) {
			stack, ok := q.TimestampStack()
			queries <- queryStack{stack, ok}
			if q.Parameters() == "err" {
				_ = q.ReplyErr(NewZBytesFromString("no"), nil)
				return
			}
			_ = q.Reply(ke, NewZBytesFromString("yes"), nil)
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer qbl.Drop()
	}
	querier, err := client.DeclareQuerier(ke, &QuerierOptions{
		TimestampInstrumentation: sendReceive, AllowedDestination: LocalityRemote,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer querier.Drop()

	roundTrip := func(replier *Session) []wantRecord {
		return []wantRecord{{pointSend, client}, {pointReceive, replier}, {pointSend, replier}, {pointReceive, client}}
	}
	get := func(dest Locality, params string, i TimestampInstrumentation) func() (<-chan Reply, error) {
		return func() (<-chan Reply, error) {
			return client.Get(ke, &GetOptions{Parameters: params, AllowedDestination: dest, TimestampInstrumentation: i})
		}
	}
	for _, tc := range []struct {
		name  string
		get   func() (<-chan Reply, error)
		query int // how many of reply's records the query had
		reply []wantRecord
		isErr bool
	}{
		{"local", get(LocalitySessionLocal, "", sendReceive), 2, roundTrip(client), false},
		{"remote", get(LocalityRemote, "", sendReceive), 2, roundTrip(peer), false},
		{"local error", get(LocalitySessionLocal, "err", sendReceive), 2, roundTrip(client), true},
		{"remote error", get(LocalityRemote, "err", sendReceive), 2, roundTrip(peer), true},
		{"querier", func() (<-chan Reply, error) { return querier.Get(nil) }, 2, roundTrip(peer), false},
		{"querier override", func() (<-chan Reply, error) {
			return querier.Get(&QuerierGetOptions{TimestampInstrumentation: TimestampInstrumentation{Send: true}})
		}, 1, []wantRecord{{pointSend, client}, {pointSend, peer}}, false},
		{"none", get(LocalityRemote, "", TimestampInstrumentation{}), 0, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies, err := tc.get()
			if err != nil {
				t.Fatal(err)
			}
			q := receive(t, queries, "query")
			reply := receive(t, replies, "reply")
			expectRepliesClosed(t, replies)
			if reply.IsOk() == tc.isErr {
				t.Errorf("IsOk = %v, want %v", reply.IsOk(), !tc.isErr)
			}
			stack, ok := reply.TimestampStack()
			if tc.reply == nil {
				if q.ok || ok {
					t.Errorf("a plain query has a timestamp stack: %v, its reply: %v", q.ok, ok)
				}
				return
			}
			checkStack(t, "query", q.stack, q.ok, tc.reply[:tc.query]...)
			checkStack(t, "reply", stack, ok, tc.reply...)
			if s, isOk := reply.Sample(); isOk {
				stack, ok := s.TimestampStack()
				checkStack(t, "reply's sample", stack, ok, tc.reply...)
			}
		})
	}
}

func TestTimestampCallback(t *testing.T) {
	sentTime := func() []byte { return []byte("sent") }
	calls := 0 // of the client's callback
	contexts := make(chan TimestampContext, 1)
	client, peer := openClientPeer(t, "tcp/"+peerListenAddr(t), Config{
		TimestampCallback: func(TimestampContext) []byte { calls++; return sentTime() },
	}, Config{
		TimestampCallback: func(c TimestampContext) []byte {
			contexts <- c
			return []byte("received")
		},
	})
	ke, err := NewKeyExpr("demo/stack")
	if err != nil {
		t.Fatal(err)
	}
	samples := sampleChan(t, peer, ke)

	custom := func() (points []InterceptionPoint, times []string) {
		t.Helper()
		calls = 0
		if err := client.Put(ke, NewZBytesFromString("x"), &PutOptions{TimestampInstrumentation: sendReceive}); err != nil {
			t.Fatal(err)
		}
		if calls != 1 {
			t.Errorf("the client's callback ran %d times, want only for Send: it has no subscriber", calls)
		}
		if got := receive(t, contexts, "callback"); got.ZId.String() != peer.ZId().String() || got.Mode != ModePeer {
			t.Errorf("callback got %+v, want the peer's id and mode", got)
		}
		stack, _ := receive(t, samples, "sample").TimestampStack()
		for _, r := range stack.Records() {
			b, ok := r.Custom()
			if _, hasTS := r.TimeStamp(); !ok || hasTS {
				t.Errorf("record %+v is not custom", r)
			}
			points, times = append(points, r.Point()), append(times, string(b))
		}
		return points, times
	}
	if points, times := custom(); !slices.Equal(points, []InterceptionPoint{pointSend, pointReceive}) ||
		!slices.Equal(times, []string{"sent", "received"}) {
		t.Errorf("records = %v %q", points, times)
	}
	for name, f := range map[string]func() []byte{
		"returns nothing": func() []byte { return nil },
		"panics":          func() []byte { panic("no time") },
	} {
		sentTime = f
		if _, times := custom(); !slices.Equal(times, []string{"received"}) {
			t.Errorf("records = %q, want none from a callback that %s", times, name)
		}
	}
}

// A message can come with records this client does not understand, or with
// no room for another one.
func TestTimestampStackFromOtherNodes(t *testing.T) {
	router, sess := openMockSession(t)
	ke, err := NewKeyExpr("demo/stack")
	if err != nil {
		t.Fatal(err)
	}
	samples := sampleChan(t, sess, ke)
	inject := func(body []byte) Sample {
		t.Helper()
		router.inject(t, &wire.Push{
			KeyExpr: wire.WireExpr{Suffix: ke.String()},
			Body:    &wire.PutBody{Payload: []byte("x")},
			Extensions: []codec.Extension{{
				Header: codec.ExtHeader{ID: wire.ExtIDTimestampStack, Encoding: codec.ExtEncZBuf}, ZBuf: body,
			}},
		})
		return receive(t, samples, "sample")
	}

	stack, ok := inject([]byte{
		0x07, 0x04, // all points, four records
		0x02, 0x03, 0x05, 0x01, 0xAA, // Route at 5 by aa
		0x08, 0x03, 0x05, 0x01, 0xAA, // unknown point
		0x02, 0x01, 0x05, // malformed timestamp
		0x82, 0x01, 'c', // Route, custom
	}).TimestampStack()
	records := stack.Records()
	if !ok || len(records) != 3 {
		t.Fatalf("records = %+v, %v; want two Route and one Receive", records, ok)
	}
	if ts, ok := records[0].TimeStamp(); !ok || ts.Time() != 5 || records[0].Point() != InterceptionPointRoute {
		t.Errorf("first record = %+v", records[0])
	}
	if b, ok := records[1].Custom(); !ok || string(b) != "c" {
		t.Errorf("second record = %+v", records[1])
	}
	if ts, ok := records[2].TimeStamp(); !ok || ts.Id().String() != sess.ZId().String() || records[2].Point() != pointReceive {
		t.Errorf("last record = %+v", records[2])
	}

	full := append([]byte{0x04, 0xFF, 0x01}, bytes.Repeat([]byte{0x81, 0x01, 'c'}, 255)...)
	stack, _ = inject(full).TimestampStack()
	if n := len(stack.Records()); n != 255 {
		t.Errorf("a full stack has %d records, want 255", n)
	}

	if stack, ok := inject([]byte{0x00}).TimestampStack(); ok {
		t.Errorf("a malformed extension gave %+v", stack)
	}
}
