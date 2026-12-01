//go:build unix

package testutil

import (
	"errors"
	"net"
	"syscall"
	"testing"
)

func TestRefusedTCPAddrHoldsPortAndRefuses(t *testing.T) {
	addr := RefusedTCPAddr(t)

	// The port must stay reserved until cleanup; releasing it early
	// brings back the flake this helper exists to prevent.
	if ln, err := net.Listen("tcp4", addr); err == nil {
		ln.Close()
		t.Fatalf("listen on %s succeeded; port is not held", addr)
	} else if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("listen on %s: got %v, want EADDRINUSE", addr, err)
	}

	c, err := net.Dial("tcp4", addr)
	if err == nil {
		c.Close()
		t.Fatalf("dial %s succeeded; want connection refused", addr)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("dial %s: got %v, want ECONNREFUSED", addr, err)
	}
}
