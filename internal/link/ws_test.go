//go:build !js

package link

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

func listenWS(t *testing.T) Listener {
	t.Helper()
	return mustListen(t, locator.SchemeWS, "127.0.0.1:0")
}

// connectRaw connects a plain WebSocket client to a new listener and
// returns it with the accepted link, both closed when the test ends.
func connectRaw(ctx context.Context, t *testing.T) (raw *websocket.Conn, accepted Link) {
	t.Helper()
	ln := listenWS(t)
	wait := acceptOne(ctx, t, ln)
	raw, _, err := websocket.Dial(ctx, "ws://"+ln.Addr().Address+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.CloseNow() })
	return raw, wait()
}

func TestWSRoundTrip(t *testing.T) {
	ln := listenWS(t)
	dialed, accepted := connect(t, ln)

	for _, size := range []int{1, 1000, 65535} {
		batch := bytes.Repeat([]byte{byte(size)}, size)
		sendBatch(t, dialed, accepted, batch)
		sendBatch(t, accepted, dialed, batch)
	}
	if dialed.LocalAddress() == "" || accepted.LocalAddress() == "" {
		t.Errorf("LocalAddress = %q / %q, want both set", dialed.LocalAddress(), accepted.LocalAddress())
	}
	if got := accepted.RemoteLocator(); got.Scheme != locator.SchemeWS || got.Address != dialed.LocalAddress() {
		t.Errorf("accepted RemoteLocator = %v, want ws/%s", got, dialed.LocalAddress())
	}
}

