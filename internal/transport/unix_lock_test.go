//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package transport

import (
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
)

// TestUnixListenHonoursZenohdLock: zenohd holds <path>.lock while it
// listens. A held lock refuses the path even when the socket file looks
// stale, and the socket file is left alone.
func TestUnixListenHonoursZenohdLock(t *testing.T) {
	path := unixSocketPath(t)
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	_ = stale.Close()

	lock, err := os.OpenFile(path+".lock", os.O_RDONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}

	if _, err := listenUnix(t, path); !errors.Is(err, errSocketInUse) {
		t.Fatalf("Listen: err = %v, want errSocketInUse", err)
	}
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("socket file removed while the lock was held: %v", err)
	}
}
