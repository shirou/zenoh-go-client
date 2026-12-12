package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

func init() {
	RegisterDialer(tlsDialer{})
	RegisterListenerFactory(tlsListenerFactory{})
}

// TLSOptions holds the tls scheme settings with every certificate and key
// already loaded as PEM. Field meanings follow zenoh's
// transport/link/tls config keys.
type TLSOptions struct {
	// RootCA verifies the remote side: the server when dialing, the client
	// certificate when listening with EnableMTLS. Empty uses the system
	// roots.
	RootCA []byte

	// ListenCert / ListenKey are presented to clients. Listening fails
	// without them.
	ListenCert []byte
	ListenKey  []byte

	// ConnectCert / ConnectKey are presented to servers when EnableMTLS is
	// set. Dialing with EnableMTLS fails without them.
	ConnectCert []byte
	ConnectKey  []byte

	// EnableMTLS makes the listener demand a client certificate signed by
	// RootCA, and the dialer present ConnectCert.
	EnableMTLS bool

	// VerifyName checks that the server certificate names the host in the
	// locator. With it off the chain is still verified against RootCA.
	VerifyName bool

	// CloseOnExpiration closes a link when the first certificate in the
	// peer's chain expires.
	CloseOnExpiration bool
}

// errNoListenCert is returned when a tls listener has no certificate,
// whether the config omits it or there is no TLS config at all.
var errNoListenCert = errors.New("tls: listening requires listen_certificate and listen_private_key")

// TLSConfig is the tls scheme's share of LinkConfig, built by NewTLSConfig.
// A side that could not be configured (for example listening without a
// certificate) keeps the reason and returns it from Dial or Listen, so one
// session can still dial over TLS without being able to listen, and the
// other way round.
type TLSConfig struct {
	client    *tls.Config
	clientErr error
	server    *tls.Config
	serverErr error

	closeOnExpiration bool
}

// NewTLSConfig parses the PEM material in o. Malformed PEM fails here; a
// side that is merely missing its certificate is reported later by
// ClientErr / ServerErr and by Dial / Listen.
func NewTLSConfig(o TLSOptions) (*TLSConfig, error) {
	var roots *x509.CertPool
	if len(o.RootCA) > 0 {
		var err error
		if roots, err = parseCertPool(o.RootCA); err != nil {
			return nil, fmt.Errorf("tls: root_ca_certificate: %w", err)
		}
	}

	out := &TLSConfig{closeOnExpiration: o.CloseOnExpiration}

	client := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	if !o.VerifyName {
		// crypto/tls has no "verify the chain but not the name" switch:
		// skip its verification and redo the chain part ourselves.
		client.InsecureSkipVerify = true
		client.VerifyConnection = verifyChain(roots, x509.ExtKeyUsageServerAuth)
	}
	switch {
	case !o.EnableMTLS:
	case len(o.ConnectCert) == 0 || len(o.ConnectKey) == 0:
		out.clientErr = errors.New("tls: enable_mtls requires connect_certificate and connect_private_key")
	default:
		pair, err := tls.X509KeyPair(o.ConnectCert, o.ConnectKey)
		if err != nil {
			return nil, fmt.Errorf("tls: connect certificate: %w", err)
		}
		client.Certificates = []tls.Certificate{pair}
	}
	if out.clientErr == nil {
		out.client = client
	}

	switch {
	case len(o.ListenCert) == 0 || len(o.ListenKey) == 0:
		out.serverErr = errNoListenCert
	case o.EnableMTLS && roots == nil:
		// crypto/tls verifies client certificates against the system
		// roots when ClientCAs is nil, which would admit any client
		// holding a publicly issued certificate. mTLS is meant to admit
		// only clients of the configured CA, so refuse to listen instead.
		out.serverErr = errors.New("tls: enable_mtls requires root_ca_certificate to verify client certificates")
	default:
		pair, err := tls.X509KeyPair(o.ListenCert, o.ListenKey)
		if err != nil {
			return nil, fmt.Errorf("tls: listen certificate: %w", err)
		}
		out.server = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
		if o.EnableMTLS {
			out.server.ClientAuth = tls.RequireAndVerifyClientCert
			out.server.ClientCAs = roots
		}
	}
	return out, nil
}

