package link

import (
	"bufio"
	"context"
	"errors"
	"net"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/locator"
)

// streamLink frames batches over a stream connection (TCP, TLS, Unix
// socket) with zenoh's u16 length prefix.
type streamLink struct {
	conn net.Conn
	loc  locator.Locator
	r    *bufio.Reader // only the reader uses it
	wbuf []byte        // only the writer uses it
}

// readBufferSize lets one read fetch the length prefix along with a small
// batch, or several. The rest of a batch that is larger goes directly into
// the caller's buffer.
const readBufferSize = 16 << 10

func newStreamLink(conn net.Conn, loc locator.Locator) *streamLink {
	return &streamLink{conn: conn, loc: loc, r: bufio.NewReaderSize(conn, readBufferSize)}
}

func (l *streamLink) ReadBatch(buf []byte) (int, error) {
	return codec.ReadStreamBatch(l.r, buf)
}

func (l *streamLink) WriteBatch(batch []byte) error {
	framed, err := codec.AppendStreamBatch(l.wbuf[:0], batch)
	if err != nil {
		return err
	}
	l.wbuf = framed
	_, err = l.conn.Write(framed)
	return err
}

func (l *streamLink) Close() error { return l.conn.Close() }

func (l *streamLink) RemoteLocator() locator.Locator { return l.loc }

func (l *streamLink) LocalAddress() string {
	if a := l.conn.LocalAddr(); a != nil {
		return a.String()
	}
	return ""
}

// deadlineListener is a net.Listener whose Accept can be interrupted with
// SetDeadline, as *net.TCPListener and *net.UnixListener can.
type deadlineListener interface {
	net.Listener
	SetDeadline(t time.Time) error
}

// streamListener implements Listener over a stream socket. ctx-aware
// Accept is built on SetDeadline rather than closing the listener so a
// single Listener can serve multiple Accept calls with different contexts
// — only Close() is allowed to permanently stop the listener.
type streamListener struct {
	ln  deadlineListener
	loc locator.Locator
	// remote names the peer of an accepted connection.
	remote func(net.Conn) locator.Locator
}

func (l *streamListener) Scheme() locator.Scheme { return l.loc.Scheme }

func (l *streamListener) Addr() locator.Locator { return l.loc }

func (l *streamListener) Accept(ctx context.Context) (Link, error) {
	c, err := l.acceptConn(ctx)
	if err != nil {
		return nil, err
	}
	return newStreamLink(c, l.remote(c)), nil
}

// acceptConn waits for one inbound connection, with Nagle disabled if it
// is TCP.
func (l *streamListener) acceptConn(ctx context.Context) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Clear any prior deadline left over from a previous ctx-cancelled
	// Accept so this call blocks indefinitely until either the deadline
	// helper below pokes it or a real connection arrives.
	_ = l.ln.SetDeadline(time.Time{})

	// Wake the blocked Accept on cancel by setting an immediately-elapsed
	// deadline. The listener stays open for subsequent calls.
	woken := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = l.ln.SetDeadline(time.Now())
		close(woken)
	})
	defer func() {
		// If the wake-up already started, let it finish; otherwise its
		// deadline could land after the next Accept cleared it.
		if !stop() {
			<-woken
		}
	}()

	c, err := l.ln.Accept()
	if err != nil {
		if errors.Is(err, net.ErrClosed) {
			return nil, ErrListenerClosed
		}
		// Translate the SetDeadline-induced timeout back to ctx.Err()
		// so callers see the original cancel cause, not a timeout error.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	setNoDelay(c)
	return c, nil
}

func (l *streamListener) Close() error {
	if err := l.ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}
