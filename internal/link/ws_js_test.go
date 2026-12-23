//go:build js

package link

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall/js"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

// fakeWebSocket stands in for the host's WebSocket, so that the tests
// control the peer. Like a browser's, its close refuses the status codes a
// page may not send.
const fakeWebSocket = `
return class {
	constructor(url) {
		this.url = new URL(url).href; // throws on a malformed one
		this.readyState = 0;
		this.sent = [];
		this.bufferedAmount = 0;
		this.closeCalls = 0;
		globalThis.lastFakeWS = this;
	}
	send(data) { this.sent.push(data); }
	close(code) {
		if (code !== undefined && code !== 1000 && !(code >= 3000 && code <= 4999))
			throw new Error("InvalidAccessError");
		this.closeCalls++;
	}
}`

func installFakeWS(t *testing.T) {
	t.Helper()
	orig := js.Global().Get("WebSocket")
	js.Global().Set("WebSocket", js.Global().Get("Function").New(fakeWebSocket).Invoke())
	t.Cleanup(func() { js.Global().Set("WebSocket", orig) })
}

func dialFake(ctx context.Context, addr string, cfg LinkConfig) (Link, error) {
	return dialFakeScheme(ctx, locator.SchemeWS, addr, cfg)
}

func dialFakeScheme(ctx context.Context, scheme locator.Scheme, addr string, cfg LinkConfig) (Link, error) {
	return DialerFor(scheme).Dial(ctx, locator.Locator{Scheme: scheme, Address: addr}, cfg)
}

