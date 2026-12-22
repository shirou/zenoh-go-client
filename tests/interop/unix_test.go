//go:build interop

package interop

import (
	"testing"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
)

// unixSocketPath is the socket zenohd in docker-compose.yml listens on,
// through the ./sock bind mount. It is relative to the test's working
// directory so a deep checkout cannot push it past the ~100-byte limit
// on socket paths.
const unixSocketPath = "sock/zenohd.sock"

// requireZenohdUnix skips unless zenohd's Unix socket accepts connections.
// Docker Desktop does not pass Unix sockets through bind mounts, so this
// test only runs where docker shares the host kernel.
func requireZenohdUnix(t *testing.T) {
	t.Helper()
	zenohtest.RequireReachable(t, "unix", unixSocketPath, "zenohd Unix socket", "interop-up")
}

// TestGoUnixPublisherPySub: Go publishes through zenohd's Unix socket
// listener; Python subscribes over TCP.
func TestGoUnixPublisherPySub(t *testing.T) {
	requireZenohdUnix(t)

	const key = "interop/unix/pub"
	sub := startPython(t, "python_sub.py", "--key", key, "--count", "1")
	defer sub.close(t)
	sub.waitFor(t, readyMarker, readyTimeout)

	endpoint := "unixsock-stream/" + unixSocketPath
	session := zenohtest.MustOpen(t, endpoint)
	defer session.Close()
	requireRemoteLocator(t, session, endpoint)
	putAndExpectPython(t, session, sub, key, "over-unix")
}
