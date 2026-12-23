package link

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/locator"
)

func init() {
	RegisterDialer(udpDialer{})
	RegisterListenerFactory(udpListenerFactory{})
}

const (
	// udpReadBuffer is the socket receive buffer asked for. The usual
	// default holds only a few datagrams of the largest size. The OS may
	// grant less.
	udpReadBuffer = 4 << 20
	// udpInboxSize is how many datagrams wait for the reader of an accepted
	// link before further ones are dropped.
	udpInboxSize = 128
	// udpAcceptBacklog is how many new remote addresses wait for Accept
	// before the datagrams of further ones are dropped.
	udpAcceptBacklog = 128
)

// udpMTU returns the largest datagram zenoh-rust sends on this OS. The
// largest UDP payload is 65535 less the UDP and IPv6 headers, but some
// systems refuse to send that much by default.
func udpMTU() int {
	switch runtime.GOOS {
	case "linux", "android", "windows":
		return 65535 - 8 - 40
	case "darwin", "ios":
		return 9216
	default:
		return 8192
	}
}

// rejectReliableUDP fails for a udp/ locator with rel=1, which zenoh-rust
// serves with QUIC rather than plain datagrams.
func rejectReliableUDP(loc locator.Locator) error {
	if loc.Metadata["rel"] == "1" {
		return errors.New("reliable UDP (rel=1) is not supported")
	}
	return nil
}

type udpDialer struct{}

func (udpDialer) Scheme() locator.Scheme { return locator.SchemeUDP }

// Dial succeeds without hearing from the peer: UDP has no handshake.
func (udpDialer) Dial(ctx context.Context, loc locator.Locator, _ LinkConfig) (Link, error) {
	if err := rejectReliableUDP(loc); err != nil {
		return nil, fmt.Errorf("udp dial %q: %w", loc.Address, err)
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "udp", loc.Address)
	if err != nil {
		return nil, fmt.Errorf("udp dial %q: %w", loc.Address, err)
	}
	conn, ok := c.(*net.UDPConn)
	if !ok {
		_ = c.Close()
		return nil, fmt.Errorf("udp dial %q: returned %T, not *net.UDPConn", loc.Address, c)
	}
	if remote, ok := conn.RemoteAddr().(*net.UDPAddr); ok && remote.IP.IsMulticast() {
		_ = conn.Close()
		return nil, fmt.Errorf("udp dial %q: a multicast group has no unicast link", loc.Address)
	}
	_ = conn.SetReadBuffer(udpReadBuffer)
	return &udpLink{conn: conn, loc: loc}, nil
}

// udpLink is a dialed UDP link: a socket that only exchanges datagrams with
// one remote address. A datagram is one batch, without a length prefix.
type udpLink struct {
	conn *net.UDPConn
	loc  locator.Locator
}

func (l *udpLink) ReadBatch(buf []byte) (int, error) {
	for { // until a datagram that is not empty
		n, err := l.conn.Read(buf)
		if err != nil || n > 0 {
			return n, err
		}
	}
}

func (l *udpLink) WriteBatch(batch []byte) error {
	_, err := l.conn.Write(batch)
	return err
}

func (l *udpLink) Close() error                   { return l.conn.Close() }
func (l *udpLink) RemoteLocator() locator.Locator { return l.loc }
func (l *udpLink) LocalAddress() string           { return l.conn.LocalAddr().String() }
func (l *udpLink) DatagramMTU() int               { return udpMTU() }

type udpListenerFactory struct{}

func (udpListenerFactory) Scheme() locator.Scheme { return locator.SchemeUDP }

func (udpListenerFactory) Listen(ctx context.Context, loc locator.Locator, _ LinkConfig) (Listener, error) {
	if err := rejectReliableUDP(loc); err != nil {
		return nil, fmt.Errorf("udp listen %q: %w", loc.Address, err)
	}
	if loc.IsMulticast() {
		return nil, fmt.Errorf("udp listen %q: a multicast group belongs in the connect endpoints", loc.Address)
	}
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(ctx, "udp", loc.Address)
	if err != nil {
		return nil, fmt.Errorf("udp listen %q: %w", loc.Address, err)
	}
	conn, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return nil, fmt.Errorf("udp listen %q: returned %T, not *net.UDPConn", loc.Address, pc)
	}
	_ = conn.SetReadBuffer(udpReadBuffer)
	bound := loc
	bound.Address = conn.LocalAddr().String()
	l := &udpListener{
		conn:     conn,
		loc:      bound,
		accepted: make(chan *udpAcceptedLink, udpAcceptBacklog),
		closed:   make(chan struct{}),
		links:    map[netip.AddrPort]*udpAcceptedLink{},
	}
	go l.readLoop()
	return l, nil
}

