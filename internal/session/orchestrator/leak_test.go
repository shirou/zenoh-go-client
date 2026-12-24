package orchestrator

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the package if any test leaves a goroutine behind: Close
// waits for every loop, link and dial.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
