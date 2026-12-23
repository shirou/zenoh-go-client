//go:build interop

package interop

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/shirou/zenoh-go-client/internal/testutil"
	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// zenohd's WebSocket listener in docker-compose.yml.
const (
	wsAddr     = "127.0.0.1:7450"
	wsEndpoint = "ws/" + wsAddr
)

func openWSSession(t *testing.T) *zenoh.Session {
	t.Helper()
	requireZenohdWS(t)
	session := zenohtest.MustOpen(t, wsEndpoint)
	requireRemoteLocator(t, session, wsEndpoint)
	return session
}

func requireZenohdWS(t *testing.T) {
	t.Helper()
	zenohtest.RequireZenohd(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The healthcheck leaves 7450 out (see docker-compose.yml), so a
	// broken ws listener shows up here: fail rather than skip. Probe with a
	// full WebSocket handshake: older zenohd stops its ws listener after a
	// TCP connection that does not complete one.
	probe, _, err := websocket.Dial(ctx, "ws://"+wsAddr+"/", nil)
	if err != nil {
		t.Fatalf("zenohd is up but its WebSocket listener at %s is not: %v", wsAddr, err)
	}
	_ = probe.CloseNow()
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

// TestGoWSSThroughProxy: Go reaches zenohd's WebSocket listener through a
// TLS-terminating proxy, in both directions.
func TestGoWSSThroughProxy(t *testing.T) {
	requireZenohdWS(t)
	certs, err := testutil.GenerateTLSCerts("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "wss/" + testutil.StartTLSProxy(t, wsAddr, certs, false)
	session := zenohtest.MustOpen(t, endpoint, func(c *zenoh.Config) {
		c.TLS.RootCACertificateBase64 = base64.StdEncoding.EncodeToString(certs.CA)
	})
	defer session.Close()
	requireRemoteLocator(t, session, endpoint)

	const key = "interop/wss/pub"
	sub := startPython(t, "python_sub.py", "--key", key, "--count", "1")
	defer sub.close(t)
	sub.waitFor(t, readyMarker, readyTimeout)
	putAndExpectPython(t, session, sub, key, "over-wss")
	checkPyPubGoSub(t, session, "interop/wss/sub", 3)
}