// udpListener shares one socket between the links it accepts and tells them
// apart by the remote address. The first datagram from an address without a
// link makes a new one. The socket stays open until the listener and all of
// its links are closed.
type udpListener struct {
	conn     *net.UDPConn
	loc      locator.Locator
	accepted chan *udpAcceptedLink
	closed   chan struct{}

	mu       sync.Mutex
	isClosed bool
	links    map[netip.AddrPort]*udpAcceptedLink
}

func (l *udpListener) Scheme() locator.Scheme { return l.loc.Scheme }

func (l *udpListener) Addr() locator.Locator { return l.loc }

func (l *udpListener) Accept(ctx context.Context) (Link, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case <-l.closed:
		return nil, ErrListenerClosed
	default:
	}
	select {
	case lnk := <-l.accepted:
		return lnk, nil
	case <-l.closed:
		return nil, ErrListenerClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close stops accepting. Links returned by Accept stay usable; those still
// waiting for it are closed.
func (l *udpListener) Close() error {
	l.mu.Lock()
	if l.isClosed {
		l.mu.Unlock()
		return nil
	}
	l.isClosed = true
	close(l.closed)
	l.closeSocketIfUnusedLocked()
	l.mu.Unlock()
	for {
		select {
		case lnk := <-l.accepted:
			_ = lnk.Close()
		default:
			return nil
		}
	}
}

func (l *udpListener) closeSocketIfUnusedLocked() {
	if l.isClosed && len(l.links) == 0 {
		_ = l.conn.Close()
	}
}

func (l *udpListener) remove(lnk *udpAcceptedLink) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.links[lnk.remote] == lnk {
		delete(l.links, lnk.remote)
	}
	l.closeSocketIfUnusedLocked()
}

func (l *udpListener) readLoop() {
	buf := make([]byte, codec.MaxBatchSize)
	for {
		n, src, err := l.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			// Some systems report here that a datagram sent to one remote
			// address was refused. That concerns none of the others.
			time.Sleep(time.Millisecond)
			continue
		}
		if n > 0 {
			l.deliver(src, buf[:n])
		}
	}
}

// deliver hands a datagram to the link of its source. A link that does not
// keep up loses it, as it would if the socket buffer were full.
func (l *udpListener) deliver(src netip.AddrPort, datagram []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lnk := l.links[src]
	if lnk == nil {
		if l.isClosed {
			return
		}
		lnk = &udpAcceptedLink{
			listener: l,
			remote:   src,
			inbox:    make(chan []byte, udpInboxSize),
			closed:   make(chan struct{}),
		}
		// Under the lock, so that Close finds the link in one place or the
		// other.
		select {
		case l.accepted <- lnk:
			l.links[src] = lnk
		default:
			return
		}
	}
	if len(lnk.inbox) == cap(lnk.inbox) {
		return // only this goroutine adds, so there is room otherwise
	}
	lnk.inbox <- append([]byte(nil), datagram...)
}

// udpAcceptedLink is one remote address of a udpListener.
type udpAcceptedLink struct {
	listener  *udpListener
	remote    netip.AddrPort
	inbox     chan []byte
	closed    chan struct{}
	closeOnce sync.Once
}

func (l *udpAcceptedLink) ReadBatch(buf []byte) (int, error) {
	select {
	case <-l.closed:
		return 0, net.ErrClosed
	default:
	}
	select {
	case d := <-l.inbox:
		// One that does not fit is cut off, as reading from a socket does.
		return copy(buf, d), nil
	case <-l.closed:
		return 0, net.ErrClosed
	}
}

func (l *udpAcceptedLink) WriteBatch(batch []byte) error {
	select {
	case <-l.closed:
		return net.ErrClosed
	default:
	}
	_, err := l.listener.conn.WriteToUDPAddrPort(batch, l.remote)
	return err
}

func (l *udpAcceptedLink) Close() error {
	l.closeOnce.Do(func() {
		close(l.closed)
		l.listener.remove(l)
	})
	return nil
}

func (l *udpAcceptedLink) RemoteLocator() locator.Locator {
	// A socket on [::] reports IPv4 sources as IPv4-mapped IPv6 addresses.
	addr := netip.AddrPortFrom(l.remote.Addr().Unmap(), l.remote.Port())
	return locator.Locator{Scheme: locator.SchemeUDP, Address: addr.String()}
}

func (l *udpAcceptedLink) LocalAddress() string { return l.listener.loc.Address }

func (l *udpAcceptedLink) DatagramMTU() int { return udpMTU() }
