package serialpoll

import (
	"bytes"
	"errors"
	"os"
	"sync"
	"testing"
	"time"
)

// loopback is a device that returns what it was sent, and takes at most three
// bytes at a time and nothing on every other call.
type loopback struct {
	mu   sync.Mutex
	buf  []byte
	busy bool
	err  error
}

func (l *loopback) Read(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := copy(b, l.buf)
	l.buf = l.buf[n:]
	return n, l.err
}

func (l *loopback) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.busy = !l.busy; l.busy {
		return 0, l.err
	}
	n := min(3, len(b))
	l.buf = append(l.buf, b[:n]...)
	return n, l.err
}

func newPort(dev Device) *Port { return New(dev, func() error { return nil }) }

func TestWriteSendsEverything(t *testing.T) {
	p := newPort(&loopback{})
	want := []byte("0123456789")
	if n, err := p.Write(want); n != len(want) || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	got := make([]byte, 32)
	n, err := p.Read(got)
	if err != nil || !bytes.Equal(got[:n], want) {
		t.Fatalf("Read = %q, %v, want %q", got[:n], err, want)
	}
}

func TestReadWaitsForData(t *testing.T) {
	dev := &loopback{}
	p := newPort(dev)
	time.AfterFunc(20*time.Millisecond, func() { _, _ = p.Write([]byte("x")) })
	var b [4]byte
	if n, err := p.Read(b[:]); n != 1 || err != nil {
		t.Fatalf("Read = %d, %v, want 1 byte", n, err)
	}
}

func TestDeadlineInterruptsWaitingRead(t *testing.T) {
	p := newPort(&loopback{})
	time.AfterFunc(20*time.Millisecond, func() { _ = p.SetDeadline(time.Now()) })
	var b [4]byte
	if _, err := p.Read(b[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read: %v, want ErrDeadlineExceeded", err)
	}
	if _, err := p.Write(b[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Write: %v, want ErrDeadlineExceeded", err)
	}
	// Removing the deadline makes the port usable again.
	if err := p.SetDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Write(b[:]); err != nil {
		t.Fatal(err)
	}
}

// slow is a device whose Write returns once everything is sent, as that of a
// UART does.
type slow struct{ loopback }

func (*slow) Write(b []byte) (int, error) {
	time.Sleep(time.Duration(len(b)) * 100 * time.Microsecond)
	return len(b), nil
}

func TestDeadlineInterruptsSlowWrite(t *testing.T) {
	p := newPort(&slow{})
	time.AfterFunc(20*time.Millisecond, func() { _ = p.SetDeadline(time.Now()) })
	frame := make([]byte, 10_000) // takes a second
	if n, err := p.Write(frame); n == len(frame) || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Write = %d, %v, want ErrDeadlineExceeded before the end", n, err)
	}
}

func TestReadDeadlineLeavesWriteAlone(t *testing.T) {
	p := newPort(&loopback{})
	if err := p.SetReadDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	var b [4]byte
	if _, err := p.Read(b[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read: %v, want ErrDeadlineExceeded", err)
	}
}

func TestDeviceErrorAndClose(t *testing.T) {
	want := errors.New("unplugged")
	closes := 0
	p := New(&loopback{err: want}, func() error { closes++; return nil })
	var b [4]byte
	if _, err := p.Read(b[:]); !errors.Is(err, want) {
		t.Fatalf("Read: %v, want %v", err, want)
	}
	if _, err := p.Write(b[:]); !errors.Is(err, want) {
		t.Fatalf("Write: %v, want %v", err, want)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("second Close: %v, want ErrClosed", err)
	}
	if _, err := p.Read(b[:]); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Read after Close: %v, want ErrClosed", err)
	}
	if closes != 1 {
		t.Fatalf("onClose ran %d times", closes)
	}
}
