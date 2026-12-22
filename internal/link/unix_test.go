package link

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

// unixSocketPath returns a socket path in a fresh directory. It avoids
// t.TempDir: sun_path holds about 100 bytes, which long test names in
// t.TempDir's path can exceed.
func unixSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "zu")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "z.sock")
}

func listenUnix(t *testing.T, path string) (Listener, error) {
	t.Helper()
	return listen(t, locator.SchemeUnix, path)
}

func TestUnixRoundtrip(t *testing.T) {
	path := unixSocketPath(t)
	ln, err := listenUnix(t, path)
	if err != nil {
		t.Fatal(err)
	}
	want := locator.Locator{Scheme: locator.SchemeUnix, Address: path}
	if got := ln.Addr(); got.String() != want.String() {
		t.Errorf("Addr = %v, want %v", got, want)
	}

	dialed, accepted := connect(t, ln)
	if got := accepted.RemoteLocator(); got.String() != want.String() {
		t.Errorf("accepted RemoteLocator = %v, want %v", got, want)
	}
	exchangeBatches(t, dialed, accepted)
}

func TestUnixCloseRemovesSocketAndLockFiles(t *testing.T) {
	path := unixSocketPath(t)
	ln, err := listenUnix(t, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, path + ".lock"} {
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s still present after Close: %v", p, err)
		}
	}
	// The path is free again.
	if _, err := listenUnix(t, path); err != nil {
		t.Fatalf("Listen after Close: %v", err)
	}
}

// TestUnixListenResolvesRelativePath: Close removes the socket it bound
// even after the working directory changed.
func TestUnixListenResolvesRelativePath(t *testing.T) {
	path := unixSocketPath(t)
	t.Chdir(filepath.Dir(path))
	ln, err := listenUnix(t, filepath.Base(path))
	if err != nil {
		t.Fatal(err)
	}
	if got := ln.Addr().Address; got != path {
		t.Errorf("Addr = %q, want %q", got, path)
	}
	t.Chdir(t.TempDir())
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("socket file still present after Close: %v", err)
	}
}

func TestUnixListenReplacesStaleSocket(t *testing.T) {
	path := unixSocketPath(t)
	// A process killed while listening leaves its socket file behind.
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	old.SetUnlinkOnClose(false)
	_ = old.Close()

	ln, err := listenUnix(t, path)
	if err != nil {
		t.Fatalf("Listen over a stale socket: %v", err)
	}
	connect(t, ln)
}

func TestUnixListenRefusesLiveSocket(t *testing.T) {
	path := unixSocketPath(t)
	first, err := listenUnix(t, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := listenUnix(t, path); !errors.Is(err, errSocketInUse) {
		t.Fatalf("second Listen: err = %v, want errSocketInUse", err)
	}
	// The refused Listen must leave the first listener reachable.
	dialed, accepted := connect(t, first)
	exchangeBatches(t, dialed, accepted)
}

func TestUnixListenRefusesNonSocket(t *testing.T) {
	path := unixSocketPath(t)
	if err := os.WriteFile(path, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listenUnix(t, path); err == nil {
		t.Fatal("Listen over a regular file succeeded")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "data" {
		t.Errorf("regular file was touched: %q, %v", b, err)
	}
}

func TestUnixDialMissingSocket(t *testing.T) {
	loc := locator.Locator{Scheme: locator.SchemeUnix, Address: unixSocketPath(t)}
	_, err := DialerFor(locator.SchemeUnix).Dial(context.Background(), loc, LinkConfig{})
	if err == nil || !strings.Contains(err.Error(), string(locator.SchemeUnix)) {
		t.Fatalf("Dial: err = %v, want an error naming the scheme", err)
	}
}
