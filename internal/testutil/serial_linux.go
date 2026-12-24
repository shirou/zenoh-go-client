//go:build !ppc64 && !ppc64le

package testutil

import (
	"fmt"
	"os"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

// SerialLine is two pseudo terminals joined like serial ports by a cable.
type SerialLine struct {
	A, B string // device paths

	mu     sync.Mutex
	mangle func([]byte) []byte
}

// NewSerialLine returns a line that lasts until the test ends.
func NewSerialLine(t *testing.T) *SerialLine {
	t.Helper()
	l := &SerialLine{}
	a, pathA := openPTY(t)
	b, pathB := openPTY(t)
	l.A, l.B = pathA, pathB
	var wg sync.WaitGroup
	wg.Go(func() { l.forward(b, a) })
	wg.Go(func() { l.forward(a, b) })
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
		wg.Wait()
	})
	return l
}

// SetMangle makes f change what crosses the line, in chunks of any size. nil
// restores the line.
func (l *SerialLine) SetMangle(f func([]byte) []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.mangle = f
}

func (l *SerialLine) forward(dst, src *os.File) {
	buf := make([]byte, 4096)
	for {
		n, err := src.Read(buf)
		if err != nil {
			return
		}
		data := buf[:n]
		l.mu.Lock()
		if l.mangle != nil {
			data = l.mangle(data)
		}
		l.mu.Unlock()
		if _, err := dst.Write(data); err != nil {
			return
		}
	}
}

// openPTY returns the master of a new pseudo terminal and the path of its
// slave.
func openPTY(t *testing.T) (master *os.File, slave string) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Skipf("no pseudo terminals: %v", err)
	}
	conn, err := master.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var n int
	var ioctlErr error
	if err := conn.Control(func(fd uintptr) {
		if ioctlErr = unix.IoctlSetPointerInt(int(fd), unix.TIOCSPTLCK, 0); ioctlErr == nil {
			n, ioctlErr = unix.IoctlGetInt(int(fd), unix.TIOCGPTN)
		}
	}); err != nil || ioctlErr != nil {
		t.Fatal(err, ioctlErr)
	}
	slave = fmt.Sprintf("/dev/pts/%d", n)

	// Held open for the whole test, as the master fails to read while no one
	// has the slave open. Raw, or the terminal would echo.
	hold, err := os.OpenFile(slave, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hold.Close() })
	conn, err = hold.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Control(func(fd uintptr) {
		var tio *unix.Termios
		if tio, ioctlErr = unix.IoctlGetTermios(int(fd), unix.TCGETS); ioctlErr == nil {
			tio.Iflag, tio.Oflag, tio.Lflag = 0, 0, 0
			ioctlErr = unix.IoctlSetTermios(int(fd), unix.TCSETS, tio)
		}
	}); err != nil || ioctlErr != nil {
		t.Fatal(err, ioctlErr)
	}
	return master, slave
}
