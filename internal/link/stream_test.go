package link

import (
	"bytes"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/locator"
)

// writeRecorder keeps a copy of what each Write got.
type writeRecorder struct {
	net.Conn
	writes [][]byte
}

func (c *writeRecorder) Write(p []byte) (int, error) {
	c.writes = append(c.writes, bytes.Clone(p))
	return len(p), nil
}

// A length prefix written on its own would be a packet of its own.
func TestStreamLinkWritesBatchOnce(t *testing.T) {
	var conn writeRecorder
	l := newStreamLink(&conn, locator.Locator{})
	for _, batch := range []string{"long batch", "short"} {
		if err := l.WriteBatch([]byte(batch)); err != nil {
			t.Fatal(err)
		}
	}
	want := [][]byte{[]byte("\x0a\x00long batch"), []byte("\x05\x00short")}
	if len(conn.writes) != len(want) || !bytes.Equal(conn.writes[0], want[0]) || !bytes.Equal(conn.writes[1], want[1]) {
		t.Errorf("writes = %q, want %q", conn.writes, want)
	}
}

// readCounter counts the Reads that r serves.
type readCounter struct {
	net.Conn
	r     io.Reader
	reads int
}

func (c *readCounter) Read(p []byte) (int, error) {
	c.reads++
	return c.r.Read(p)
}

// Small batches that arrive together take one read, not two for each.
func TestStreamLinkReadsBatchesTogether(t *testing.T) {
	conn := readCounter{r: strings.NewReader("\x01\x00A\x02\x00BC")}
	l := newStreamLink(&conn, locator.Locator{})
	buf := make([]byte, codec.MaxBatchSize)
	for _, want := range []string{"A", "BC"} {
		n, err := l.ReadBatch(buf)
		if err != nil {
			t.Fatal(err)
		}
		if got := string(buf[:n]); got != want {
			t.Errorf("batch = %q, want %q", got, want)
		}
	}
	if conn.reads != 1 {
		t.Errorf("%d reads for two batches, want 1", conn.reads)
	}
}
