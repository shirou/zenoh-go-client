package session

import (
	"testing"

	"go.uber.org/goleak"
)

// TestMain enforces that every test in this package leaves zero stray
// goroutines after completion. Session.Close() is expected to join every
// goroutine it starts before returning.
//
// It validates the coordination scaffold (closing channel,
// WaitGroup, closeOnce). Any reader/writer/keepalive goroutine that
// fails to honour the closing channel surfaces here as a leak.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}
