//go:build !tinygo

package link

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

func init() {
	RegisterDialer(unixDialer{})
	RegisterListenerFactory(unixListenerFactory{})
}

// unixDialer connects to a Unix domain stream socket, the
// unixsock-stream/<path> locator. Framing is the same length-prefixed
// stream as TCP.
type unixDialer struct{}

func (unixDialer) Scheme() locator.Scheme { return locator.SchemeUnix }

func (unixDialer) Dial(ctx context.Context, loc locator.Locator, _ LinkConfig) (Link, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", loc.Address)
	if err != nil {
		return nil, fmt.Errorf("%s dial %q: %w", loc.Scheme, loc.Address, err)
	}
	return newStreamLink(conn, loc), nil
}

type unixListenerFactory struct{}

func (unixListenerFactory) Scheme() locator.Scheme { return locator.SchemeUnix }

// errSocketInUse reports a socket path another listener holds.
var errSocketInUse = errors.New("another process is listening on it")

// Listen binds the socket file at loc.Address. A socket file left behind
// by a process that exited without cleaning up is replaced; a socket some
// process still accepts on, or any other kind of file, is an error. Like
// zenohd, it holds a lock on <path>.lock while listening.
//
// The socket file's permissions follow the process umask. Restrict who
// may connect through the permissions of the directory that holds it.
func (unixListenerFactory) Listen(ctx context.Context, loc locator.Locator, _ LinkConfig) (Listener, error) {
	// Resolve a relative path now: the socket is unlinked by path on
	// Close, which must not depend on the working directory by then.
	abs, err := filepath.Abs(loc.Address)
	if err != nil {
		return nil, fmt.Errorf("%s listen %q: %w", loc.Scheme, loc.Address, err)
	}
	bound := loc
	bound.Address = abs

	release, err := lockSocketPath(abs)
	if err != nil {
		return nil, fmt.Errorf("%s listen %q: %w", loc.Scheme, loc.Address, err)
	}
	ln, err := bindUnix(ctx, bound)
	if err != nil {
		release()
		return nil, err
	}
	return &unixListener{streamListener: ln, release: release}, nil
}

func bindUnix(ctx context.Context, loc locator.Locator) (*streamListener, error) {
	// A process that does not take the lock (an older client, zenohd on a
	// platform without flock) may still be listening.
	if err := removeStaleSocket(ctx, loc); err != nil {
		return nil, err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", loc.Address)
	if err != nil {
		return nil, fmt.Errorf("%s listen %q: %w", loc.Scheme, loc.Address, err)
	}
	uln, ok := ln.(*net.UnixListener)
	if !ok {
		_ = ln.Close()
		return nil, fmt.Errorf("%s listen %q: returned %T, not *net.UnixListener", loc.Scheme, loc.Address, ln)
	}
	// net.UnixListener removes the socket file on Close. Accepted
	// connections have no address of their own, so they are named by the
	// listening socket.
	return &streamListener{ln: uln, loc: loc, remote: func(net.Conn) locator.Locator { return loc }}, nil
}

// unixListener releases the socket path lock once the socket is closed.
type unixListener struct {
	*streamListener
	release   func()
	closeOnce sync.Once
}

func (l *unixListener) Close() error {
	err := l.streamListener.Close()
	l.closeOnce.Do(l.release)
	return err
}

// staleProbeTimeout bounds the connect used to tell a live socket from a
// leftover one. A live listener on the same host answers at once.
const staleProbeTimeout = time.Second

// removeStaleSocket deletes the socket file at loc.Address if nothing is
// listening on it. zenohd and this transport both leave the file behind
// when killed, and bind fails while it exists.
func removeStaleSocket(ctx context.Context, loc locator.Locator) error {
	fi, err := os.Lstat(loc.Address)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s listen %q: %w", loc.Scheme, loc.Address, err)
	}
	if fi.Mode().Type() != fs.ModeSocket {
		return fmt.Errorf("%s listen %q: path exists and is not a socket", loc.Scheme, loc.Address)
	}
	d := net.Dialer{Timeout: staleProbeTimeout}
	c, err := d.DialContext(ctx, "unix", loc.Address)
	if err == nil {
		_ = c.Close()
		return fmt.Errorf("%s listen %q: %w", loc.Scheme, loc.Address, errSocketInUse)
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("%s listen %q: checking existing socket: %w", loc.Scheme, loc.Address, err)
	}
	if err := os.Remove(loc.Address); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s listen %q: removing stale socket: %w", loc.Scheme, loc.Address, err)
	}
	return nil
}
