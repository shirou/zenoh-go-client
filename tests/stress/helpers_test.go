//go:build interop && stress

// Package stress holds opt-in scale / throughput / startup-ordering tests.
// Build with `-tags "interop stress"` (see Makefile `interop-stress` target).
// Tests skip rather than fail when zenohd is not reachable on the host.
package stress

import (
	"testing"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// openSession opens a session on the zenohd of docker-compose.yml.
func openSession(t *testing.T) *zenoh.Session {
	t.Helper()
	return zenohtest.MustOpen(t, zenohtest.HostEndpoint)
}
