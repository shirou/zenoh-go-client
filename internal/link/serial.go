package link

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

func init() {
	RegisterDialer(serialDialer{})
	RegisterListenerFactory(serialListenerFactory{})
}

const (
	// serialDialTimeout bounds the wait for an answer, so that the endpoints
	// after this one get their turn. A board that restarts when its port is
	// opened needs a few seconds.
	serialDialTimeout = 5 * time.Second
	// serialInitInterval is how often a dialer repeats its Init. The other
	// side misses those sent before it opened the port.
	serialInitInterval = time.Second
	// serialResetDelay is how long a dialer waits after a Reset, while the
	// other side gives up the previous link.
	serialResetDelay = 250 * time.Millisecond
	// serialReopenDelay is the pause after a port could not be opened again.
	serialReopenDelay = time.Second
)

var errSerialReset = errors.New("the other side of the serial line started over")

// serialConfig is the part of a serial locator after '#'.
type serialConfig struct {
	baudRate  uint32
	exclusive bool
}

func parseSerialConfig(loc locator.Locator) (serialConfig, error) {
	cfg := serialConfig{baudRate: 9600, exclusive: true} // the defaults of zenoh-rust
	for k, v := range loc.Config {
		switch k {
		case "baudrate":
			n, err := strconv.ParseUint(v, 10, 32)
			if err != nil || n == 0 {
				return cfg, fmt.Errorf("invalid baudrate %q", v)
			}
			cfg.baudRate = uint32(n)
		case "exclusive":
			b, err := strconv.ParseBool(v)
			if err != nil {
				return cfg, fmt.Errorf("invalid exclusive %q", v)
			}
			cfg.exclusive = b
		case "tout", "release_on_close":
			// Of zenoh-rust: the delay after a Reset, and whether a listener
			// closes the port between links. Fixed here.
		default:
			return cfg, fmt.Errorf("unknown setting %q", k)
		}
	}
	return cfg, nil
}

// serialDevice is an open serial device. A deadline also interrupts a call that
// is already waiting, which then fails with os.ErrDeadlineExceeded.
type serialDevice interface {
	io.ReadWriteCloser
	SetDeadline(t time.Time) error
	SetReadDeadline(t time.Time) error
}

// serialPort exchanges frames over an open serial device. It allows one
// reader next to any number of writers.
type serialPort struct {
	dev     serialDevice
	release func()

	unread []byte // read from dev, not consumed yet
	chunk  [512]byte

	writeMu  sync.Mutex
	writeBuf []byte
}

func openSerialPort(path string, cfg serialConfig) (*serialPort, error) {
	dev, release, err := openSerialDevice(path, cfg)
	if err != nil {
		return nil, err
	}
	return &serialPort{dev: dev, release: release}, nil
}

func (p *serialPort) close() {
	p.release()
	_ = p.dev.Close()
}

// readFrame returns the next intact frame, with a payload that is valid until
// the next call. Damaged ones are dropped, as UDP does with a bad checksum.
// After a timeout it can be called again and loses nothing.
func (p *serialPort) readFrame() (flags byte, payload []byte, err error) {
	for {
		if i := bytes.IndexByte(p.unread, 0); i >= 0 {
			frame := p.unread[:i]
			p.unread = p.unread[i+1:]
			if flags, payload, err := decodeSerialFrame(frame); err == nil {
				return flags, payload, nil
			}
			continue
		}
		if len(p.unread) > serialMaxEncoded {
			// The zero that ended it is lost. What is left makes the rest of
			// it a damaged frame.
			p.unread = p.unread[:serialMaxEncoded]
		}
		n, err := p.dev.Read(p.chunk[:])
		if err != nil {
			return 0, nil, err
		}
		p.unread = append(p.unread, p.chunk[:n]...)
	}
}

func (p *serialPort) writeFrame(flags byte, payload []byte) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	var err error
	if p.writeBuf, err = appendSerialFrame(p.writeBuf[:0], flags, payload); err != nil {
		return err
	}
	_, err = p.dev.Write(p.writeBuf)
	return err
}

