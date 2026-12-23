//go:build interop

package interop

import (
	"testing"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// udpEndpoint is zenohd's UDP listener in docker-compose.yml.
const udpEndpoint = "udp/127.0.0.1:7451"

func openUDPSession(t *testing.T) *zenoh.Session {
	t.Helper()
	zenohtest.RequireZenohd(t)
	session := zenohtest.MustOpen(t, udpEndpoint)
	requireRemoteLocator(t, session, udpEndpoint)
	return session
}

// TestGoUDPPublisherPySub: Go publishes through zenohd's UDP listener; Python
// subscribes over TCP.
func TestGoUDPPublisherPySub(t *testing.T) {
	const key = "interop/udp/pub"
	session := openUDPSession(t)
	defer session.Close()
	sub := startPython(t, "python_sub.py", "--key", key, "--count", "1")
	defer sub.close(t)
	sub.waitFor(t, readyMarker, readyTimeout)

	putAndExpectPython(t, session, sub, key, "over-udp")
}

// TestPyPubGoUDPSub: Python publishes over TCP; Go subscribes through zenohd's
// UDP listener.
func TestPyPubGoUDPSub(t *testing.T) {
	session := openUDPSession(t)
	defer session.Close()
	checkPyPubGoSub(t, session, "interop/udp/sub", 3)
}
