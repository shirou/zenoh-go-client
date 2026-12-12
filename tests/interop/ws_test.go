//go:build interop

package interop

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// wsEndpoint is zenohd's WebSocket listener in docker-compose.yml.
const wsEndpoint = "ws/127.0.0.1:7450"

func openWSSession(t *testing.T) *zenoh.Session {
	t.Helper()
	requireZenohd(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The healthcheck leaves 7450 out (see docker-compose.yml), so a
	// broken ws listener shows up here: fail rather than skip. Probe with a
	// full WebSocket handshake: older zenohd stops its ws listener after a
	// TCP connection that does not complete one.
	probe, _, err := websocket.Dial(ctx, "ws://127.0.0.1:7450/", nil)
	if err != nil {
		t.Fatalf("zenohd is up but its WebSocket listener at 127.0.0.1:7450 is not: %v", err)
	}
	_ = probe.CloseNow()
	session, err := zenoh.Open(ctx, zenoh.NewConfig().WithEndpoint(wsEndpoint))
	if err != nil {
		t.Fatalf("zenoh.Open over WebSocket: %v", err)
	}
	if info := session.LinkInfo(); info == nil || info.RemoteLocator != wsEndpoint {
		t.Errorf("LinkInfo = %+v, want remote locator %s", info, wsEndpoint)
	}
	return session
}

// TestGoWSPublisherPySub: Go publishes through zenohd's WebSocket
// listener; Python subscribes over TCP.
func TestGoWSPublisherPySub(t *testing.T) {
	const key = "interop/ws/pub"
	session := openWSSession(t)
	defer session.Close()
	sub := startPython(t, "python_sub.py", "--key", key, "--count", "1")
	defer sub.close(t)
	sub.waitFor(t, readyMarker, readyTimeout)

	time.Sleep(subPropagationDelay)
	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Put(ke, zenoh.NewZBytesFromString("over-ws"), nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	rec, payload := decodeRecord(t, sub.readLine(t, ioTimeout))
	if rec.Key != key || string(payload) != "over-ws" {
		t.Errorf("python got key=%q payload=%q", rec.Key, payload)
	}
	sub.waitFor(t, doneMarker, ioTimeout)
}

// TestPyPubGoWSSub: Python publishes over TCP; Go subscribes through
// zenohd's WebSocket listener, so zenohd writes the WebSocket frames.
func TestPyPubGoWSSub(t *testing.T) {
	const (
		key   = "interop/ws/sub"
		count = 3
	)
	session := openWSSession(t)
	defer session.Close()
	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatal(err)
	}
	ch := make(chan zenoh.Sample, count+1)
	sub, err := session.DeclareSubscriber(ke, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) { ch <- s },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()

	pub := startPython(t, "python_pub.py", "--key", key, "--count", fmt.Sprint(count))
	defer pub.close(t)
	pub.waitFor(t, readyMarker, readyTimeout)
	time.Sleep(subPropagationDelay)
	pub.signalGo(t)

	deadline := time.After(ioTimeout)
	for i := range count {
		select {
		case s := <-ch:
			if got, want := string(s.Payload().Bytes()), fmt.Sprintf("msg-%d", i); got != want {
				t.Errorf("sample[%d] = %q, want %q", i, got, want)
			}
		case <-deadline:
			t.Fatalf("received %d of %d samples over WebSocket", i, count)
		}
	}
}
