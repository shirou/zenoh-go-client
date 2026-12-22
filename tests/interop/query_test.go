//go:build interop

package interop

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// TestGetConsolidationMode exercises the three ConsolidationMode values
// end-to-end via zenohd. A Go queryable replies to each query with three
// out-of-order timestamps (100, 50, 150) on a single key. The expected
// visible behaviour per mode:
//
//	None      — all three delivered in the order sent.
//	Monotonic — the reply with ts=50 is dropped (≤ HWM=100).
//	Latest    — a single reply with ts=150 (the newest).
//	Auto      — GetOptions omitted; behaves as Latest.
//
// Client-side translator correctness has its own unit coverage against a
// mock router in zenoh/pubsub_test.go. What this test adds is the real
// zenohd wire path: REQUEST carries the Consolidation extension, the
// router forwards replies, and the client delivers the end-to-end result.
func TestGetConsolidationMode(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const key = "interop/consol/k"

	replies := []struct {
		ntp     uint64
		payload string
	}{
		{ntp: 100, payload: "first"},
		{ntp: 50, payload: "second"},
		{ntp: 150, payload: "third"},
	}

	qblSession := openGoSession(t)
	defer qblSession.Close()
	getSession := openGoSession(t)
	defer getSession.Close()

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}
	qblZID := qblSession.ZId()
	qbl, err := qblSession.DeclareQueryable(ke, func(q *zenoh.Query) {
		for _, r := range replies {
			ts := zenoh.NewTimeStamp(r.ntp, qblZID)
			if err := q.Reply(ke, zenoh.NewZBytesFromString(r.payload),
				&zenoh.QueryReplyOptions{TimeStamp: ts, HasTimeStamp: true}); err != nil {
				t.Errorf("Reply(%s): %v", r.payload, err)
			}
		}
	}, nil)
	if err != nil {
		t.Fatalf("DeclareQueryable: %v", err)
	}
	defer qbl.Drop()

	// Let the router propagate D_QUERYABLE.
	time.Sleep(zenohtest.SubPropagationDelay)

	cases := []struct {
		name string
		opts *zenoh.GetOptions
		want []string
	}{
		{
			name: "None",
			opts: &zenoh.GetOptions{Consolidation: zenoh.ConsolidationNone, HasConsolidation: true},
			want: []string{"first", "second", "third"},
		},
		{
			name: "Monotonic",
			opts: &zenoh.GetOptions{Consolidation: zenoh.ConsolidationMonotonic, HasConsolidation: true},
			want: []string{"first", "third"},
		},
		{
			name: "Latest",
			opts: &zenoh.GetOptions{Consolidation: zenoh.ConsolidationLatest, HasConsolidation: true},
			want: []string{"third"},
		},
		{
			name: "AutoDefault",
			opts: nil, // extension omitted → Auto (= Latest)
			want: []string{"third"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch, err := getSession.Get(ke, tc.opts)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			got := zenohtest.CollectPayloads(t, ch, ioTimeout)
			if !slices.Equal(got, tc.want) {
				t.Errorf("payloads = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestGetQueryTarget exercises the three QueryTarget values, and a Budget,
// which zenohd reads from the same REQUEST. Each
// queryable sits on its own session because the router collapses
// multiple queryables-on-same-session/same-key into one endpoint, which
// would defeat QueryTarget=All. Consolidation is forced to None so the
// reply set isn't trimmed client-side.
func TestGetQueryTarget(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const key = "interop/target/k"

	queryables := []struct {
		payload  string
		complete bool
	}{
		{payload: "q1", complete: false},
		{payload: "q2", complete: true},
		{payload: "q3", complete: true},
	}

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}

	for _, q := range queryables {
		sess := openGoSession(t)
		defer sess.Close()
		qbl, err := sess.DeclareQueryable(ke, func(qq *zenoh.Query) {
			if err := qq.Reply(ke, zenoh.NewZBytesFromString(q.payload), nil); err != nil {
				t.Errorf("Reply(%s): %v", q.payload, err)
			}
		}, &zenoh.QueryableOptions{Complete: q.complete})
		if err != nil {
			t.Fatalf("DeclareQueryable(%s): %v", q.payload, err)
		}
		defer qbl.Drop()
	}

	getSession := openGoSession(t)
	defer getSession.Close()

	time.Sleep(zenohtest.SubPropagationDelay)

	cases := []struct {
		name      string
		target    zenoh.QueryTarget
		budget    uint32
		wantCount int
		wantSet   []string // sorted; empty → count-only (e.g. BestMatching picks any)
	}{
		{name: "BestMatching", target: zenoh.QueryTargetBestMatching, wantCount: 1},
		{name: "All", target: zenoh.QueryTargetAll, wantCount: 3, wantSet: []string{"q1", "q2", "q3"}},
		{name: "AllComplete", target: zenoh.QueryTargetAllComplete, wantCount: 2, wantSet: []string{"q2", "q3"}},
		{name: "AllWithBudget", target: zenoh.QueryTargetAll, budget: 2, wantCount: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ch, err := getSession.Get(ke, &zenoh.GetOptions{
				Target:           tc.target,
				HasTarget:        true,
				Consolidation:    zenoh.ConsolidationNone,
				HasConsolidation: true,
				Budget:           tc.budget,
			})
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			got := zenohtest.CollectPayloads(t, ch, ioTimeout)
			if len(got) != tc.wantCount {
				t.Errorf("count = %d, want %d (got %v)", len(got), tc.wantCount, got)
				return
			}
			if len(tc.wantSet) == 0 {
				return
			}
			sorted := slices.Clone(got)
			slices.Sort(sorted)
			if !slices.Equal(sorted, tc.wantSet) {
				t.Errorf("set = %v, want %v", sorted, tc.wantSet)
			}
		})
	}
}

// TestGetParameters covers the Parameters string round-trip. The Get
// caller's parameters reach the Queryable's Query.Parameters() verbatim
// for empty / simple / complex / unicode strings.
func TestGetParameters(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const key = "interop/params/k"
	cases := []string{
		"",
		"k1=v1",
		"k1=v1;k2=v2",
		"complex=a/b/c?d=e&f=g",
		"unicode=ä日本語",
	}

	qblSession := openGoSession(t)
	defer qblSession.Close()

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}

	received := make(chan string, len(cases))
	qbl, err := qblSession.DeclareQueryable(ke, func(q *zenoh.Query) {
		received <- q.Parameters()
		_ = q.Reply(ke, zenoh.NewZBytesFromString("ack"), nil)
	}, nil)
	if err != nil {
		t.Fatalf("DeclareQueryable: %v", err)
	}
	defer qbl.Drop()

	getSession := openGoSession(t)
	defer getSession.Close()

	time.Sleep(zenohtest.SubPropagationDelay)

	for _, params := range cases {
		t.Run(fmt.Sprintf("params=%q", params), func(t *testing.T) {
			ch, err := getSession.Get(ke, &zenoh.GetOptions{
				Parameters:       params,
				Consolidation:    zenoh.ConsolidationNone,
				HasConsolidation: true,
			})
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			_ = zenohtest.CollectPayloads(t, ch, ioTimeout)
			select {
			case got := <-received:
				if got != params {
					t.Errorf("Queryable.Parameters = %q, want %q", got, params)
				}
			case <-time.After(ioTimeout):
				t.Fatal("Queryable handler did not run")
			}
		})
	}
}

// TestReplyKindDistinction verifies the Get caller distinguishes Put,
// Delete, and Err replies returned by a single Queryable invocation.
// Consolidation=None preserves arrival order across all three response
// sub-message kinds (PUT / DEL / ERR).
func TestReplyKindDistinction(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const (
		key        = "interop/replykind/k"
		putPayload = "put-payload"
		errPayload = "boom"
	)

	qblSession := openGoSession(t)
	defer qblSession.Close()

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}

	qbl, err := qblSession.DeclareQueryable(ke, func(q *zenoh.Query) {
		if err := q.Reply(ke, zenoh.NewZBytesFromString(putPayload), nil); err != nil {
			t.Errorf("Reply: %v", err)
		}
		if err := q.ReplyDel(ke, nil); err != nil {
			t.Errorf("ReplyDel: %v", err)
		}
		if err := q.ReplyErr(zenoh.NewZBytesFromString(errPayload), nil); err != nil {
			t.Errorf("ReplyErr: %v", err)
		}
	}, nil)
	if err != nil {
		t.Fatalf("DeclareQueryable: %v", err)
	}
	defer qbl.Drop()

	getSession := openGoSession(t)
	defer getSession.Close()

	time.Sleep(zenohtest.SubPropagationDelay)

	ch, err := getSession.Get(ke, &zenoh.GetOptions{
		Consolidation:    zenoh.ConsolidationNone,
		HasConsolidation: true,
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	var sawPut, sawDel, sawErr bool
	deadline := time.After(ioTimeout)
	for {
		select {
		case r, ok := <-ch:
			if !ok {
				if !sawPut || !sawDel || !sawErr {
					t.Errorf("missing reply kind: put=%v del=%v err=%v", sawPut, sawDel, sawErr)
				}
				return
			}
			if payload, _, isErr := r.Err(); isErr {
				if sawErr {
					t.Errorf("duplicate Err reply")
				}
				sawErr = true
				if got := payload.String(); got != errPayload {
					t.Errorf("Err payload = %q, want %q", got, errPayload)
				}
				continue
			}
			s, hasSample := r.Sample()
			if !hasSample {
				t.Errorf("reply is neither sample nor err")
				continue
			}
			switch s.Kind() {
			case zenoh.SampleKindPut:
				if sawPut {
					t.Errorf("duplicate Put reply")
				}
				sawPut = true
				if got := s.Payload().String(); got != putPayload {
					t.Errorf("Put payload = %q, want %q", got, putPayload)
				}
			case zenoh.SampleKindDelete:
				if sawDel {
					t.Errorf("duplicate Delete reply")
				}
				sawDel = true
			default:
				t.Errorf("unexpected sample kind = %v", s.Kind())
			}
		case <-deadline:
			t.Fatal("timeout waiting for replies")
		}
	}
}

// TestDeclareQuerier: a Get of a Querier declared with Target=All and
// Consolidation=None reaches every queryable.
func TestDeclareQuerier(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const (
		key            = "interop/querier/k"
		queryableCount = 3
	)

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}

	for i := range queryableCount {
		payload := fmt.Sprintf("q%d", i)
		sess := openGoSession(t)
		defer sess.Close()
		qbl, err := sess.DeclareQueryable(ke, func(qq *zenoh.Query) {
			if err := qq.Reply(ke, zenoh.NewZBytesFromString(payload), nil); err != nil {
				t.Errorf("Reply(%s): %v", payload, err)
			}
		}, nil)
		if err != nil {
			t.Fatalf("DeclareQueryable(%s): %v", payload, err)
		}
		defer qbl.Drop()
	}

	qrSession := openGoSession(t)
	defer qrSession.Close()

	qr, err := qrSession.DeclareQuerier(ke, &zenoh.QuerierOptions{
		Target:           zenoh.QueryTargetAll,
		HasTarget:        true,
		Consolidation:    zenoh.ConsolidationNone,
		HasConsolidation: true,
	})
	if err != nil {
		t.Fatalf("DeclareQuerier: %v", err)
	}
	defer qr.Drop()

	time.Sleep(zenohtest.SubPropagationDelay)

	ch, err := qr.Get(nil)
	if err != nil {
		t.Fatalf("Querier.Get: %v", err)
	}
	if got := zenohtest.CollectPayloads(t, ch, ioTimeout); len(got) != queryableCount {
		t.Errorf("count = %d (%v), want %d", len(got), got, queryableCount)
	}
}

// TestGetWithoutQueryable: the router ends a Get that no queryable matches,
// long before the Get's own timeout.
func TestGetWithoutQueryable(t *testing.T) {
	zenohtest.RequireZenohd(t)
	session := openGoSession(t)
	defer session.Close()
	ke, err := zenoh.NewKeyExpr("interop/noqueryable")
	if err != nil {
		t.Fatal(err)
	}
	ch, err := session.Get(ke, &zenoh.GetOptions{Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if got := zenohtest.CollectPayloads(t, ch, ioTimeout); len(got) != 0 {
		t.Errorf("replies = %v, want none", got)
	}
}
