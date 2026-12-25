// Package serialpoll adds deadlines to serial devices that cannot wait for
// data by themselves, such as the UART of a microcontroller.
package serialpoll

import (
	"io"
	"os"
	"sync"
	"time"
)

// interval is the pause before looking again for data. At 115200 baud about 12
// bytes arrive in it, and the UARTs of TinyGo buffer 128, dropping the rest. At
// 921600 baud a pause that ends a little late is enough to lose some.
const interval = time.Millisecond

// writeChunk is how many bytes the device gets at a time. A UART only returns
// once it has sent them, and a deadline has no effect until then: this many
// take 67 ms at 9600 baud, a whole frame more than a second.
const writeChunk = 64

// Device is a serial device whose calls return 0, nil instead of waiting when
// nothing has arrived or, unless Write waits by itself, nothing can be sent.
type Device = io.ReadWriter

// Port reads and writes a Device, waiting as long as its deadlines allow. It
// allows one reader next to one writer.
type Port struct {
	dev     Device
	onClose func() error

	mu            sync.Mutex
	readDeadline  time.Time
	writeDeadline time.Time
	closed        bool
}

// New returns a Port on dev. Close calls onClose, once.
func New(dev Device, onClose func() error) *Port {
	return &Port{dev: dev, onClose: onClose}
}

// Read waits until at least one byte has arrived.
func (p *Port) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	for {
		if err := p.check(&p.readDeadline); err != nil {
			return 0, err
		}
		if n, err := p.dev.Read(b); n > 0 || err != nil {
			return n, err
		}
		time.Sleep(interval)
	}
}

// Write waits until the device has taken all of b.
func (p *Port) Write(b []byte) (int, error) {
	written := 0
	for written < len(b) {
		if err := p.check(&p.writeDeadline); err != nil {
			return written, err
		}
		n, err := p.dev.Write(b[written:min(written+writeChunk, len(b))])
		written += n
		if err != nil {
			return written, err
		}
		if n == 0 {
			time.Sleep(interval)
		}
	}
	return written, nil
}

func (p *Port) check(deadline *time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return os.ErrClosed
	}
	if !deadline.IsZero() && !time.Now().Before(*deadline) {
		return os.ErrDeadlineExceeded
	}
	return nil
}

// SetDeadline sets the deadline of calls to come and of those that are
// waiting. The zero time removes it.
func (p *Port) SetDeadline(t time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.readDeadline, p.writeDeadline = t, t
	return nil
}

// SetReadDeadline is SetDeadline for Read only.
func (p *Port) SetReadDeadline(t time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.readDeadline = t
	return nil
}

// Close must not be called while a Read or Write still uses the device; a
// deadline in the past ends them.
func (p *Port) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return os.ErrClosed
	}
	p.closed = true
	return p.onClose()
}
