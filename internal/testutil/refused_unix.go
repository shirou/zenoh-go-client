//go:build unix

package testutil

import (
	"net"
	"strconv"
	"syscall"
	"testing"
)

// RefusedTCPAddr returns a loopback "host:port" whose connects are
// refused for the lifetime of the test.
//
// It holds a TCP socket that is bound but never listening. Closing a
// listener instead would free the port: a concurrently running test
// could listen on it, or the kernel could pick it as the ephemeral
// source port of the dial and self-connect, so the dial would succeed.
func RefusedTCPAddr(t testing.TB) string {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	// syscall.Socket does not set close-on-exec the way net does, and
	// SOCK_CLOEXEC is not defined on darwin.
	syscall.CloseOnExec(fd)
	t.Cleanup(func() { syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatalf("getsockname: %v", err)
	}
	in4, ok := sa.(*syscall.SockaddrInet4)
	if !ok {
		t.Fatalf("getsockname: unexpected address type %T", sa)
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(in4.Port))
}
