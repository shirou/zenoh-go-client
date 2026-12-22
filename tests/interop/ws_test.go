//go:build interop

package interop

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// wsEndpoint is zenohd's WebSocket listener in docker-compose.yml.
const wsEndpoint = "ws/127.0.0.1:7450"

func openWSSession(t *testing.T) *zenoh.Session {
	t.Helper()
	zenohtest.RequireZenohd(t)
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
	session := zenohtest.MustOpen(t, wsEndpoint)
	requireRemoteLocator(t, session, wsEndpoint)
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

	putAndExpectPython(t, session, sub, key, "over-ws")
}

// TestPyPubGoWSSub: Python publishes over TCP; Go subscribes through
// zenohd's WebSocket listener, so zenohd writes the WebSocket frames.
func TestPyPubGoWSSub(t *testing.T) {
	session := openWSSession(t)
	defer session.Close()
	checkPyPubGoSub(t, session, "interop/ws/sub", 3)
}
