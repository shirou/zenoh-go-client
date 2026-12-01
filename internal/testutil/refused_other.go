//go:build !unix

package testutil

import (
	"net"
	"testing"
)

// RefusedTCPAddr returns a loopback "host:port" that refuses connects.
//
// Without raw socket access the port is only freed by closing a
// listener, so another listener may reuse it; see the unix variant for
// the stronger guarantee.
func RefusedTCPAddr(t testing.TB) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}
