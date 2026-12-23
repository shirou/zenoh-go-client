package link

import (
	"context"
	"fmt"
	"net"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

func init() {
	RegisterDialer(tcpDialer{})
	RegisterListenerFactory(tcpListenerFactory{})
}

type tcpDialer struct{}

func (tcpDialer) Scheme() locator.Scheme { return locator.SchemeTCP }

func (tcpDialer) Dial(ctx context.Context, loc locator.Locator, _ LinkConfig) (Link, error) {
	conn, err := dialTCPConn(ctx, loc.Address)
	if err != nil {
		return nil, fmt.Errorf("tcp dial %q: %w", loc.Address, err)
	}
	return &streamLink{conn: conn, loc: loc}, nil
}

func dialTCPConn(ctx context.Context, addr string) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	setNoDelay(conn)
	return conn, nil
}

// setNoDelay disables Nagle on a TCP connection. Zenoh batches on its
// own, so Nagle only adds latency to the batches it has already sized.
func setNoDelay(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
}

type tcpListenerFactory struct{}

func (tcpListenerFactory) Scheme() locator.Scheme { return locator.SchemeTCP }

func (tcpListenerFactory) Listen(ctx context.Context, loc locator.Locator, _ LinkConfig) (Listener, error) {
	ln, err := listenTCP(ctx, loc)
	if err != nil {
		// Return a bare nil: a nil *streamListener in the interface would
		// compare non-nil to callers.
		return nil, err
	}
	return ln, nil
}

// listenTCP binds loc.Address and returns a listener whose Addr carries
// loc's scheme with the actually-bound address. Accepted links report the
// peer's address under loc's scheme.
func listenTCP(ctx context.Context, loc locator.Locator) (*streamListener, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", loc.Address)
	if err != nil {
		return nil, fmt.Errorf("%s listen %q: %w", loc.Scheme, loc.Address, err)
	}
	tcpLn, ok := ln.(*net.TCPListener)
	if !ok {
		_ = ln.Close()
		return nil, fmt.Errorf("%s listen %q: returned %T, not *net.TCPListener", loc.Scheme, loc.Address, ln)
	}
	bound := loc
	bound.Address = tcpLn.Addr().String()
	return &streamListener{ln: tcpLn, loc: bound, remote: func(c net.Conn) locator.Locator {
		return locator.Locator{Scheme: loc.Scheme, Address: c.RemoteAddr().String()}
	}}, nil
}
