package handshake

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the package if any test leaves a goroutine behind, such
// as the context watcher runHandshake starts for each exchange.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
