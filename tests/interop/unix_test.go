//go:build interop

package interop

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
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
	conn, err := net.DialTimeout("unix", unixSocketPath, 2*time.Second)
	if err != nil {
		t.Skipf("zenohd Unix socket not reachable at %s (run `make interop-up` first): %v", unixSocketPath, err)
	}
	_ = conn.Close()
}

// TestGoUnixPublisherPySub: Go publishes through zenohd's Unix socket
// listener; Python subscribes over TCP.
func TestGoUnixPublisherPySub(t *testing.T) {
	requireZenohdUnix(t)

	const key = "interop/unix/pub"
	sub := startPython(t, "python_sub.py", "--key", key, "--count", "1")
	defer sub.close(t)
	sub.waitFor(t, readyMarker, readyTimeout)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	endpoint := "unixsock-stream/" + unixSocketPath
	session, err := zenoh.Open(ctx, zenoh.NewConfig().WithEndpoint(endpoint))
	if err != nil {
		t.Fatalf("zenoh.Open over Unix socket: %v", err)
	}
	defer session.Close()

	if info := session.LinkInfo(); info == nil || info.RemoteLocator != endpoint {
		t.Errorf("LinkInfo = %+v, want remote locator %s", info, endpoint)
	}

	time.Sleep(subPropagationDelay)
	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Put(ke, zenoh.NewZBytesFromString("over-unix"), nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	rec, payload := decodeRecord(t, sub.readLine(t, ioTimeout))
	if rec.Key != key || string(payload) != "over-unix" {
		t.Errorf("python got key=%q payload=%q", rec.Key, payload)
	}
	sub.waitFor(t, doneMarker, ioTimeout)
}
