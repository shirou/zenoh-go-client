//go:build interop

package interop

import (
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// Run interop tests with: `make interop-up && go test -tags interop ./tests/interop/...`.

// zenohdIsAtLeast110 reports whether the router under test is zenoh 1.10 or
// later. The compose files default to 1.0.0. A tag that is no version, such as
// "latest", counts as recent.
func zenohdIsAtLeast110() bool {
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

// awaitSubscriber waits until zenohd has announced a subscriber matching ke
// to the session. A Python script prints READY without waiting for zenohd to
// process its declaration, and zenohd drops what is put before that.
func awaitSubscriber(t *testing.T, session *zenoh.Session, ke zenoh.KeyExpr) {
	t.Helper()
	pub, err := session.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatalf("DeclarePublisher: %v", err)
	}
	defer pub.Drop()
	awaitMatching(t, pub)
}

// awaitMatching waits until pub knows a matching subscriber.
func awaitMatching(t *testing.T, pub *zenoh.Publisher) {
	t.Helper()
	zenohtest.Await(t, "a subscriber matching "+pub.KeyExpr().String(), ioTimeout, func() bool {
		st, err := pub.GetMatchingStatus()
		if err != nil {
			t.Fatalf("GetMatchingStatus: %v", err)
		}
		return st.Matching
	})
}

// awaitQueryable is awaitSubscriber for a queryable. Until zenohd knows the
// queryable, it ends a Get without a reply.
func awaitQueryable(t *testing.T, session *zenoh.Session, ke zenoh.KeyExpr) {
	t.Helper()
	querier, err := session.DeclareQuerier(ke, nil)
	if err != nil {
		t.Fatalf("DeclareQuerier: %v", err)
	}
	defer querier.Drop()
	zenohtest.Await(t, "a queryable matching "+ke.String(), ioTimeout, func() bool {
		st, err := querier.GetMatchingStatus()
		if err != nil {
			t.Fatalf("GetMatchingStatus: %v", err)
		}
		return st.Matching
	})
}

// awaitToken waits until zenohd knows a liveliness token matching ke.
func awaitToken(t *testing.T, session *zenoh.Session, ke zenoh.KeyExpr) {
	t.Helper()
	zenohtest.Await(t, "a token matching "+ke.String(), ioTimeout, func() bool {
		replies, err := session.Liveliness().Get(ke, nil)
		if err != nil {
			t.Fatalf("Liveliness.Get: %v", err)
		}
		return len(zenohtest.CollectPayloads(t, replies, ioTimeout)) > 0
	})
}

// awaitFromOutside runs await, one of the functions above, on a session of its
// own. That is for an entity the test itself declared: its session is not told
// about it.
func awaitFromOutside(t *testing.T, await func(*testing.T, *zenoh.Session, zenoh.KeyExpr), ke zenoh.KeyExpr) {
	t.Helper()
	session := openGoSession(t)
	defer session.Close()
	await(t, session, ke)
}

// putAndExpectPython puts payload on key and checks that the python_sub.py
// behind sub, started with --count 1, reports it.
func putAndExpectPython(t *testing.T, session *zenoh.Session, sub *pyProc, key, payload string) {
	t.Helper()
	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatal(err)
	}
	awaitSubscriber(t, session, ke)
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
	awaitFromOutside(t, awaitSubscriber, ke)
	pub.signalGo(t)

	deadline := time.After(ioTimeout)
	for i := range count {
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

	awaitSubscriber(t, session, ke)

	for i := range count {
		if err := pub.Put(zenoh.NewZBytesFromString(fmt.Sprintf("hello-%d", i)), nil); err != nil {
			t.Fatalf("pub.Put[%d]: %v", i, err)
		}
	}

	for i := range count {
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

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}
	awaitQueryable(t, session, ke)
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

	awaitFromOutside(t, awaitToken, ke)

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
	if !slices.Contains(keys, tokenKey) {
		t.Errorf("liveliness get returned %v, want one entry %q", keys, tokenKey)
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

	awaitFromOutside(t, awaitQueryable, ke)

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
