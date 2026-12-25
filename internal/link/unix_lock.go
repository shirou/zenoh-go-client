//go:build (linux || darwin || freebsd || netbsd || openbsd || dragonfly) && !tinygo

package link

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// lockSocketPath takes the lock zenoh's Rust implementation holds while
// it listens on a socket: an exclusive flock on <path>.lock. Without it,
// a zenohd started on the same path would delete our socket and take it
// over. The kernel drops the lock when the holder exits, so a held lock
// always means a live listener. The returned function releases the lock
// and removes the lock file, as zenohd does on close.
func lockSocketPath(path string) (release func(), err error) {
	lockPath := path + ".lock"
	f, err := os.OpenFile(lockPath, os.O_RDONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening lock file: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errSocketInUse
		}
		return nil, fmt.Errorf("locking %s: %w", lockPath, err)
	}
	return func() {
		_ = os.Remove(lockPath)
		_ = f.Close()
	}, nil
}