// interruptible runs f, whose reads and writes fail once ctx is done.
func (p *serialPort) interruptible(ctx context.Context, f func() error) error {
	if err := p.dev.SetDeadline(time.Time{}); err != nil {
		return err
	}
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = p.dev.SetDeadline(time.Unix(1, 0))
		close(interrupted)
	})
	err := f()
	if !stop() {
		<-interrupted // so that it does not hit the next user of the port
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// connect is the dialing side of the exchange that starts a link: Init is
// answered with Init+Ack, or with Reset if the other side still had a link.
func (p *serialPort) connect(ctx context.Context) error {
	return p.interruptible(ctx, func() error {
		for {
			if err := p.writeFrame(serialFlagInit, nil); err != nil {
				return err
			}
			if err := p.dev.SetReadDeadline(time.Now().Add(serialInitInterval)); err != nil {
				return err
			}
			// Checked last, as the line above may have undone the interruption.
			if err := ctx.Err(); err != nil {
				return err
			}
			switch flags, err := p.readHandshakeFrame(); {
			case errors.Is(err, os.ErrDeadlineExceeded):
			case err != nil:
				return err
			case flags&serialFlagReset != 0:
				select {
				case <-time.After(serialResetDelay):
				case <-ctx.Done():
					return ctx.Err()
				}
			default:
				return nil
			}
		}
	})
}

// readHandshakeFrame returns the flags of the next answer to an Init and
// ignores what is left of a previous link.
func (p *serialPort) readHandshakeFrame() (byte, error) {
	for {
		flags, _, err := p.readFrame()
		if err != nil || flags&serialFlagReset != 0 || flags == serialFlagInit|serialFlagAck {
			return flags, err
		}
	}
}

// accept waits for an Init and answers it.
func (p *serialPort) accept(ctx context.Context) error {
	return p.interruptible(ctx, func() error {
		for {
			flags, _, err := p.readFrame()
			if err != nil {
				return err
			}
			if flags == serialFlagInit {
				return p.writeFrame(serialFlagInit|serialFlagAck, nil)
			}
		}
	})
}

type serialDialer struct{}

func (serialDialer) Scheme() locator.Scheme { return locator.SchemeSerial }

func (serialDialer) Dial(ctx context.Context, loc locator.Locator, lcfg LinkConfig) (Link, error) {
	cfg, err := parseSerialConfig(loc)
	if err != nil {
		return nil, fmt.Errorf("serial dial %q: %w", loc.Address, err)
	}
	port, err := openSerialPort(loc.Address, cfg)
	if err != nil {
		return nil, fmt.Errorf("serial dial: %w", err)
	}
	ctx, cancel := lcfg.handshakeContext(ctx)
	defer cancel()
	ctx, cancelTimeout := context.WithTimeout(ctx, serialDialTimeout)
	defer cancelTimeout()
	if err := port.connect(ctx); err != nil {
		port.close()
		return nil, fmt.Errorf("serial dial %q: %w", loc.Address, err)
	}
	return newSerialLink(port, loc, false, func(bool) { port.close() })
}

// serialLink is the one link that a serial line carries at a time. A frame is
// one batch.
type serialLink struct {
	port     *serialPort
	loc      locator.Locator
	accepted bool
	// release takes the port back once nothing uses it any more. broken
	// tells that it cannot be used again as it is.
	release func(broken bool)

	readMu    sync.Mutex
	gotBatch  bool
	writeMu   sync.Mutex
	over      bool // the other side has started over, guarded by writeMu
	closed    atomic.Bool
	broken    atomic.Bool
	closeOnce sync.Once
}

func newSerialLink(port *serialPort, loc locator.Locator, accepted bool, release func(broken bool)) (Link, error) {
	if err := port.dev.SetDeadline(time.Time{}); err != nil {
		release(true)
		return nil, err
	}
	return &serialLink{port: port, loc: loc, accepted: accepted, release: release}, nil
}

func (l *serialLink) ReadBatch(buf []byte) (int, error) {
	l.readMu.Lock()
	defer l.readMu.Unlock()
	for {
		if l.closed.Load() {
			return 0, net.ErrClosed
		}
		flags, payload, err := l.port.readFrame()
		if err != nil {
			return 0, l.ioError(err)
		}
		switch {
		case flags&serialFlagReset != 0:
			_ = l.endWrites(nil)
			return 0, errSerialReset
		case flags == serialFlagInit && l.accepted && !l.gotBatch:
			// The dialer repeated its Init before our answer reached it.
			if err := l.port.writeFrame(serialFlagInit|serialFlagAck, nil); err != nil {
				return 0, l.ioError(err)
			}
		case flags == serialFlagInit:
			if err := l.endWrites(func() error { return l.port.writeFrame(serialFlagReset, nil) }); err != nil {
				return 0, l.ioError(err)
			}
			return 0, errSerialReset
		case flags == 0 && len(payload) > 0:
			l.gotBatch = true
			return copy(buf, payload), nil
		}
	}
}

// endWrites makes every later WriteBatch fail and then runs last, if any.
// The session still sends a CLOSE when it drops the link. The other side is
// waiting for the answer to its Init by then, and zenoh-pico stops connecting
// if it reads anything else.
func (l *serialLink) endWrites(last func() error) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	l.over = true
	if last == nil {
		return nil
	}
	return last()
}

