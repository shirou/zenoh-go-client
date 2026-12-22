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

// fastReconnect tunes a session config for tests that want to observe
// a zenohd restart promptly — without this the default 1s / 4s backoff
// eats the test's budget.
func fastReconnect(c *zenoh.Config) {
	c.ReconnectInitial = 100 * time.Millisecond
	c.ReconnectMax = 500 * time.Millisecond
}

// TestReconnectRedeclaresAndResumes checks the full reconnect contract
// against a real zenohd: after a router restart the orchestrator must
// dial again, re-declare the live Subscriber / Queryable / Publisher /
// LivelinessToken, and resume data delivery.
func TestReconnectRedeclaresAndResumes(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const key = "interop/reconnect/payload"

	subSession := openGoSession(t, fastReconnect)
	defer subSession.Close()

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}

	var samples zenohtest.SampleLog
	sub, err := subSession.DeclareSubscriber(ke, zenoh.Closure[zenoh.Sample]{Call: samples.Add})
	if err != nil {
		t.Fatalf("DeclareSubscriber: %v", err)
	}
	defer sub.Drop()

	const tokenKey = "interop/reconnect/token"
	tokKE, _ := zenoh.NewKeyExpr(tokenKey)
	tok, err := subSession.Liveliness().DeclareToken(tokKE, nil)
	if err != nil {
		t.Fatalf("DeclareToken: %v", err)
	}
	defer tok.Drop()

	qbl, err := subSession.DeclareQueryable(ke, func(q *zenoh.Query) {
		_ = q.Reply(ke, zenoh.NewZBytesFromString("qbl-reply"), nil)
	}, nil)
	if err != nil {
		t.Fatalf("DeclareQueryable: %v", err)
	}
	defer qbl.Drop()

	pubSession := openGoSession(t, fastReconnect)
	defer pubSession.Close()
	pub, err := pubSession.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatalf("DeclarePublisher: %v", err)
	}
	defer pub.Drop()

	// Before-restart data path.
	time.Sleep(zenohtest.SubPropagationDelay)
	if err := pub.Put(zenoh.NewZBytesFromString("before"), nil); err != nil {
		t.Fatalf("pre-restart Put: %v", err)
	}
	samples.WaitFor(t, "before", 3*time.Second)

	restartZenohd(t)

	// After-restart: both sessions must have re-dialed and replayed
	// entities before a fresh Put reaches the subscriber.
	waitForSessionReady(t, pubSession, 10*time.Second)
	waitForSessionReady(t, subSession, 10*time.Second)
	time.Sleep(zenohtest.SubPropagationDelay)

	if err := pub.Put(zenoh.NewZBytesFromString("after"), nil); err != nil {
		t.Fatalf("post-restart Put: %v", err)
	}
	samples.WaitFor(t, "after", 5*time.Second)

	// Queryable survived: a Get from the publisher session reaches the
	// re-declared Queryable on the subscriber session.
	replies, err := pubSession.Get(ke, nil)
	if err != nil {
		t.Fatalf("post-restart Get: %v", err)
	}
	got := zenohtest.CollectPayloads(t, replies, 5*time.Second)
	if !slices.Contains(got, "qbl-reply") {
		t.Errorf("post-restart Queryable did not reply; got %v", got)
	}

	// So did the token.
	tokens, err := pubSession.Liveliness().Get(tokKE, nil)
	if err != nil {
		t.Fatalf("post-restart Liveliness.Get: %v", err)
	}
	if got := zenohtest.CollectPayloads(t, tokens, 5*time.Second); len(got) != 1 {
		t.Errorf("post-restart Liveliness.Get found %d tokens, want 1", len(got))
	}
}

// waitForSessionReady spins Session.Put against a throwaway key until it
// succeeds or the deadline fires. The reconnect orchestrator surfaces
// "ready again" indirectly — no public IsReady() probe — so a cheap Put
// is the idiomatic wait.
func waitForSessionReady(t *testing.T, s *zenoh.Session, timeout time.Duration) {
	t.Helper()
	ke, _ := zenoh.NewKeyExpr(fmt.Sprintf("interop/_probe/%d", time.Now().UnixNano()))
	payload := zenoh.NewZBytesFromString("probe")
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := s.Put(ke, payload, nil); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("session not ready within %v", timeout)
}
