//go:build interop

package interop

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// zenohdKeepsTimestampStacks reports whether the router under test knows
// the extension, which zenoh 1.10 added. The compose files default to 1.0.0.
// A tag that is no version, such as "latest", counts as recent.
func zenohdKeepsTimestampStacks() bool {
	v := os.Getenv("ZENOHD_VERSION")
	if v == "" {
		return false
	}
	var major, minor int
	if _, err := fmt.Sscanf(v, "%d.%d", &major, &minor); err != nil {
		return true
	}
	return major > 1 || major == 1 && minor >= 10
}

// stackPoints lists the points of stack and which of the sessions a and b
// recorded them, such as "Send(a) Route Receive(b)". Repeated Routes are
// merged: how many a router adds is up to its routing layers.
func stackPoints(t *testing.T, stack zenoh.TimestampStack, a, b *zenoh.Session) string {
	t.Helper()
	var points []string
	var last time.Time
	for _, r := range stack.Records() {
		ts, ok := r.TimeStamp()
		if !ok {
			t.Fatalf("custom record %+v", r)
		}
		// zenohd's container shares the host's clock.
		if at := ts.SystemTime(); at.Before(last) {
			t.Errorf("%v record is %v earlier than the one before", r.Point(), last.Sub(at))
		} else {
			last = at
		}
		p := r.Point().String()
		switch ts.Id().String() {
		case a.ZId().String():
			p += "(a)"
		case b.ZId().String():
			p += "(b)"
		}
		if len(points) == 0 || p != "Route" || points[len(points)-1] != p {
			points = append(points, p)
		}
	}
	return strings.Join(points, " ")
}

func TestTimestampStackThroughZenohd(t *testing.T) {
	zenohtest.RequireZenohd(t)
	all := zenoh.TimestampInstrumentation{Send: true, Route: true, Receive: true}
	a, b := openGoSession(t), openGoSession(t)
	defer a.Close()
	defer b.Close()
	ke, err := zenoh.NewKeyExpr("interop/timestamp-stack")
	if err != nil {
		t.Fatal(err)
	}
	check := func(what string, stack zenoh.TimestampStack, ok bool, want string) {
		t.Helper()
		if !zenohdKeepsTimestampStacks() {
			if ok {
				t.Errorf("%s has a timestamp stack from a router that drops them: %+v", what, stack)
			}
			return
		}
		if got := stackPoints(t, stack, a, b); got != want {
			t.Errorf("%s: points %q, want %q", what, got, want)
		}
	}

	sub, err := b.DeclareSubscriber(ke, zenoh.NewFifoChannel[zenoh.Sample](4))
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()
	queries := make(chan func(), 1) // checks a query on the test's goroutine
	qbl, err := b.DeclareQueryable(ke, func(q *zenoh.Query) {
		stack, ok := q.TimestampStack()
		queries <- func() { check("query", stack, ok, "Send(a) Route Receive(b)") }
		_ = q.Reply(ke, zenoh.NewZBytesFromString("reply"), nil)
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer qbl.Drop()
	time.Sleep(zenohtest.SubPropagationDelay)

	if err := a.Put(ke, zenoh.NewZBytesFromString("sample"), &zenoh.PutOptions{TimestampInstrumentation: all}); err != nil {
		t.Fatal(err)
	}
	stack, ok := requireSample(t, sub.Handler().(<-chan zenoh.Sample), "sample").TimestampStack()
	check("sample", stack, ok, "Send(a) Route Receive(b)")

	replies, err := a.Get(ke, &zenoh.GetOptions{TimestampInstrumentation: all, Timeout: ioTimeout})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for r := range replies {
		n++
		if !r.IsOk() {
			t.Fatalf("error reply: %+v", r)
		}
		stack, ok := r.TimestampStack()
		check("reply", stack, ok, "Send(a) Route Receive(b) Send(b) Route Receive(a)")
	}
	if n != 1 {
		t.Fatalf("got %d replies, want 1", n)
	}
	(<-queries)()
}
