//go:build !js

package link

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/locator"
)

func (wsDialer) Dial(ctx context.Context, loc locator.Locator, cfg LinkConfig) (Link, error) {
	// A Transport per dial, so the TCP connection the handshake runs on
	// can be kept for LocalAddress. No proxy: zenoh-link-ws does not use
	// one either. The TCP connect is bounded by ctx, and the TLS handshake
	// and the upgrade together by one handshake context.
	hctx, cancel := cfg.handshakeContext(ctx)
	defer cancel()
	var nc net.Conn
	tr := &http.Transport{
		DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			c, err := d.DialContext(ctx, network, addr)
			if err == nil {
				setNoDelay(c)
				nc = c
			}
			return c, err
		},
		// Used for wss, to connect as the tls scheme does and to keep the
		// certificates for the expiry timer.
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			tlsCfg := cfg
			tlsCfg.NewHandshakeContext = func() (context.Context, context.CancelFunc) {
				return hctx, func() {}
			}
			c, err := dialTLSConn(ctx, loc.Address, tlsCfg)
			if err != nil {
				return nil, err
			}
			nc = c
			return c, nil
		},
	}
	// An upgrade that fails can leave its connection idle in the pool.
	defer tr.CloseIdleConnections()
	conn, _, err := websocket.Dial(hctx, wsURL(loc), &websocket.DialOptions{
		HTTPClient: &http.Client{
			Transport: tr,
			// A redirect would take the link somewhere other than the
			// locator, and nothing else would bound the hops.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("%s dial %q: %w", loc.Scheme, loc.Address, err)
	}
	var local net.Addr
	if nc != nil {
		local = nc.LocalAddr()
	}
	l := newWSLink(conn, loc, local)
	if tc, ok := nc.(*tls.Conn); ok && cfg.TLS != nil && cfg.TLS.closeOnExpiration {
		l.expiry.arm(tc.ConnectionState(), func() { _ = l.Close() })
	}
	return l, nil
}

// wsLink is a Link over one WebSocket connection. It carries one batch per
// binary WebSocket message, with no length prefix, as zenoh-link-ws does.
type wsLink struct {
	conn   *websocket.Conn
	loc    locator.Locator
	local  net.Addr
	closed atomic.Bool
	expiry expiryTimer // armed only for wss
}

func newWSLink(conn *websocket.Conn, loc locator.Locator, local net.Addr) *wsLink {
	// The default limit is 32 KiB; a batch can be as large as a u16.
	conn.SetReadLimit(codec.MaxBatchSize)
	return &wsLink{conn: conn, loc: loc, local: local}
}

func (l *wsLink) ReadBatch(buf []byte) (int, error) {
	typ, r, err := l.conn.Reader(context.Background())
	if err != nil {
		return 0, l.readErr(err)
	}
	if typ != websocket.MessageBinary {
		return 0, fmt.Errorf("ws: received a %v message, want binary", typ)
	}
	n, err := io.ReadFull(r, buf)
	// Compare with ==, not errors.Is: the reader ends a whole message with a
	// bare io.EOF, which ReadFull passes on as is or as a bare
	// io.ErrUnexpectedEOF. A connection lost mid-message comes back wrapped
	// (and wrapping io.ErrUnexpectedEOF), and must not pass for a short batch.
	switch {
	case err == io.ErrUnexpectedEOF, err == io.EOF: //nolint:errorlint // see above
		return n, nil // the message was shorter than buf
	case err != nil:
		return 0, l.readErr(err)
	}
	// buf is full: the message must end here.
	var one [1]byte
	m, err := r.Read(one[:])
	switch {
	case m > 0:
		return 0, fmt.Errorf("ws: batch larger than the %d-byte buffer", len(buf))
	case err != nil && err != io.EOF: //nolint:errorlint // as for ReadFull above
		return 0, l.readErr(err)
	}
	return n, nil
}

// readErr reports a peer's clean close as io.EOF and our own Close as
// net.ErrClosed, as the stream links do. A close frame with an error
// status (1009 message too big, 1011 internal error, ...) stays an error.
func (l *wsLink) readErr(err error) error {
	if l.closed.Load() {
		return fmt.Errorf("ws read: %w", net.ErrClosed)
	}
	switch websocket.CloseStatus(err) {
	case websocket.StatusNormalClosure, websocket.StatusGoingAway,
		websocket.StatusNoStatusRcvd: // zenoh-link-ws closes without a status
		return io.EOF
	case -1:
		if errors.Is(err, io.EOF) {
			return io.EOF
		}
	}
	return fmt.Errorf("ws read: %w", err)
}

func (l *wsLink) WriteBatch(batch []byte) error {
	if err := l.conn.Write(context.Background(), websocket.MessageBinary, batch); err != nil {
		if l.closed.Load() {
			return fmt.Errorf("ws write: %w", net.ErrClosed)
		}
		return fmt.Errorf("ws write: %w", err)
	}
	return nil
}

// Close drops the connection without waiting for the peer to answer a
// close frame: zenoh has already sent its own CLOSE when it wants one,
// and a peer that is gone would hold Close for seconds.
func (l *wsLink) Close() error {
	if l.closed.Swap(true) {
		return nil
	}
	l.expiry.stop()
	return l.conn.CloseNow()
}

func (l *wsLink) RemoteLocator() locator.Locator { return l.loc }

func (l *wsLink) LocalAddress() string {
	if l.local == nil {
		return ""
	}
	return l.local.String()
}

type wsListenerFactory struct{}

func (wsListenerFactory) Scheme() locator.Scheme { return locator.SchemeWS }

func (wsListenerFactory) Listen(ctx context.Context, loc locator.Locator, _ LinkConfig) (Listener, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", loc.Address)
	if err != nil {
		return nil, fmt.Errorf("%s listen %q: %w", loc.Scheme, loc.Address, err)
	}
	bound := loc
	bound.Address = ln.Addr().String()
	l := &wsListener{
		loc:   bound,
		links: make(chan *wsLink),
		done:  make(chan struct{}),
	}
	l.srv = &http.Server{
		Handler: http.HandlerFunc(l.upgrade),
		// Bounds a connection that never finishes an upgrade request,
		// including one kept alive after a plain HTTP request. The
		// upgrade clears the deadline, so zenoh links are not cut.
		ReadTimeout: 10 * time.Second,
	}
	go func() { _ = l.srv.Serve(ln) }()
	return l, nil
}

// wsListener serves WebSocket upgrades on any path, as zenoh-link-ws
// does, and hands each connection to Accept.
type wsListener struct {
	loc       locator.Locator
	srv       *http.Server
	links     chan *wsLink
	done      chan struct{}
	closeOnce sync.Once
}

func (l *wsListener) upgrade(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// zenoh clients are not browsers and send no Origin; a browser
		// page that does is let in as zenoh-link-ws lets it in.
		InsecureSkipVerify: true,
	})
	if err != nil {
		return // Accept has answered the request with the error
	}
	var local net.Addr
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		local = a
	}
	link := newWSLink(conn, locator.Locator{Scheme: l.loc.Scheme, Address: r.RemoteAddr}, local)
	select {
	case l.links <- link:
	case <-l.done:
		_ = link.Close()
	}
}

func (l *wsListener) Scheme() locator.Scheme { return l.loc.Scheme }

func (l *wsListener) Addr() locator.Locator { return l.loc }

func (l *wsListener) Accept(ctx context.Context) (Link, error) {
	select {
	case link := <-l.links:
		return link, nil
	case <-l.done:
		return nil, ErrListenerClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close stops serving upgrades. Links already accepted stay open.
func (l *wsListener) Close() error {
	l.closeOnce.Do(func() {
		close(l.done)
		_ = l.srv.Close()
	})
	return nil
}