// TestWSBatchIsOneBinaryMessage pins the framing zenoh-link-ws expects:
// each batch is exactly one binary message, without a length prefix.
func TestWSBatchIsOneBinaryMessage(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	raw, link := connectRaw(ctx, t)

	for _, batch := range [][]byte{{0x01, 0x02, 0x03}, {0x04}} {
		if err := link.WriteBatch(batch); err != nil {
			t.Fatal(err)
		}
		typ, msg, err := raw.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if typ != websocket.MessageBinary || !bytes.Equal(msg, batch) {
			t.Errorf("message = %v %x, want binary %x", typ, msg, batch)
		}
	}
	if err := raw.Write(ctx, websocket.MessageText, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if _, err := link.ReadBatch(make([]byte, 16)); err == nil {
		t.Error("ReadBatch accepted a text message")
	}
}

func TestWSCloseEndsReads(t *testing.T) {
	ln := listenWS(t)
	dialed, accepted := connect(t, ln)

	if err := dialed.Close(); err != nil {
		t.Fatal(err)
	}
	peer := make(chan error, 1)
	go func() {
		_, err := accepted.ReadBatch(make([]byte, 16))
		peer <- err
	}()
	select {
	case err := <-peer:
		if !errors.Is(err, io.EOF) {
			t.Errorf("peer ReadBatch after close = %v, want io.EOF", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("peer ReadBatch still blocked after Close")
	}
	if _, err := dialed.ReadBatch(make([]byte, 16)); !errors.Is(err, net.ErrClosed) {
		t.Errorf("own ReadBatch after Close = %v, want net.ErrClosed", err)
	}
}

func TestWSRejectsBatchLargerThanBuffer(t *testing.T) {
	ln := listenWS(t)
	dialed, accepted := connect(t, ln)
	if err := dialed.WriteBatch(make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	if _, err := accepted.ReadBatch(make([]byte, 50)); err == nil {
		t.Error("ReadBatch fit a 100-byte batch into 50 bytes")
	}
}

// TestWSIPv6 checks the dial URL keeps the brackets of an IPv6 address.
func TestWSIPv6(t *testing.T) {
	ln, err := listen(t, locator.SchemeWS, "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	dialed, accepted := connect(t, ln)
	sendBatch(t, dialed, accepted, []byte{0x07})
}

// TestWSTruncatedMessageIsAnError: a connection lost in the middle of a
// message must fail the read, not hand the session a cut-short batch.
func TestWSTruncatedMessageIsAnError(t *testing.T) {
	addr := rawServer(t, func(c net.Conn, req *http.Request) {
		writeUpgrade(c, req)
		// A final binary frame that announces 100 bytes and carries 40.
		_, _ = c.Write(append([]byte{0x82, 100}, make([]byte, 40)...))
	})
	link, err := dialWS(addr, LinkConfig{}, 3*time.Second)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer link.Close()
	if n, err := link.ReadBatch(make([]byte, 200)); err == nil || errors.Is(err, io.EOF) {
		t.Errorf("ReadBatch of a truncated message = %d, %v; want a read error", n, err)
	}
}

// TestWSErrorCloseIsNotEOF: a close frame with an error status must reach
// the session as an error, while a normal close is a clean io.EOF.
func TestWSErrorCloseIsNotEOF(t *testing.T) {
	for _, tc := range []struct {
		status  websocket.StatusCode
		wantEOF bool
	}{
		{websocket.StatusNormalClosure, true},
		{websocket.StatusInternalError, false},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		raw, link := connectRaw(ctx, t)
		// Close waits for the reply, which ReadBatch sends.
		go func() { _ = raw.Close(tc.status, "") }()
		_, err := link.ReadBatch(make([]byte, 16))
		if gotEOF := errors.Is(err, io.EOF); gotEOF != tc.wantEOF || err == nil {
			t.Errorf("status %d: ReadBatch = %v, want EOF %v", tc.status, err, tc.wantEOF)
		}
		cancel()
	}
}

// TestWSHandshakeHasItsOwnBudget: a dial window shorter than a slow
// upgrade must not fail the dial when NewHandshakeContext allows for it.
func TestWSHandshakeHasItsOwnBudget(t *testing.T) {
	addr := rawServer(t, func(c net.Conn, req *http.Request) {
		time.Sleep(300 * time.Millisecond)
		writeUpgrade(c, req)
		_, _ = io.Copy(io.Discard, c)
	})
	link, err := dialWS(addr, LinkConfig{NewHandshakeContext: handshakeBudget(3 * time.Second)}, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("Dial with a 3s handshake budget: %v", err)
	}
	_ = link.Close()
}

func TestWSDoesNotFollowRedirects(t *testing.T) {
	var requests atomic.Int32
	addr := rawServer(t, func(c net.Conn, req *http.Request) {
		for {
			requests.Add(1)
			_, _ = io.WriteString(c, "HTTP/1.1 302 Found\r\nLocation: /\r\nContent-Length: 0\r\n\r\n")
			if _, err := http.ReadRequest(bufio.NewReader(c)); err != nil {
				return
			}
		}
	})
	if _, err := dialWS(addr, LinkConfig{}, 2*time.Second); err == nil {
		t.Fatal("Dial succeeded against a redirect")
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("server saw %d requests, want 1", n)
	}
}

// TestWSFailedUpgradeReleasesConnection: a refused upgrade on a kept-alive
// HTTP connection must not leave that connection open.
func TestWSFailedUpgradeReleasesConnection(t *testing.T) {
	closed := make(chan struct{})
	addr := rawServer(t, func(c net.Conn, _ *http.Request) {
		_, _ = io.WriteString(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")
		_, _ = io.Copy(io.Discard, c)
		close(closed)
	})
	if _, err := dialWS(addr, LinkConfig{}, 2*time.Second); err == nil {
		t.Fatal("Dial succeeded against a 404")
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("connection still open after the failed dial")
	}
}

func TestWSURLKeepsIPv6Zone(t *testing.T) {
	const addr = "[fe80::1%eth0]:7450"
	got := wsURL(locator.Locator{Scheme: locator.SchemeWS, Address: addr})
	u, err := url.Parse(got)
	if err != nil || u.Host != addr {
		t.Errorf("wsURL(%q) = %q, parses to host %q (%v)", addr, got, u.Host, err)
	}
}

func dialWS(addr string, cfg LinkConfig, timeout time.Duration) (Link, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	loc := locator.Locator{Scheme: locator.SchemeWS, Address: addr}
	return DialerFor(locator.SchemeWS).Dial(ctx, loc, cfg)
}

// rawServer accepts one TCP connection, reads its first HTTP request and
// hands both to serve, for answers a real WebSocket server would not give.
func rawServer(t *testing.T, serve func(net.Conn, *http.Request)) string {
	t.Helper()
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var conn atomic.Pointer[net.Conn]
	t.Cleanup(func() {
		_ = tcp.Close()
		if c := conn.Load(); c != nil {
			_ = (*c).Close() // ends a serve still reading
		}
		<-done
	})
	go func() {
		defer close(done)
		c, err := tcp.Accept()
		if err != nil {
			return
		}
		conn.Store(&c)
		defer c.Close()
		req, err := http.ReadRequest(bufio.NewReader(c))
		if err != nil {
			return
		}
		serve(c, req)
	}()
	return tcp.Addr().String()
}

func writeUpgrade(c net.Conn, req *http.Request) {
	h := sha1.Sum([]byte(req.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\n"+
		"Upgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Accept: "+base64.StdEncoding.EncodeToString(h[:])+"\r\n\r\n")
}
