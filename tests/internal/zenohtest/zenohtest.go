// Package zenohtest holds the helpers shared by the suites that run
// against the docker compose files in tests/.
package zenohtest

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

const (
	// HostEndpoint is where docker-compose.yml exposes zenohd.
	HostEndpoint = "tcp/" + hostAddr
	hostAddr     = "127.0.0.1:7447"

	// SubPropagationDelay gives the router time to propagate a freshly
	// declared Subscriber/Queryable/Token back to this client before the
	// test starts emitting samples. Empirically 200ms is comfortable over
	// localhost docker; shorter values cause intermittent early-send drops.
	SubPropagationDelay = 200 * time.Millisecond

	pollInterval = 50 * time.Millisecond
)

// RequireZenohd skips the test unless zenohd accepts a dial on HostEndpoint.
func RequireZenohd(t *testing.T) {
	t.Helper()
	RequireReachable(t, "tcp", hostAddr, "zenohd", "interop-up")
}

// RequireReachable skips the test unless addr accepts a dial. name and
// makeTarget tell the reader of the skip message what is missing and how
// to start it: if the Makefile target hasn't been run, we'd rather skip
// than fail loudly.
func RequireReachable(t *testing.T, network, addr, name, makeTarget string) {
	t.Helper()
	conn, err := net.DialTimeout(network, addr, 2*time.Second)
	if err != nil {
		t.Skipf("%s not reachable at %s (run `make %s` first): %v", name, addr, makeTarget, err)
	}
	_ = conn.Close()
}

// AwaitReachable polls a TCP address until it accepts a dial, and fails
// the test on timeout.
func AwaitReachable(t *testing.T, addr string, timeout time.Duration) {
	t.Helper()
	Await(t, addr+" to accept connections", timeout, func() bool {
		conn, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	})
}

// Await polls cond until it returns true, and fails the test on timeout.
// what completes the sentence "timeout waiting for ...".
func Await(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout after %v waiting for %s", timeout, what)
		}
		time.Sleep(pollInterval)
	}
}

// Open opens a session with cfg, allowing it 5 seconds.
func Open(cfg zenoh.Config) (*zenoh.Session, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return zenoh.Open(ctx, cfg)
}

// MustOpen opens a client session on endpoint. Each tweak mutates the
// config after the endpoint is set.
func MustOpen(t *testing.T, endpoint string, tweaks ...func(*zenoh.Config)) *zenoh.Session {
	t.Helper()
	cfg := zenoh.NewConfig().WithEndpoint(endpoint)
	for _, tweak := range tweaks {
		tweak(&cfg)
	}
	s, err := Open(cfg)
	if err != nil {
		t.Fatalf("zenoh.Open(%s): %v", endpoint, err)
	}
	return s
}

// CollectPayloads drains a Get reply channel until it closes (after
// RESPONSE_FINAL), returning the payload of each successful data reply in
// arrival order. An error reply fails the test but draining continues;
// exceeding timeout without the channel closing also fails the test.
func CollectPayloads(t *testing.T, ch <-chan zenoh.Reply, timeout time.Duration) []string {
	t.Helper()
	deadline := time.After(timeout)
	var out []string
	for {
		select {
		case r, ok := <-ch:
			if !ok {
				return out
			}
			s, hasSample := r.Sample()
			if !hasSample {
				t.Errorf("got err reply, want sample")
				continue
			}
			out = append(out, string(s.Payload().Bytes()))
		case <-deadline:
			t.Fatalf("reply channel did not close within %v; got %v", timeout, out)
		}
	}
}
