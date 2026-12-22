//go:build zenoh_unstable

package zenoh

import (
	"testing"
)

// TestCancellationTokenCancelsGet verifies that triggering a
// CancellationToken closes the replies channel of a Get that accepted it
// via GetOptions.WithCancellation.
func TestCancellationTokenCancelsGet(t *testing.T) {
	router, sess := openMockSession(t)

	tok := NewCancellationToken()
	ke, _ := NewKeyExpr("demo/cancel/**")
	replies, err := sess.Get(ke, (&GetOptions{}).WithCancellation(tok))
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	// Let the REQUEST reach the router so the Get is truly in flight.
	receive(t, router.requests, "REQUEST")

	tok.Cancel()

	expectRepliesClosed(t, replies)

	if !tok.IsCancelled() {
		t.Error("token.IsCancelled should be true after Cancel")
	}
}
