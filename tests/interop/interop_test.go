//go:build interop

package interop

import (
	"fmt"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// Run interop tests with: `make interop-up && go test -tags interop ./tests/interop/...`.

// startPython runs a script in the python service of docker-compose.yml.
func startPython(t *testing.T, script string, args ...string) *pyProc {
	t.Helper()
	return startPythonIn(t, composeFile, script, args...)
}

// openGoSession opens a session on the zenohd of docker-compose.yml.
func openGoSession(t *testing.T, tweaks ...func(*zenoh.Config)) *zenoh.Session {
	t.Helper()
	return zenohtest.MustOpen(t, zenohtest.HostEndpoint, tweaks...)
}

// putAndExpectPython puts payload on key and checks that the python_sub.py
// behind sub, started with --count 1, reports it.
func putAndExpectPython(t *testing.T, session *zenoh.Session, sub *pyProc, key, payload string) {
	t.Helper()
	time.Sleep(zenohtest.SubPropagationDelay)
	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Put(ke, zenoh.NewZBytesFromString(payload), nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	rec, got := decodeRecord(t, sub.readLine(t, ioTimeout))
	if rec.Key != key || string(got) != payload {
		t.Errorf("python got key=%q payload=%q", rec.Key, got)
	}
	sub.waitFor(t, doneMarker, ioTimeout)
}

// requireRemoteLocator checks which locator the session is connected to.
func requireRemoteLocator(t *testing.T, session *zenoh.Session, want string) {
	t.Helper()
	if info := session.LinkInfo(); info == nil || info.RemoteLocator != want {
		t.Errorf("LinkInfo = %+v, want remote locator %s", info, want)
	}
}

// checkPyPubGoSub subscribes on session and checks that every sample
// python_pub.py publishes on key arrives in order.
func checkPyPubGoSub(t *testing.T, session *zenoh.Session, key string, count int) {
	t.Helper()
	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}
	ch := make(chan zenoh.Sample, count+1)
	sub, err := session.DeclareSubscriber(ke, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) { ch <- s },
	})
	if err != nil {
		t.Fatalf("DeclareSubscriber: %v", err)
	}
	defer sub.Drop()

	pub := startPython(t, "python_pub.py", "--key", key, "--count", fmt.Sprint(count))
	defer pub.close(t)
	pub.waitFor(t, readyMarker, readyTimeout)
	// Router needs a moment to propagate the D_SUBSCRIBER.
	time.Sleep(zenohtest.SubPropagationDelay)
	pub.signalGo(t)

	deadline := time.After(ioTimeout)
	for i := 0; i < count; i++ {
		select {
		case s := <-ch:
			got := string(s.Payload().Bytes())
			want := fmt.Sprintf("msg-%d", i)
			if got != want {
				t.Errorf("sample[%d] = %q, want %q", i, got, want)
			}
		case <-deadline:
			t.Fatalf("timeout at sample %d/%d", i, count)
		}
	}
	pub.waitFor(t, doneMarker, ioTimeout)
}

// TestGoPubPySub: Go publishes N messages, Python subscriber receives them.
func TestGoPubPySub(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const (
		key   = "interop/go2py"
		count = 5
	)

	sub := startPython(t, "python_sub.py", "--key", key, "--count", fmt.Sprint(count))
	defer sub.close(t)
	sub.waitFor(t, readyMarker, readyTimeout)

	session := openGoSession(t)
	defer session.Close()

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}
	pub, err := session.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatalf("DeclarePublisher: %v", err)
	}
	defer pub.Drop()

	// Give the router a breath to propagate the D_SUBSCRIBER before PUSH.
	time.Sleep(zenohtest.SubPropagationDelay)

	for i := 0; i < count; i++ {
		if err := pub.Put(zenoh.NewZBytesFromString(fmt.Sprintf("hello-%d", i)), nil); err != nil {
			t.Fatalf("pub.Put[%d]: %v", i, err)
		}
	}

	for i := 0; i < count; i++ {
		line := sub.readLine(t, ioTimeout)
		if line == doneMarker {
			t.Fatalf("%s before %d samples; got %d", doneMarker, count, i)
		}
		_, payload := decodeRecord(t, line)
		want := fmt.Sprintf("hello-%d", i)
		if string(payload) != want {
			t.Errorf("sample[%d] = %q, want %q", i, payload, want)
		}
	}
	sub.waitFor(t, doneMarker, ioTimeout)
}

// TestPyPubGoSub: Python publishes N messages, Go subscriber receives them.
func TestPyPubGoSub(t *testing.T) {
	zenohtest.RequireZenohd(t)
	session := openGoSession(t)
	defer session.Close()
	checkPyPubGoSub(t, session, "interop/py2go", 5)
}

// TestGoGetPyQueryable: Go sends Get; Python queryable replies.
func TestGoGetPyQueryable(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const key = "interop/g2pqbl"

	qbl := startPython(t, "python_queryable.py",
		"--key", key, "--reply-payload", "pong-from-python")
	defer qbl.close(t)
	qbl.waitFor(t, readyMarker, readyTimeout)

	session := openGoSession(t)
	defer session.Close()

	// Let the router propagate D_QUERYABLE.
	time.Sleep(zenohtest.SubPropagationDelay)

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}
	replies, err := session.Get(ke, nil)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	payloads := zenohtest.CollectPayloads(t, replies, ioTimeout)
	if len(payloads) != 1 || payloads[0] != "pong-from-python" {
		t.Errorf("replies = %v, want [\"pong-from-python\"]", payloads)
	}
}