// parseCertPool builds a pool from every CERTIFICATE block in pemData.
// x509.CertPool.AppendCertsFromPEM skips blocks it cannot parse, so a
// bundle with one damaged CA would load and only fail once a peer signed
// by that CA connects; parsing each block surfaces the damage at startup.
// Blocks of other types are ignored, as zenoh-rust does.
func parseCertPool(pemData []byte) (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	n := 0
	for rest := pemData; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		n++
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("certificate #%d: %w", n, err)
		}
		pool.AddCert(cert)
	}
	if n == 0 {
		return nil, errors.New("no PEM certificate found")
	}
	return pool, nil
}

// ClientErr reports why this config cannot dial, or nil if it can.
func (c *TLSConfig) ClientErr() error { return c.clientErr }

// ServerErr reports why this config cannot listen, or nil if it can.
func (c *TLSConfig) ServerErr() error { return c.serverErr }

// verifyChain checks the peer chain against roots (nil = system roots)
// without matching any name.
func verifyChain(roots *x509.CertPool, usage x509.ExtKeyUsage) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("tls: peer sent no certificate")
		}
		opts := x509.VerifyOptions{
			Roots:         roots,
			Intermediates: x509.NewCertPool(),
			KeyUsages:     []x509.ExtKeyUsage{usage},
		}
		for _, c := range cs.PeerCertificates[1:] {
			opts.Intermediates.AddCert(c)
		}
		_, err := cs.PeerCertificates[0].Verify(opts)
		return err
	}
}

type tlsDialer struct{}

func (tlsDialer) Scheme() locator.Scheme { return locator.SchemeTLS }

func (tlsDialer) Dial(ctx context.Context, loc locator.Locator, cfg LinkConfig) (Link, error) {
	base := &tls.Config{MinVersion: tls.VersionTLS12}
	closeOnExpiration := false
	if cfg.TLS != nil {
		if cfg.TLS.clientErr != nil {
			return nil, cfg.TLS.clientErr
		}
		base = cfg.TLS.client
		closeOnExpiration = cfg.TLS.closeOnExpiration
	}
	host, _, err := net.SplitHostPort(loc.Address)
	if err != nil {
		return nil, fmt.Errorf("tls dial %q: %w", loc.Address, err)
	}
	conf := base.Clone()
	if conf.ServerName == "" {
		conf.ServerName = host
	}
	var nd net.Dialer
	raw, err := nd.DialContext(ctx, "tcp", loc.Address)
	if err != nil {
		return nil, fmt.Errorf("tls dial %q: %w", loc.Address, err)
	}
	setNoDelay(raw)
	hctx, cancel := handshakeContext(ctx, cfg.HandshakeTimeout)
	defer cancel()
	tc := tls.Client(raw, conf)
	if err := tc.HandshakeContext(hctx); err != nil {
		_ = raw.Close()
		return nil, fmt.Errorf("tls dial %q: %w", loc.Address, err)
	}
	return newTLSLink(tc, loc, closeOnExpiration), nil
}

// handshakeContext bounds a TLS handshake. With a positive budget it
// replaces ctx's deadline with its own, but still ends when ctx is
// cancelled (for instance by Session.Close).
func handshakeContext(ctx context.Context, budget time.Duration) (context.Context, context.CancelFunc) {
	if budget <= 0 {
		return ctx, func() {}
	}
	hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
	stop := context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.Canceled) {
			cancel()
		}
	})
	return hctx, func() {
		stop()
		cancel()
	}
}

type tlsListenerFactory struct{}

func (tlsListenerFactory) Scheme() locator.Scheme { return locator.SchemeTLS }

