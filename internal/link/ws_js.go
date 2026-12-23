//go:build js

package link

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"syscall/js"
	"time"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

// This file drives the WebSocket API of the JavaScript host directly
// rather than through coder/websocket. The js build of that package closes
// with status codes browsers refuse (they take only 1000 and 3000-4999),
// which leaves the socket open, and it does not report why a peer closed.

func init() {
	RegisterDialer(wsDialer{})
	RegisterListenerFactory(wsListenerFactory{})
}

const (
	// wsMaxBuffered is how many unsent bytes the browser may hold before
	// WriteBatch waits. send never blocks, so without a limit congestion
	// would grow the page's memory instead of reaching the session.
	wsMaxBuffered = 1 << 20
	// wsDrainPoll is how often a waiting WriteBatch looks again: the API
	// has no event for a drained buffer.
	wsDrainPoll = 5 * time.Millisecond

	wsReadyStateOpen = 1

	wsStatusNormal    = 1000
	wsStatusGoingAway = 1001
	wsStatusNone      = 1005 // the close frame had no status
)

type wsDialer struct{}

func (wsDialer) Scheme() locator.Scheme { return locator.SchemeWS }

// Dial opens a WebSocket. The API reports the TCP connect and the upgrade
// as one step, so cfg.HandshakeTimeout, when set, bounds both.
func (wsDialer) Dial(ctx context.Context, loc locator.Locator, cfg LinkConfig) (Link, error) {
	ctx, cancel := handshakeContext(ctx, cfg.HandshakeTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("ws dial %q: %w", loc.Address, err)
	}
	l, err := newWSLink(loc)
	if err != nil {
		return nil, fmt.Errorf("ws dial %q: %w", loc.Address, err)
	}
	select {
	case <-l.opened:
		return l, nil
	case <-l.done:
		// Browsers hide the cause from the page and log it to the console.
		return nil, fmt.Errorf("ws dial %q: connection failed: %w", loc.Address, l.endErr())
	case <-ctx.Done():
		_ = l.Close()
		return nil, fmt.Errorf("ws dial %q: %w", loc.Address, ctx.Err())
	}
}

// wsLink is a Link over one WebSocket of the JavaScript host. As in the
// native build, each batch is one binary message without a length prefix.
type wsLink struct {
	ws     js.Value
	loc    locator.Locator
	funcs  map[string]js.Func // event handlers by property name
	opened chan struct{}      // closed by the open event
	done   chan struct{}      // closed once the link has ended
	wake   chan struct{}      // tells ReadBatch that inbox has grown

	mu    sync.Mutex
	inbox []js.Value // data of the messages not read yet; unbounded, as the API cannot pause receiving
	err   error      // why the link ended; set before done is closed
}

func newWSLink(loc locator.Locator) (l *wsLink, err error) {
	defer catchJS(&err)
	ctor := js.Global().Get("WebSocket")
	if ctor.IsUndefined() {
		return nil, errors.New("this JavaScript host has no WebSocket")
	}
	// Throws on a malformed address, and for ws from an https page.
	ws := ctor.New(wsURL(loc.Address))
	ws.Set("binaryType", "arraybuffer")
	l = &wsLink{
		ws:     ws,
		loc:    loc,
		opened: make(chan struct{}),
		done:   make(chan struct{}),
		wake:   make(chan struct{}, 1),
	}
	l.funcs = map[string]js.Func{
		"onopen": js.FuncOf(func(js.Value, []js.Value) any {
			close(l.opened)
			return nil
		}),
		"onmessage": js.FuncOf(func(_ js.Value, args []js.Value) any {
			l.receive(args[0].Get("data"))
			return nil
		}),
		// An error event says nothing and is always followed by close.
		"onclose": js.FuncOf(func(_ js.Value, args []js.Value) any {
			l.end(closeEventErr(args[0]))
			return nil
		}),
	}
	for name, f := range l.funcs {
		ws.Set(name, f)
	}
	return l, nil
}

