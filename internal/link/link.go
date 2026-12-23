// Package link provides the physical link abstraction over which Zenoh
// batches are exchanged: TCP, TLS, Unix sockets, WebSocket, UDP unicast
// and UDP multicast. A Link moves opaque batches; it knows nothing about the
// messages inside them, so this package does not depend on internal/wire.
// Concrete implementations register themselves via RegisterDialer and
// RegisterListenerFactory.
package link

import (
	"context"
	"errors"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/locator"
)

// ErrListenerClosed is returned by Listener.Accept when the listener has
// been closed.
var ErrListenerClosed = errors.New("link: listener closed")

// Link represents a full-duplex framed connection to a peer.
//
// Implementations must be safe for one concurrent reader + one concurrent
// writer (standard net.Conn convention). The caller serializes Write calls
// and serializes Read calls.
//
// Each Read and Write operates on one framed batch (stream-based transports
// prepend a u16 LE length; datagram transports use the datagram boundary;
// WebSocket uses the message boundary).
type Link interface {
	// ReadBatch fills buf with one framed batch and returns the number of
	// bytes read. Returns io.EOF on clean close.
	ReadBatch(buf []byte) (int, error)
	// WriteBatch writes one framed batch.
	WriteBatch(batch []byte) error
	// Close closes the link.
	Close() error
	// RemoteLocator returns the locator the link is connected to.
	RemoteLocator() locator.Locator
	// LocalAddress returns the string form of the local endpoint
	// (e.g. "192.0.2.1:54321"). Empty if the transport has no meaningful
	// local address (multicast / in-memory pipes).
	LocalAddress() string
}

// DatagramLink is a unicast Link that sends each batch as one datagram, so
// batches can be lost, duplicated or reordered, and the peer does not notice
// when the link is closed.
type DatagramLink interface {
	Link
	// DatagramMTU returns the size of the largest batch the link can send.
	DatagramMTU() int
}

// MaxBatchSize returns the size of the largest batch that l can send.
func MaxBatchSize(l Link) uint16 {
	if d, ok := l.(DatagramLink); ok {
		return uint16(min(d.DatagramMTU(), codec.MaxBatchSize))
	}
	return codec.MaxBatchSize
}

// IsDatagram reports whether l is a DatagramLink.
func IsDatagram(l Link) bool {
	_, ok := l.(DatagramLink)
	return ok
}

// LinkConfig carries the per-session settings that some transports need
// on top of the locator itself. The zero value is valid: transports that
// need a setting that is absent fail the Dial or Listen with an error
// naming what is missing.
type LinkConfig struct {
	// TLS configures the tls scheme, and dialing wss. nil dials with the
	// system root CAs and no client certificate, and refuses to listen.
	// zenoh.Open always sets it; nil is what a bare LinkConfig{} gets.
	TLS *TLSConfig
	// NewHandshakeContext, when set, makes the context that bounds a TLS or
	// WebSocket handshake in place of the dial context, so a short dial
	// window cannot cut every handshake short. The dial context cannot
	// abort the handshake then: once its deadline has passed, it no longer
	// reports a cancellation. The returned context must do that itself.
	NewHandshakeContext func() (context.Context, context.CancelFunc)
}

// handshakeContext returns the context that bounds the handshake of a dial
// made under ctx: a new one, independent of ctx, if NewHandshakeContext is
// set, and ctx itself otherwise.
func (c LinkConfig) handshakeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.NewHandshakeContext == nil {
		return ctx, func() {}
	}
	return c.NewHandshakeContext()
}

// Dialer establishes a new Link to the given locator.
type Dialer interface {
	Scheme() locator.Scheme
	Dial(ctx context.Context, loc locator.Locator, cfg LinkConfig) (Link, error)
}

// Listener accepts incoming Links. Implementations must be safe for one
// concurrent Accept caller and one concurrent Close caller. Close unblocks
// any pending Accept with ErrListenerClosed.
type Listener interface {
	// Scheme reports the transport scheme this listener serves.
	Scheme() locator.Scheme
	// Addr returns the resolved listening locator (with the actually-bound
	// port if the request used :0).
	Addr() locator.Locator
	// Accept blocks until an incoming connection is established or the
	// context is cancelled or the listener is closed.
	Accept(ctx context.Context) (Link, error)
	// Close stops accepting new connections.
	Close() error
}

// ListenerFactory opens a Listener bound to the given locator.
type ListenerFactory interface {
	Scheme() locator.Scheme
	Listen(ctx context.Context, loc locator.Locator, cfg LinkConfig) (Listener, error)
}

// dialers is populated by init() functions of concrete link files.
var dialers = map[locator.Scheme]Dialer{}

// listenerFactories is populated by init() functions of concrete link
// files. Schemes that cannot listen (e.g. serial) simply do not register one.
var listenerFactories = map[locator.Scheme]ListenerFactory{}

// RegisterDialer registers a dialer for a given scheme. Called by link
// implementations at init-time.
func RegisterDialer(d Dialer) {
	dialers[d.Scheme()] = d
}

// DialerFor returns the registered dialer for the given scheme, or nil.
func DialerFor(scheme locator.Scheme) Dialer {
	return dialers[scheme]
}

// RegisterListenerFactory registers a listener factory for a given scheme.
// Called by link implementations at init-time.
func RegisterListenerFactory(f ListenerFactory) {
	listenerFactories[f.Scheme()] = f
}

// ListenerFactoryFor returns the registered listener factory for the given
// scheme, or nil.
func ListenerFactoryFor(scheme locator.Scheme) ListenerFactory {
	return listenerFactories[scheme]
}