func (tlsListenerFactory) Listen(ctx context.Context, loc locator.Locator, cfg LinkConfig) (Listener, error) {
	if cfg.TLS == nil {
		return nil, errNoListenCert
	}
	if cfg.TLS.serverErr != nil {
		return nil, cfg.TLS.serverErr
	}
	ln, err := listenTCP(ctx, loc)
	if err != nil {
		return nil, err
	}
	return &tlsListener{tcp: ln, conf: cfg.TLS.server, closeOnExpiration: cfg.TLS.closeOnExpiration}, nil
}

// tlsListener accepts TCP connections and wraps them in TLS. The
// handshake is not run in Accept: a client that connects and stalls
// would otherwise hold up every connection behind it. crypto/tls runs
// the handshake on the first read instead, which happens inside the
// zenoh handshake and is bounded by its deadline.
type tlsListener struct {
	tcp               *streamListener
	conf              *tls.Config
	closeOnExpiration bool
}

func (l *tlsListener) Scheme() locator.Scheme { return locator.SchemeTLS }

func (l *tlsListener) Addr() locator.Locator { return l.tcp.Addr() }

func (l *tlsListener) Accept(ctx context.Context) (Link, error) {
	c, err := l.tcp.acceptConn(ctx)
	if err != nil {
		return nil, err
	}
	remote := locator.Locator{Scheme: locator.SchemeTLS, Address: c.RemoteAddr().String()}
	return newTLSLink(tls.Server(c, l.conf), remote, l.closeOnExpiration), nil
}

func (l *tlsListener) Close() error { return l.tcp.Close() }

// tlsLink is a streamLink over a *tls.Conn that can close itself when the
// peer certificate expires.
type tlsLink struct {
	streamLink
	tc                *tls.Conn
	closeOnExpiration bool

	// armOnce starts the expiry timer on the first ReadBatch, which
	// completes the handshake first if it has not run yet (accepted
	// links). Both zenoh handshake roles read right after the link is
	// set up, so the timer starts as soon as the peer is known.
	armOnce sync.Once
	mu      sync.Mutex
	timer   *time.Timer
	closed  bool
}

func newTLSLink(tc *tls.Conn, loc locator.Locator, closeOnExpiration bool) *tlsLink {
	return &tlsLink{streamLink: streamLink{conn: tc, loc: loc}, tc: tc, closeOnExpiration: closeOnExpiration}
}

func (l *tlsLink) ReadBatch(buf []byte) (int, error) {
	// Run the handshake before waiting for a batch so the timer starts as
	// soon as the peer certificate is known. Otherwise a peer that
	// completes TLS and then sends nothing would outlive its certificate
	// until the zenoh handshake deadline.
	l.armOnce.Do(func() {
		if l.tc.Handshake() == nil {
			l.armExpiry()
		}
	})
	return l.streamLink.ReadBatch(buf)
}

func (l *tlsLink) armExpiry() {
	if !l.closeOnExpiration {
		return
	}
	// The chain stops verifying when any certificate in it expires, not
	// only the leaf, so close at the earliest NotAfter. VerifiedChains
	// includes the trusted root the peer does not send; it is empty when
	// crypto/tls skipped verification for a dial without name checking,
	// and then the certificates the peer sent are the best available.
	cs := l.tc.ConnectionState()
	certs := cs.PeerCertificates
	if len(cs.VerifiedChains) > 0 {
		certs = cs.VerifiedChains[0]
	}
	if len(certs) == 0 {
		return
	}
	expiry := certs[0].NotAfter
	for _, c := range certs[1:] {
		if c.NotAfter.Before(expiry) {
			expiry = c.NotAfter
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	l.timer = time.AfterFunc(time.Until(expiry), func() { _ = l.Close() })
}

func (l *tlsLink) Close() error {
	l.mu.Lock()
	l.closed = true
	if l.timer != nil {
		l.timer.Stop()
	}
	l.mu.Unlock()
	return l.streamLink.Close()
}