// openFake returns a connected link and the fake WebSocket under it.
func openFake(t *testing.T) (Link, js.Value) {
	t.Helper()
	installFakeWS(t)
	time.AfterFunc(0, acceptFake)
	l, err := dialFake(t.Context(), "router:7450", LinkConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l, js.Global().Get("lastFakeWS")
}

// acceptFake completes the pending dial.
func acceptFake() {
	ws := js.Global().Get("lastFakeWS")
	ws.Set("readyState", wsReadyStateOpen)
	ws.Call("onopen")
}

func deliver(ws js.Value, batch []byte) {
	arr := js.Global().Get("Uint8Array").New(len(batch))
	js.CopyBytesToJS(arr, batch)
	ws.Call("onmessage", map[string]any{"data": arr.Get("buffer")})
}

func peerClose(ws js.Value, code int) {
	ws.Call("onclose", map[string]any{"code": code, "reason": "some reason"})
}

func TestWSJSBatchIsOneBinaryMessage(t *testing.T) {
	l, ws := openFake(t)
	if got := ws.Get("url").String(); got != "ws://router:7450/" {
		t.Errorf("url = %q", got)
	}
	if got := ws.Get("binaryType").String(); got != "arraybuffer" {
		t.Errorf("binaryType = %q", got)
	}
	buf := make([]byte, 65535)
	for i, size := range []int{1, 1000, 65535} {
		batch := bytes.Repeat([]byte{byte(size)}, size)
		if err := l.WriteBatch(batch); err != nil {
			t.Fatal(err)
		}
		sent := make([]byte, size+1)
		if n := js.CopyBytesToGo(sent, ws.Get("sent").Index(i)); !bytes.Equal(sent[:n], batch) {
			t.Errorf("sent %d bytes, want the %d-byte batch", n, size)
		}
		deliver(ws, batch)
		if n, err := l.ReadBatch(buf); err != nil || !bytes.Equal(buf[:n], batch) {
			t.Errorf("ReadBatch = %d bytes, %v; want the %d-byte batch", n, err, size)
		}
	}
}

func TestWSJSDialsWSS(t *testing.T) {
	installFakeWS(t)
	time.AfterFunc(0, acceptFake)
	l, err := dialFakeScheme(t.Context(), locator.SchemeWSS, "router:8443", LinkConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if got := js.Global().Get("lastFakeWS").Get("url").String(); got != "wss://router:8443/" {
		t.Errorf("url = %q", got)
	}
	if got := l.RemoteLocator().String(); got != "wss/router:8443" {
		t.Errorf("RemoteLocator = %q", got)
	}
}

func TestWSJSRejectsBadMessages(t *testing.T) {
	l, ws := openFake(t)
	ws.Call("onmessage", map[string]any{"data": "text"})
	if _, err := l.ReadBatch(make([]byte, 16)); err == nil {
		t.Error("ReadBatch accepted a text message")
	}
	deliver(ws, make([]byte, 100))
	if _, err := l.ReadBatch(make([]byte, 50)); err == nil {
		t.Error("ReadBatch fit a 100-byte batch into 50 bytes")
	}
}

// TestWSJSPeerClose: batches that arrived before the close are read first,
// and only a clean close is io.EOF.
func TestWSJSPeerClose(t *testing.T) {
	for code, wantEOF := range map[int]bool{1000: true, 1001: true, 1005: true, 1006: false, 1011: false} {
		l, ws := openFake(t)
		deliver(ws, []byte{1})
		deliver(ws, []byte{2})
		peerClose(ws, code)
		buf := make([]byte, 16)
		for want := byte(1); want <= 2; want++ {
			if n, err := l.ReadBatch(buf); err != nil || n != 1 || buf[0] != want {
				t.Fatalf("code %d: ReadBatch = %d, %v; want batch %d", code, n, err, want)
			}
		}
		if _, err := l.ReadBatch(buf); err == nil || errors.Is(err, io.EOF) != wantEOF {
			t.Errorf("code %d: ReadBatch = %v, want EOF %v", code, err, wantEOF)
		} else if !wantEOF && !(strings.Contains(err.Error(), strconv.Itoa(code)) && strings.Contains(err.Error(), "some reason")) {
			t.Errorf("code %d: ReadBatch = %v, want the status and the reason", code, err)
		}
		if err := l.WriteBatch([]byte{1}); err == nil {
			t.Errorf("code %d: WriteBatch succeeded after the close", code)
		}
	}
}

func TestWSJSMessageWakesBlockedRead(t *testing.T) {
	l, ws := openFake(t)
	read := make(chan error, 1)
	buf := make([]byte, 16)
	go func() {
		n, err := l.ReadBatch(buf)
		if err == nil && !bytes.Equal(buf[:n], []byte{7}) {
			err = fmt.Errorf("read %x, want 07", buf[:n])
		}
		read <- err
	}()
	time.Sleep(10 * time.Millisecond) // let ReadBatch block
	deliver(ws, []byte{7})
	if err := waitErr(t, read); err != nil {
		t.Error(err)
	}
}

func TestWSJSCloseEndsReads(t *testing.T) {
	l, ws := openFake(t)
	read := make(chan error, 1)
	go func() {
		_, err := l.ReadBatch(make([]byte, 16))
		read <- err
	}()
	time.Sleep(10 * time.Millisecond) // let ReadBatch block
	for range 2 {
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if n := ws.Get("closeCalls").Int(); n != 1 {
		t.Errorf("WebSocket closed %d times, want 1", n)
	}
	if err := waitErr(t, read); !errors.Is(err, net.ErrClosed) {
		t.Errorf("ReadBatch after Close = %v, want net.ErrClosed", err)
	}
}

// TestWSJSWriteWaitsForBuffer: a browser that cannot send fast enough
// blocks WriteBatch, until its buffer drains or the link is closed.
func TestWSJSWriteWaitsForBuffer(t *testing.T) {
	l, ws := openFake(t)
	write := func() chan error {
		ws.Set("bufferedAmount", wsMaxBuffered+1)
		done := make(chan error, 1)
		go func() { done <- l.WriteBatch([]byte{1}) }()
		select {
		case err := <-done:
			t.Fatalf("WriteBatch returned %v with a full buffer", err)
		case <-time.After(10 * wsDrainPoll):
		}
		return done
	}

	done := write()
	ws.Set("bufferedAmount", 0)
	if err := waitErr(t, done); err != nil {
		t.Errorf("WriteBatch after the buffer drained: %v", err)
	}
	done = write()
	_ = l.Close()
	if err := waitErr(t, done); !errors.Is(err, net.ErrClosed) {
		t.Errorf("WriteBatch after Close = %v, want net.ErrClosed", err)
	}
	if n := ws.Get("sent").Length(); n != 1 {
		t.Errorf("sent %d messages, want 1", n)
	}
}

// TestWSJSWriteWhileClosing: send drops data without an error once the
// peer has begun to close, before the close event arrives.
func TestWSJSWriteWhileClosing(t *testing.T) {
	l, ws := openFake(t)
	ws.Set("readyState", 2)
	if err := l.WriteBatch([]byte{1}); err == nil {
		t.Error("WriteBatch succeeded on a closing WebSocket")
	}
}

// TestWSJSHandshakeHasItsOwnBudget: NewHandshakeContext replaces the dial
// context, whether its deadline is later or earlier.
func TestWSJSHandshakeHasItsOwnBudget(t *testing.T) {
	installFakeWS(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	time.AfterFunc(50*time.Millisecond, acceptFake)
	l, err := dialFake(ctx, "slow:1", LinkConfig{NewHandshakeContext: handshakeBudget(2 * time.Second)})
	if err != nil {
		t.Fatalf("Dial with a 2s handshake budget: %v", err)
	}
	_ = l.Close()

	ctx, cancel = context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := dialFake(ctx, "silent:1", LinkConfig{NewHandshakeContext: handshakeBudget(10 * time.Millisecond)}); err == nil || ctx.Err() != nil {
		t.Errorf("Dial with a 10ms handshake budget = %v, dial context: %v", err, ctx.Err())
	}
}

func TestWSJSDialFailures(t *testing.T) {
	installFakeWS(t)
	// locator.Parse lets this through. Unescaped, it would be a valid URL
	// for port 80 of router.
	badCtx, cancelBad := context.WithTimeout(t.Context(), time.Second)
	defer cancelBad()
	if _, err := dialFake(badCtx, "router/path:7450", LinkConfig{}); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Dial of a malformed address = %v, want it refused at once", err)
	}

	time.AfterFunc(0, func() { peerClose(js.Global().Get("lastFakeWS"), 1006) })
	if _, err := dialFake(t.Context(), "refused:1", LinkConfig{}); err == nil {
		t.Error("Dial succeeded although the connection failed")
	}

	// A dial that times out must not leave the socket to open later.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := dialFake(ctx, "silent:1", LinkConfig{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Dial past its deadline = %v", err)
	}
	if n := js.Global().Get("lastFakeWS").Get("closeCalls").Int(); n != 1 {
		t.Errorf("WebSocket closed %d times after the timeout, want 1", n)
	}
}

func waitErr(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("still blocked after 2s")
		return nil
	}
}
