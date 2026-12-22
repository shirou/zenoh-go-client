package zenoh

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/testutil"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

func TestOpenSessionAndPut(t *testing.T) {
	_, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/test")
	if err := sess.Put(ke, NewZBytesFromString("hello"), nil); err != nil {
		t.Fatal(err)
	}
}

// TestSessionPutDeliversToOwnSubscriber pins zenoh-rust's default
// Locality::Any: a Put on a session-owned key reaches a subscriber
// declared on the same session, without depending on a wire round-
// trip through the router. The mock router never echoes our PUSH
// back, so the only way the sample arrives is via local dispatch.
func TestSessionPutDeliversToOwnSubscriber(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/self/**")
	fifo := NewFifoChannel[Sample](4)
	sub, err := sess.DeclareSubscriber(ke, fifo)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()
	// Wait for D_SUBSCRIBER on the wire so we know the sub is
	// registered before we Put. (Not required for local delivery, but
	// it pins the registration ordering.)
	receive(t, router.declared, "D_SUBSCRIBER")

	putKE, _ := NewKeyExpr("demo/self/topic")
	if err := sess.Put(putKE, NewZBytesFromString("loopback"), nil); err != nil {
		t.Fatalf("Put: %v", err)
	}

	ch := sub.Handler().(<-chan Sample)
	sample := receive(t, ch, "sample")
	if sample.KeyExpr().String() != "demo/self/topic" {
		t.Errorf("key = %q, want demo/self/topic", sample.KeyExpr().String())
	}
	if sample.Payload().String() != "loopback" {
		t.Errorf("payload = %q, want loopback", sample.Payload().String())
	}

	// And exactly once — the wire echo from a real router would be
	// suppressed by zenohd's egress_filter, but our mock router
	// doesn't echo at all, so any second delivery would have to come
	// from a duplicate local dispatch.
	select {
	case extra := <-ch:
		t.Errorf("unexpected duplicate delivery: %+v", extra)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestDeclareSubscriberReceivesInjectedPush(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/**")
	fifo := NewFifoChannel[Sample](16)
	sub, err := sess.DeclareSubscriber(ke, fifo)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()

	// Wait for the router to see our D_SUBSCRIBER.
	expectDeclared(t, router.declared, "demo/**")

	// Inject a PUSH that matches the subscriber's key.
	router.injectPush(t, "demo/example/hello", "world")

	ch := sub.Handler().(<-chan Sample)
	sample := receive(t, ch, "sample")
	if sample.KeyExpr().String() != "demo/example/hello" {
		t.Errorf("sample key = %q", sample.KeyExpr().String())
	}
	if sample.Payload().String() != "world" {
		t.Errorf("sample payload = %q, want world", sample.Payload().String())
	}
	if sample.Kind() != SampleKindPut {
		t.Errorf("kind = %v, want Put", sample.Kind())
	}
}

// TestSessionGetReceivesReplies: client sends Get → router captures
// REQUEST → router injects two REPLYs + RESPONSE_FINAL → client receives
// all replies and channel closes.
func TestSessionGetReceivesReplies(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/get")
	// Consolidation=None so both replies reach the caller verbatim
	// (default is Auto=Latest, which dedupes same-key replies).
	replyCh, err := sess.Get(ke, &GetOptions{
		Consolidation:    ConsolidationNone,
		HasConsolidation: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Wait for the router to see the REQUEST.
	req := receive(t, router.requests, "REQUEST")
	if req.key != "demo/get" {
		t.Errorf("REQUEST key = %q, want demo/get", req.key)
	}

	// Inject two replies then RESPONSE_FINAL.
	router.injectReply(t, req.requestID, "demo/get", "first")
	router.injectReply(t, req.requestID, "demo/get", "second")
	router.injectResponseFinal(t, req.requestID)

	got := []string{}
	for r := range replyCh {
		if !r.IsOk() {
			t.Errorf("unexpected error reply")
			continue
		}
		s, _ := r.Sample()
		got = append(got, s.Payload().String())
	}
	if len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Errorf("got replies %v, want [first second]", got)
	}
}

// TestDeclareQueryableRespondsToRequest: router sends REQUEST → our
// queryable handler replies → router observes RESPONSE + RESPONSE_FINAL.
func TestDeclareQueryableRespondsToRequest(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/**")
	qbl, err := sess.DeclareQueryable(ke, func(q *Query) {
		replyKE, _ := NewKeyExpr(q.KeyExpr().String())
		_ = q.Reply(replyKE, NewZBytesFromString("pong"), nil)
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer qbl.Drop()

	// Wait for D_QUERYABLE.
	expectDeclared(t, router.declaredQ, "demo/**")

	// Inject a REQUEST addressed at a key intersecting demo/**.
	router.injectRequest(t, 42, "demo/ping", "")

	// Expect one RESPONSE (the reply) from the client.
	res := receive(t, router.responses, "RESPONSE")
	if res.requestID != 42 {
		t.Errorf("RESPONSE request_id = %d, want 42", res.requestID)
	}
	if string(res.payload) != "pong" {
		t.Errorf("RESPONSE payload = %q, want pong", res.payload)
	}
}

func TestSessionGetEmitsRequestExtensions(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/test/**")
	replies, err := sess.Get(ke, &GetOptions{
		Target:    QueryTargetAll,
		HasTarget: true,
		Budget:    32,
		Timeout:   2500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	req := receive(t, router.requests, "REQUEST")
	target := codec.FindExt(req.extensions, wire.ReqExtIDQueryTarget)
	if target == nil || wire.QueryTarget(target.Z64) != wire.QueryTargetAll {
		t.Errorf("QueryTarget ext = %+v, want QueryTargetAll", target)
	}
	budget := codec.FindExt(req.extensions, wire.ReqExtIDBudget)
	if budget == nil || uint32(budget.Z64) != 32 {
		t.Errorf("Budget ext = %+v, want 32", budget)
	}
	// Wire ext_timeout is the user-requested timeout plus the grace
	// margin (see getTimeoutWireGrace) so the router's own timeout
	// cleanup races strictly after our local cancel.
	wantTimeout := uint64((2500*time.Millisecond + getTimeoutWireGrace).Milliseconds())
	timeout := codec.FindExt(req.extensions, wire.ReqExtIDTimeout)
	if timeout == nil || timeout.Z64 != wantTimeout {
		t.Errorf("Timeout ext = %+v, want %d (ms)", timeout, wantTimeout)
	}

	// Terminate the get cleanly: inject RESPONSE_FINAL so the translator
	// goroutine spawned by Session.Get exits via its normal range-over-
	// channel path and the reply channel closes on its own.
	router.injectResponseFinal(t, req.requestID)
	expectRepliesClosed(t, replies)
}

func TestGetWithContextCancelClosesReplies(t *testing.T) {
	router, sess := openMockSession(t)

	getCtx, cancelGet := context.WithCancel(context.Background())
	ke, _ := NewKeyExpr("demo/test/**")
	replies, err := sess.GetWithContext(getCtx, ke, nil)
	if err != nil {
		t.Fatalf("GetWithContext: %v", err)
	}

	// Wait for the REQUEST to hit the router (but don't reply).
	receive(t, router.requests, "REQUEST")

	cancelGet()
	expectRepliesClosed(t, replies)
}

func TestGetTimeoutClosesReplies(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/test/**")
	replies, err := sess.Get(ke, &GetOptions{Timeout: 150 * time.Millisecond})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	receive(t, router.requests, "REQUEST")

	expectRepliesClosed(t, replies)
}

func TestDeclareLivelinessTokenEmitsDAndU(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("group1/alpha")
	tok, err := sess.Liveliness().DeclareToken(ke, nil)
	if err != nil {
		t.Fatalf("DeclareToken: %v", err)
	}

	d := expectDeclared(t, router.declaredT, "group1/alpha")
	if d.id == 0 {
		t.Errorf("D_TOKEN id=0; expected a freshly allocated id")
	}

	tok.Drop()
	u := receive(t, router.undeclared, "U_TOKEN")
	if u.kind != wire.IDUndeclareToken {
		t.Errorf("undeclared kind=%#x, want IDUndeclareToken=%#x", u.kind, wire.IDUndeclareToken)
	}
	if u.key != "group1/alpha" {
		t.Errorf("U_TOKEN key=%q, want group1/alpha", u.key)
	}

	// Idempotency: a second Drop must not emit another U_TOKEN. 500ms is
	// well beyond the sub-millisecond enqueue path but short enough to keep
	// the test fast; the atomic guard inside Drop means the window is
	// really "did any goroutine mis-handle the CAS," not wall-clock.
	tok.Drop()
	select {
	case u := <-router.undeclared:
		t.Errorf("unexpected second U_* after Drop: %+v", u)
	case <-time.After(500 * time.Millisecond):
	}
}

// TestReconnectReplaysEntities: drop the current link after declaring a
// subscriber + queryable + liveliness token. The mockRouter accepts a new
// connection; the reconnect orchestrator must re-send D_SUBSCRIBER,
// D_QUERYABLE, and D_TOKEN with the same IDs.
func TestReconnectReplaysEntities(t *testing.T) {
	router, sess := openMockSession(t, fastReconnect)

	subKE, _ := NewKeyExpr("demo/sub/**")
	sub, err := sess.DeclareSubscriber(subKE, NewFifoChannel[Sample](4))
	if err != nil {
		t.Fatalf("DeclareSubscriber: %v", err)
	}
	defer sub.Drop()

	qblKE, _ := NewKeyExpr("demo/qbl/**")
	qbl, err := sess.DeclareQueryable(qblKE, func(*Query) {}, &QueryableOptions{Complete: true})
	if err != nil {
		t.Fatalf("DeclareQueryable: %v", err)
	}
	defer qbl.Drop()

	tokKE, _ := NewKeyExpr("demo/token")
	tok, err := sess.Liveliness().DeclareToken(tokKE, nil)
	if err != nil {
		t.Fatalf("DeclareToken: %v", err)
	}
	defer tok.Drop()

	// Publishers, queriers and liveliness subscribers own an INTEREST
	// that the replay must re-emit with its original filter and mode.
	pubKE, _ := NewKeyExpr("demo/pub")
	pub, err := sess.DeclarePublisher(pubKE, nil)
	if err != nil {
		t.Fatalf("DeclarePublisher: %v", err)
	}
	defer pub.Drop()
	qrKE, _ := NewKeyExpr("demo/querier/**")
	qr, err := sess.DeclareQuerier(qrKE, nil)
	if err != nil {
		t.Fatalf("DeclareQuerier: %v", err)
	}
	defer qr.Drop()
	lsKE, _ := NewKeyExpr("demo/alive/**")
	ls, err := sess.Liveliness().DeclareSubscriber(lsKE, Closure[Sample]{Call: func(Sample) {}},
		&LivelinessSubscriberOptions{History: true})
	if err != nil {
		t.Fatalf("Liveliness().DeclareSubscriber: %v", err)
	}
	defer ls.Drop()
	lfKE, _ := NewKeyExpr("demo/alive-future/**")
	lf, err := sess.Liveliness().DeclareSubscriber(lfKE, Closure[Sample]{Call: func(Sample) {}}, nil)
	if err != nil {
		t.Fatalf("Liveliness().DeclareSubscriber: %v", err)
	}
	defer lf.Drop()

	// Drain initial declarations from the first connection.
	gotSubID := expectDeclared(t, router.declared, "demo/sub/**").id
	gotQbl := drainCompleteQueryableDeclare(t, router, "demo/qbl/**")
	gotTokID := expectDeclared(t, router.declaredT, "demo/token").id
	interests := drainEntityInterests(t, router)

	// Drop the current link from the router side.
	router.currentConn().Close()

	// Reconnect orchestrator should redial and replay entities on the
	// freshly accepted connection. Assert we see the same IDs again.
	gotSubID2 := expectDeclared(t, router.declared, "demo/sub/**").id
	gotQbl2 := drainCompleteQueryableDeclare(t, router, "demo/qbl/**")
	gotTokID2 := expectDeclared(t, router.declaredT, "demo/token").id
	interests2 := drainEntityInterests(t, router)

	for key, want := range interests {
		if got := interests2[key]; got != want {
			t.Errorf("INTEREST %s after reconnect = %+v, want %+v", key, got, want)
		}
	}
	if gotSubID != gotSubID2 {
		t.Errorf("sub id changed across reconnect: %d → %d", gotSubID, gotSubID2)
	}
	if gotQbl != gotQbl2 {
		t.Errorf("D_QUERYABLE changed across reconnect: %+v → %+v", gotQbl, gotQbl2)
	}
	if gotTokID != gotTokID2 {
		t.Errorf("tok id changed across reconnect: %d → %d", gotTokID, gotTokID2)
	}

	// Data-plane sanity: a PUSH injected on the *new* connection should
	// still reach the subscriber — proves the registry replay restored
	// not just the wire declarations but the end-to-end dispatch.
	router.injectPush(t, "demo/sub/hello", "post-reconnect")
	ch := sub.Handler().(<-chan Sample)
	sample := receive(t, ch, "sample")
	if got := string(sample.Payload().Bytes()); got != "post-reconnect" {
		t.Errorf("post-reconnect sample = %q, want %q", got, "post-reconnect")
	}
}

// drainCompleteQueryableDeclare reads one D_QUERYABLE for wantKey and
// checks it carries the Complete bit TestReconnectReplaysEntities asked
// for.
func drainCompleteQueryableDeclare(t *testing.T, router *mockRouter, wantKey string) declaredEntity {
	t.Helper()
	d := expectDeclared(t, router.declaredQ, wantKey)
	if !d.complete {
		t.Errorf("D_QUERYABLE = %+v, want Complete set", d)
	}
	return d
}

// drainEntityInterests reads the INTERESTs of the publisher, querier and
// liveliness subscribers TestReconnectReplaysEntities declares, keyed by
// key expression, and checks each carries the filter and mode its entity
// needs. The replay sends them in registry order, so they are matched by
// key, not by position.
func drainEntityInterests(t *testing.T, router *mockRouter) map[string]observedInterest {
	t.Helper()
	want := map[string]struct {
		mode   wire.InterestMode
		filter wire.InterestFilter
	}{
		"demo/pub":             {wire.InterestModeCurrentFuture, wire.InterestFilter{KeyExprs: true, Subscribers: true}},
		"demo/querier/**":      {wire.InterestModeCurrentFuture, wire.InterestFilter{Queryables: true}},
		"demo/alive/**":        {wire.InterestModeCurrentFuture, wire.InterestFilter{KeyExprs: true, Tokens: true}},
		"demo/alive-future/**": {wire.InterestModeFuture, wire.InterestFilter{KeyExprs: true, Tokens: true}},
	}
	got := map[string]observedInterest{}
	deadline := time.After(3 * time.Second)
	for len(got) < len(want) {
		select {
		case obs := <-router.interests:
			w, ok := want[obs.key]
			if _, dup := got[obs.key]; !ok || dup || obs.final {
				t.Fatalf("unexpected INTEREST %+v", obs)
			}
			if obs.mode != w.mode || obs.filter != w.filter {
				t.Errorf("INTEREST %s: mode=%v filter=%+v, want mode=%v filter=%+v",
					obs.key, obs.mode, obs.filter, w.mode, w.filter)
			}
			got[obs.key] = obs
		case <-deadline:
			t.Fatalf("saw INTERESTs %v within 3s, want all of %v", got, want)
		}
	}
	return got
}

// TestGetConsolidation injects replies to a Get and checks which of them
// reach the caller under each consolidation mode.
func TestGetConsolidation(t *testing.T) {
	type reply struct {
		key, payload string
		ts           uint64 // 0 sends no timestamp
	}
	for _, tc := range []struct {
		name      string
		mode      ConsolidationMode
		budget    uint32
		replies   []reply
		noFinal   bool // send no RESPONSE_FINAL
		want      []string
		unordered bool
	}{
		{
			name: "latest keeps the newest reply per key",
			mode: ConsolidationLatest,
			replies: []reply{
				{"demo/get/a", "a-v1", 100},
				{"demo/get/a", "a-v2", 300},
				{"demo/get/a", "a-v3", 200}, // out of order
				{"demo/get/b", "b-v1", 150},
			},
			want:      []string{"a-v2", "b-v1"},
			unordered: true,
		},
		{
			name: "monotonic drops replies older than one already delivered",
			mode: ConsolidationMonotonic,
			replies: []reply{
				{"demo/get/a", "a-v1", 100},
				{"demo/get/a", "a-v2", 200},
				{"demo/get/a", "a-stale", 150},
				{"demo/get/a", "a-v3", 300},
			},
			want: []string{"a-v1", "a-v2", "a-v3"},
		},
		{
			// Untimestamped replies are forwarded and must not poison the
			// per-key high-water mark: Monotonic degrades to None for
			// sources that never stamp.
			name: "monotonic forwards replies without a timestamp",
			mode: ConsolidationMonotonic,
			replies: []reply{
				{"demo/get/a", "a", 0},
				{"demo/get/a", "b", 500},
				{"demo/get/a", "c", 0},
				{"demo/get/a", "d", 300}, // 300 ≤ 500: dropped
			},
			want: []string{"a", "b", "c"},
		},
		{
			name: "none keeps duplicates",
			mode: ConsolidationNone,
			replies: []reply{
				{"demo/get/a", "a", 0},
				{"demo/get/a", "b", 0},
				{"demo/get/a", "a", 0},
			},
			want: []string{"a", "b", "a"},
		},
		{
			// zenohd 1.0.0 sends more replies than the advertised Budget
			// for local queryables. The client must still close the
			// channel after exactly Budget of them.
			name:   "budget caps the delivered replies",
			mode:   ConsolidationNone,
			budget: 2,
			replies: []reply{
				{"demo/get/a", "r0", 0},
				{"demo/get/a", "r1", 0},
				{"demo/get/a", "r2", 0},
				{"demo/get/a", "r3", 0},
				{"demo/get/a", "r4", 0},
			},
			noFinal: true,
			want:    []string{"r0", "r1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, sess := openMockSession(t)
			ke, _ := NewKeyExpr("demo/get/**")
			replies, err := sess.Get(ke, &GetOptions{
				Consolidation:    tc.mode,
				HasConsolidation: true,
				Budget:           tc.budget,
			})
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			req := receive(t, router.requests, "REQUEST")
			for _, r := range tc.replies {
				router.injectReplyWithTS(t, req.requestID, r.key, r.payload, r.ts)
			}
			if !tc.noFinal {
				router.injectResponseFinal(t, req.requestID)
			}

			got := collectPayloads(t, replies, 2*time.Second)
			if tc.unordered {
				slices.Sort(got)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("delivered %q, want %q", got, tc.want)
			}
		})
	}
}

func collectPayloads(t *testing.T, ch <-chan Reply, timeout time.Duration) []string {
	t.Helper()
	deadline := time.After(timeout)
	var out []string
	for {
		select {
		case r, ok := <-ch:
			if !ok {
				return out
			}
			if s, hasSample := r.Sample(); hasSample {
				out = append(out, string(s.Payload().Bytes()))
			}
		case <-deadline:
			t.Fatal("timeout collecting replies")
			return out
		}
	}
}

func TestDeclareQuerierEmitsInterest(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/qr/**")
	qr, err := sess.DeclareQuerier(ke, &QuerierOptions{
		Target:    QueryTargetAll,
		HasTarget: true,
	})
	if err != nil {
		t.Fatalf("DeclareQuerier: %v", err)
	}

	// Observe INTEREST[CurrentFuture, Q=1, restricted=demo/qr/**].
	obs := receive(t, router.interests, "INTEREST")
	if obs.final {
		t.Errorf("unexpected INTEREST Final")
	}
	if obs.mode != wire.InterestModeCurrentFuture {
		t.Errorf("mode=%v, want CurrentFuture", obs.mode)
	}
	if !obs.filter.Queryables {
		t.Errorf("filter.Queryables=false, want true")
	}
	if obs.key != "demo/qr/**" {
		t.Errorf("INTEREST key=%q, want demo/qr/**", obs.key)
	}

	// Querier.Get should produce a REQUEST that carries the inherited
	// QueryTarget option.
	replies, err := qr.Get(nil)
	if err != nil {
		t.Fatalf("Querier.Get: %v", err)
	}
	req := receive(t, router.requests, "REQUEST")
	target := codec.FindExt(req.extensions, wire.ReqExtIDQueryTarget)
	if target == nil || wire.QueryTarget(target.Z64) != wire.QueryTargetAll {
		t.Errorf("QueryTarget ext = %+v, want QueryTargetAll", target)
	}
	// Cleanly finish the Get so the translator goroutine exits.
	router.injectResponseFinal(t, req.requestID)
	<-replies

	// Drop emits INTEREST Final with the same id.
	qr.Drop()
	obs = receive(t, router.interests, "INTEREST")
	if !obs.final {
		t.Errorf("expected INTEREST Final after Drop, got %+v", obs)
	}
}

// TestDeclareLivelinessSubscriberEmitsInterestAndDelivers: declare a
// liveliness subscriber, verify the INTEREST mode/filter/key, then
// inject D_TOKEN / U_TOKEN and assert the handler sees Put / Delete
// samples.
func TestDeclareLivelinessSubscriberEmitsInterestAndDelivers(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("group1/**")
	ch := make(chan Sample, 4)
	sub, err := sess.Liveliness().DeclareSubscriber(ke, Closure[Sample]{
		Call: func(s Sample) { ch <- s },
	}, &LivelinessSubscriberOptions{History: true})
	if err != nil {
		t.Fatalf("DeclareSubscriber: %v", err)
	}
	defer sub.Drop()

	obs := receive(t, router.interests, "INTEREST")
	if obs.final {
		t.Errorf("unexpected INTEREST Final")
	}
	if obs.mode != wire.InterestModeCurrentFuture {
		t.Errorf("mode=%v, want CurrentFuture (History=true)", obs.mode)
	}
	if !obs.filter.KeyExprs || !obs.filter.Tokens {
		t.Errorf("filter=%+v, want K=1,T=1", obs.filter)
	}
	if obs.key != "group1/**" {
		t.Errorf("key=%q, want group1/**", obs.key)
	}
	interestID := obs.id

	// Inject a D_TOKEN then a U_TOKEN and verify dispatch.
	router.injectEntityDeclare(t, wire.IDDeclareToken, 0, 42, "group1/alpha")
	router.injectEntityUndeclare(t, wire.IDUndeclareToken, 42, "group1/alpha")

	for i, want := range []SampleKind{SampleKindPut, SampleKindDelete} {
		s := receive(t, ch, "sample")
		if s.Kind() != want {
			t.Errorf("sample[%d] kind = %v, want %v", i, s.Kind(), want)
		}
		if s.KeyExpr().String() != "group1/alpha" {
			t.Errorf("sample[%d] key = %q, want group1/alpha", i, s.KeyExpr())
		}
	}

	// Drop → INTEREST Final with matching id.
	sub.Drop()
	obs = receive(t, router.interests, "INTEREST")
	if !obs.final {
		t.Errorf("expected INTEREST Final, got %+v", obs)
	}
	if obs.id != interestID {
		t.Errorf("Final id=%d, want %d", obs.id, interestID)
	}
}

// TestLivelinessGetYieldsRepliesUntilFinal: the router sends two tokens
// then a DeclareFinal; the replies channel emits two Samples and closes.
func TestLivelinessGetYieldsRepliesUntilFinal(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("live/**")
	replies, err := sess.Liveliness().Get(ke, nil)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	obs := receive(t, router.interests, "INTEREST")
	if obs.mode != wire.InterestModeCurrent {
		t.Errorf("mode=%v, want Current", obs.mode)
	}

	router.injectEntityDeclare(t, wire.IDDeclareToken, obs.id, 1, "live/a")
	router.injectEntityDeclare(t, wire.IDDeclareToken, obs.id, 2, "live/b")
	router.injectDeclareFinal(t, obs.id)

	got := 0
	for r := range replies {
		got++
		if s, ok := r.Sample(); ok {
			if s.Kind() != SampleKindPut {
				t.Errorf("reply kind=%v, want Put", s.Kind())
			}
		}
	}
	if got != 2 {
		t.Errorf("got %d replies, want 2", got)
	}
}

func TestOpenFailsOnClosedEndpoint(t *testing.T) {
	addr := testutil.RefusedTCPAddr(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cfg := NewConfig().WithEndpoint("tcp/" + addr)
	_, err := Open(ctx, cfg)
	if err == nil {
		t.Fatal("expected dial failure")
	}
	if !strings.Contains(err.Error(), "dial") {
		t.Errorf("expected dial error mention, got %v", err)
	}
}

// TestOpenHonoursContextDuringHandshake covers a router that accepts the
// TCP connection but never answers INIT SYN: Open must return once ctx
// expires instead of blocking in the handshake read.
func TestOpenHonoursContextDuringHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	gotInitSyn := make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		accepted <- c
		buf := make([]byte, codec.MaxBatchSize)
		if _, err := codec.ReadStreamBatch(c, buf); err == nil {
			close(gotInitSyn)
		}
	}()
	defer func() {
		select {
		case c := <-accepted:
			c.Close()
		default:
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := Open(ctx, NewConfig().WithEndpoint("tcp/"+ln.Addr().String()))
		errCh <- err
	}()
	select {
	case err = <-errCh:
	case <-time.After(3 * time.Second):
		t.Fatal("Open did not return after a 200ms deadline")
	}
	if err == nil {
		t.Fatal("expected handshake failure")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want context.DeadlineExceeded", err)
	}
	// Open must have reached the handshake, not timed out in the dial.
	select {
	case <-gotInitSyn:
	default:
		t.Error("router never received INIT SYN")
	}
}

// TestReconnectHandshakeNotBoundByReconnectMax: a reconnect attempt bounds
// the dial by ReconnectMax, but a handshake slower than that window must
// still complete, or a small ReconnectMax would make the router
// unreachable for good.
func TestReconnectHandshakeNotBoundByReconnectMax(t *testing.T) {
	router, sess := openMockSession(t, fastReconnect)

	ke, _ := NewKeyExpr("demo/slow/**")
	sub, err := sess.DeclareSubscriber(ke, NewFifoChannel[Sample](4))
	if err != nil {
		t.Fatalf("DeclareSubscriber: %v", err)
	}
	defer sub.Drop()
	expectDeclared(t, router.declared, "demo/slow/**")

	router.initAckDelay.Store(int64(200 * time.Millisecond))
	router.currentConn().Close()

	// The replayed declaration only arrives once a reconnect handshake
	// has completed despite taking 5x ReconnectMax.
	expectDeclared(t, router.declared, "demo/slow/**")
}

// TestReconnectCloseAbortsStalledHandshake: Close during a reconnect whose
// handshake the router never answers must abort it, not wait out the
// handshake timeout.
func TestReconnectCloseAbortsStalledHandshake(t *testing.T) {
	router, sess := openMockSession(t, fastReconnect)
	<-router.initSynSeen // the handshake Open completed

	router.initAckDelay.Store(int64(time.Hour))
	router.currentConn().Close()
	receive(t, router.initSynSeen, "INIT SYN")

	closed := make(chan struct{})
	go func() {
		_ = sess.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked on a stalled reconnect handshake")
	}
}
