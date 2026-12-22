package testutil

import (
	"errors"
	"io"
	"net"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/locator"
)

// PipeLink is a link.Link over one end of a net.Pipe, using the same
// stream framing as the real TCP link, for tests that don't need a real
// network.
type PipeLink struct {
	conn net.Conn
}

// NewPipeLinks returns two connected links. The test closes them when it
// ends, if it has not done so itself.
func NewPipeLinks(t testing.TB) (a, b *PipeLink) {
	t.Helper()
	connA, connB := net.Pipe()
	a, b = &PipeLink{conn: connA}, &PipeLink{conn: connB}
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})
	return a, b
}

func (l *PipeLink) ReadBatch(buf []byte) (int, error) {
	n, err := codec.ReadStreamBatch(l.conn, buf)
	// Reading a locally closed net.Pipe returns io.ErrClosedPipe;
	// translate it to io.EOF so callers see one kind of clean close.
	if errors.Is(err, io.ErrClosedPipe) {
		return 0, io.EOF
	}
	return n, err
}

func (l *PipeLink) WriteBatch(batch []byte) error {
	return codec.EncodeStreamBatch(l.conn, batch)
}

func (l *PipeLink) Close() error { return l.conn.Close() }

func (l *PipeLink) RemoteLocator() locator.Locator {
	return locator.Locator{Scheme: locator.SchemeTCP, Address: "127.0.0.1:0"}
}

func (l *PipeLink) LocalAddress() string { return "pipe" }