func (l *serialLink) WriteBatch(batch []byte) error {
	l.writeMu.Lock()
	defer l.writeMu.Unlock()
	if l.closed.Load() {
		return net.ErrClosed
	}
	if l.over {
		return errSerialReset
	}
	if err := l.port.writeFrame(0, batch); err != nil {
		// Even if only Close interrupted it, half a frame may be out.
		l.broken.Store(true)
		return l.ioError(err)
	}
	return nil
}

// ioError marks the port as broken, unless err only comes from Close.
func (l *serialLink) ioError(err error) error {
	if l.closed.Load() && errors.Is(err, os.ErrDeadlineExceeded) {
		return net.ErrClosed
	}
	l.broken.Store(true)
	return err
}

func (l *serialLink) Close() error {
	l.closeOnce.Do(func() {
		l.closed.Store(true)
		_ = l.port.dev.SetDeadline(time.Unix(1, 0))
		l.readMu.Lock()
		defer l.readMu.Unlock()
		l.writeMu.Lock()
		defer l.writeMu.Unlock()
		l.release(l.broken.Load())
	})
	return nil
}

func (l *serialLink) RemoteLocator() locator.Locator { return l.loc }
func (l *serialLink) LocalAddress() string           { return l.loc.Address }
func (l *serialLink) DatagramMTU() int               { return serialMTU }

type serialListenerFactory struct{}

func (serialListenerFactory) Scheme() locator.Scheme { return locator.SchemeSerial }

func (serialListenerFactory) Listen(_ context.Context, loc locator.Locator, _ LinkConfig) (Listener, error) {
	cfg, err := parseSerialConfig(loc)
	if err != nil {
		return nil, fmt.Errorf("serial listen %q: %w", loc.Address, err)
	}
	port, err := openSerialPort(loc.Address, cfg)
	if err != nil {
		return nil, fmt.Errorf("serial listen: %w", err)
	}
	l := &serialListener{loc: loc, cfg: cfg, idle: make(chan *serialPort, 1)}
	l.closeCtx, l.cancel = context.WithCancel(context.Background())
	l.idle <- port
	return l, nil
}

// serialListener accepts one link at a time. It keeps the port open between
// them, since opening one restarts many boards, and opens it again only after
// an error, such as when a USB adapter was unplugged.
type serialListener struct {
	loc      locator.Locator
	cfg      serialConfig
	closeCtx context.Context
	cancel   context.CancelFunc

	mu sync.Mutex // orders putting back a port and Close
	// idle holds the port while neither Accept nor a link has it, or nil if
	// it has to be opened. It stays empty after Close.
	idle chan *serialPort
}

func (l *serialListener) Scheme() locator.Scheme { return l.loc.Scheme }
func (l *serialListener) Addr() locator.Locator  { return l.loc }

func (l *serialListener) Accept(ctx context.Context) (Link, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(l.closeCtx, cancel)()

	lnk, err := l.accept(ctx)
	if err != nil && l.closeCtx.Err() != nil {
		return nil, ErrListenerClosed
	}
	return lnk, err
}

func (l *serialListener) accept(ctx context.Context) (Link, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var port *serialPort
	select {
	case port = <-l.idle:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if port == nil {
		var err error
		if port, err = openSerialPort(l.loc.Address, l.cfg); err != nil {
			l.putBack(nil, true)
			select {
			case <-time.After(serialReopenDelay):
			case <-ctx.Done():
			}
			return nil, fmt.Errorf("serial accept: %w", err)
		}
	}
	if err := port.accept(ctx); err != nil {
		l.putBack(port, ctx.Err() == nil)
		return nil, fmt.Errorf("serial accept %q: %w", l.loc.Address, err)
	}
	return newSerialLink(port, l.loc, true, func(broken bool) { l.putBack(port, broken) })
}

// putBack makes port, which may be nil, available to the next Accept.
func (l *serialListener) putBack(port *serialPort, broken bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	closed := l.closeCtx.Err() != nil
	if port != nil && (broken || closed) {
		port.close()
		port = nil
	}
	if closed {
		return
	}
	l.idle <- port // has room: only the holder puts back
}

// Close stops accepting. A link returned by Accept stays usable, and the port
// is closed with it.
func (l *serialListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cancel()
	select {
	case port := <-l.idle:
		if port != nil {
			port.close()
		}
	default:
	}
	return nil
}