// TestGoLivelinessPyGet: Go declares a liveliness token, Python liveliness.get sees it.
func TestGoLivelinessPyGet(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const (
		tokenKey = "interop/live/alpha"
		getKey   = "interop/live/**"
	)

	session := openGoSession(t)
	defer session.Close()

	ke, err := zenoh.NewKeyExpr(tokenKey)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}
	tok, err := session.Liveliness().DeclareToken(ke, nil)
	if err != nil {
		t.Fatalf("DeclareToken: %v", err)
	}
	defer tok.Drop()

	// Router needs a moment to propagate D_TOKEN before the Python get lands.
	time.Sleep(zenohtest.SubPropagationDelay)

	get := startPython(t, "python_liveliness_get.py", "--key", getKey)
	defer get.close(t)
	get.waitFor(t, readyMarker, readyTimeout)

	var keys []string
	for {
		line := get.readLine(t, ioTimeout)
		if line == doneMarker {
			break
		}
		rec, _ := decodeRecord(t, line)
		keys = append(keys, rec.Key)
	}
	found := false
	for _, k := range keys {
		if k == tokenKey {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("liveliness get returned %v, want one entry %q", keys, tokenKey)
	}
}

// TestPyLivelinessTokenGoSubscriber: Python declares a liveliness token;
// Go LivelinessSubscriber sees it as a Put Sample, and when Python
// drops the token Go sees a Delete Sample.
func TestPyLivelinessTokenGoSubscriber(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const key = "interop/live/py2go"

	session := openGoSession(t)
	defer session.Close()

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}
	ch := make(chan zenoh.Sample, 4)
	sub, err := session.Liveliness().DeclareSubscriber(ke, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) { ch <- s },
	}, &zenoh.LivelinessSubscriberOptions{History: true})
	if err != nil {
		t.Fatalf("DeclareSubscriber: %v", err)
	}
	defer sub.Drop()

	// Router must receive & propagate the INTEREST before Python declares.
	time.Sleep(zenohtest.SubPropagationDelay)

	tok := startPython(t, "python_liveliness_token.py", "--key", key)
	defer tok.close(t)
	tok.waitFor(t, readyMarker, readyTimeout)

	// First event: alive.
	select {
	case s := <-ch:
		if s.Kind() != zenoh.SampleKindPut {
			t.Errorf("first event kind=%v, want Put", s.Kind())
		}
		if s.KeyExpr().String() != key {
			t.Errorf("first event key=%q, want %q", s.KeyExpr(), key)
		}
	case <-time.After(ioTimeout):
		t.Fatal("no liveliness Put event within ioTimeout")
	}

	// Tell Python to drop the token → expect Delete event.
	tok.sendLine(t, "DROP")
	tok.waitFor(t, doneMarker, ioTimeout)

	select {
	case s := <-ch:
		if s.Kind() != zenoh.SampleKindDelete {
			t.Errorf("second event kind=%v, want Delete", s.Kind())
		}
	case <-time.After(ioTimeout):
		t.Fatal("no liveliness Delete event within ioTimeout")
	}
}

// TestPyGetGoQueryable: Python sends Get; Go queryable replies.
func TestPyGetGoQueryable(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const (
		key   = "interop/pg2qbl"
		reply = "pong-from-go"
	)

	session := openGoSession(t)
	defer session.Close()

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}
	// The reply carries a timestamp with our ZID, so the test also checks
	// that zenoh-rust prints the ZID the way Id.String does.
	opts := &zenoh.QueryReplyOptions{TimeStamp: zenoh.NewTimeStamp(1, session.ZId()), HasTimeStamp: true}
	qbl, err := session.DeclareQueryable(ke, func(q *zenoh.Query) {
		if err := q.Reply(ke, zenoh.NewZBytesFromString(reply), opts); err != nil {
			t.Errorf("q.Reply: %v", err)
		}
	}, nil)
	if err != nil {
		t.Fatalf("DeclareQueryable: %v", err)
	}
	defer qbl.Drop()

	// Let the router propagate D_QUERYABLE.
	time.Sleep(zenohtest.SubPropagationDelay)

	get := startPython(t, "python_get.py", "--key", key)
	defer get.close(t)
	get.waitFor(t, readyMarker, readyTimeout)

	// Expect exactly one JSON line then DONE.
	line := get.readLine(t, ioTimeout)
	if line == doneMarker {
		t.Fatal("DONE with no reply from Go queryable")
	}
	rec, payload := decodeRecord(t, line)
	if rec.ReplyKind() != "ok" {
		t.Errorf("reply kind = %q, want ok", rec.ReplyKind())
	}
	if string(payload) != reply {
		t.Errorf("payload = %q, want %q", payload, reply)
	}
	if rec.Timestamp == nil || rec.Timestamp.NTP64 != 1 || rec.Timestamp.ZID != session.ZId().String() {
		t.Errorf("reply timestamp = %+v, want ntp64 1 and zid %s", rec.Timestamp, session.ZId())
	}
	get.waitFor(t, doneMarker, ioTimeout)
}
