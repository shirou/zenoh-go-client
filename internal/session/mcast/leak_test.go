package mcast

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain checks that Runtime.Close joins every goroutine Start launched.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