// closeEventErr reports a peer's clean close as io.EOF, and one with an
// error status or without a close frame as an error.
func closeEventErr(ev js.Value) error {
	code := ev.Get("code").Int()
	switch code {
	case wsStatusNormal, wsStatusGoingAway, wsStatusNone:
		return io.EOF
	}
	return fmt.Errorf("closed with status %d, reason %q", code, ev.Get("reason").String())
}

func (l *wsLink) receive(data js.Value) {
	l.mu.Lock()
	l.inbox = append(l.inbox, data)
	l.mu.Unlock()
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// end records why the link ended and detaches it from the WebSocket. Only
// the first call has an effect; it reports whether this was the one.
func (l *wsLink) end(err error) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return false
	}
	l.err = err
	close(l.done)
	for name, f := range l.funcs {
		l.ws.Set(name, js.Null())
		f.Release()
	}
	return true
}

func (l *wsLink) endErr() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

func (l *wsLink) ReadBatch(buf []byte) (int, error) {
	for {
		data, ok, err := l.next()
		if err != nil {
			if err == io.EOF { //nolint:errorlint // set bare by closeEventErr
				return 0, io.EOF
			}
			return 0, fmt.Errorf("ws read: %w", err)
		}
		if ok {
			return copyBatch(buf, data)
		}
		select {
		case <-l.wake:
		case <-l.done:
		}
	}
}

// next takes the oldest message. Messages that arrived before the peer
// closed are still handed out; Close drops them.
func (l *wsLink) next() (data js.Value, ok bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.inbox) == 0 {
		return js.Value{}, false, l.err
	}
	data = l.inbox[0]
	l.inbox[0] = js.Value{} // let the JavaScript side free it
	l.inbox = l.inbox[1:]
	return data, true, nil
}

func copyBatch(buf []byte, data js.Value) (int, error) {
	if data.Type() != js.TypeObject {
		return 0, errors.New("ws: received a text message, want binary")
	}
	src := js.Global().Get("Uint8Array").New(data)
	if n := src.Length(); n > len(buf) {
		return 0, fmt.Errorf("ws: %d-byte batch larger than the %d-byte buffer", n, len(buf))
	}
	return js.CopyBytesToGo(buf, src), nil
}

func (l *wsLink) WriteBatch(batch []byte) (err error) {
	defer catchJS(&err)
	for {
		if err := l.endErr(); err != nil {
			return fmt.Errorf("ws write: %w", err)
		}
		// Between the peer's close frame and the close event, send drops
		// the data without an error.
		if l.ws.Get("readyState").Int() != wsReadyStateOpen {
			return errors.New("ws write: the WebSocket is closing")
		}
		if l.ws.Get("bufferedAmount").Int() <= wsMaxBuffered {
			break
		}
		select {
		case <-l.done:
		case <-time.After(wsDrainPoll):
		}
	}
	msg := js.Global().Get("Uint8Array").New(len(batch))
	js.CopyBytesToJS(msg, batch)
	l.ws.Call("send", msg)
	return nil
}

// Close starts closing the WebSocket and returns without waiting for the
// peer. The browser still sends what WriteBatch has handed to it first.
func (l *wsLink) Close() (err error) {
	defer catchJS(&err)
	open := l.end(net.ErrClosed)
	l.mu.Lock()
	l.inbox = nil
	l.mu.Unlock()
	if open {
		l.ws.Call("close")
	}
	return nil
}

func (l *wsLink) RemoteLocator() locator.Locator { return l.loc }

// LocalAddress is empty: the API does not reveal it.
func (l *wsLink) LocalAddress() string { return "" }

// catchJS turns an exception thrown by a JavaScript call, which syscall/js
// raises as a panic, into an error.
func catchJS(err *error) {
	switch r := recover().(type) {
	case nil:
	case js.Error:
		*err = r
	default:
		panic(r)
	}
}

// wsListenerFactory fails every Listen: a page cannot accept connections.
type wsListenerFactory struct{}

func (wsListenerFactory) Scheme() locator.Scheme { return locator.SchemeWS }

func (wsListenerFactory) Listen(context.Context, locator.Locator, LinkConfig) (Listener, error) {
	return nil, errors.New("ws: listening is not possible under js/wasm")
}
