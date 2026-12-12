package transport

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/testutil"
)

func mustCerts(t *testing.T, hosts ...string) *testutil.TLSCerts {
	t.Helper()
	c, err := testutil.GenerateTLSCerts(hosts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mustTLSConfig(t *testing.T, o TLSOptions) *TLSConfig {
	t.Helper()
	c, err := NewTLSConfig(o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// serverOptions returns options able to listen with certs, and to verify
// client certificates when mtls is set.
func serverOptions(certs *testutil.TLSCerts, mtls bool) TLSOptions {
	return TLSOptions{
		RootCA:     certs.CA,
		ListenCert: certs.ServerCert,
		ListenKey:  certs.ServerKey,
		EnableMTLS: mtls,
		VerifyName: true,
	}
}

var tlsAnyPort = locator.Locator{Scheme: locator.SchemeTLS, Address: "127.0.0.1:0"}

// acceptedTLS is one accepted link with the result of its server-side
// TLS handshake. link is nil if Accept itself failed.
type acceptedTLS struct {
	link         Link
	handshakeErr error
}

// listenTLS binds a tls listener on 127.0.0.1:0 and returns it with a
// channel that yields the first accepted link.
//
// The accepted side runs its TLS handshake on its first read, and the
// dialer blocks until the handshake completes, so the goroutine drives
// the handshake right after Accept the way the zenoh responder does by
// reading INIT, and reports how it ended.
func listenTLS(t *testing.T, cfg *TLSConfig) (Listener, <-chan acceptedTLS) {
	t.Helper()
	ln, err := ListenerFactoryFor(locator.SchemeTLS).Listen(context.Background(), tlsAnyPort, LinkConfig{TLS: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan acceptedTLS, 1)
	go func() {
		l, err := ln.Accept(context.Background())
		if err != nil {
			accepted <- acceptedTLS{}
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		accepted <- acceptedTLS{link: l, handshakeErr: l.(*tlsLink).tc.HandshakeContext(ctx)}
	}()
	return ln, accepted
}

// exchange writes one batch from dialed to accepted and back, which also
// drives the server-side handshake.
func exchange(t *testing.T, dialed Link, accepted <-chan acceptedTLS) Link {
	t.Helper()
	a := waitAccepted(t, accepted)
	if a.handshakeErr != nil {
		t.Fatalf("server handshake: %v", a.handshakeErr)
	}
	roundtrip(t, dialed, a.link)
	return a.link
}

// roundtrip sends "ping" from client to srv and "pong" back.
func roundtrip(t *testing.T, client, srv Link) {
	t.Helper()
	if err := client.WriteBatch([]byte("ping")); err != nil {
		t.Fatalf("client write: %v", err)
	}
	buf := make([]byte, 64)
	n, err := srv.ReadBatch(buf)
	if err != nil {
		t.Fatalf("server read: %v", err)
	}
	if !bytes.Equal(buf[:n], []byte("ping")) {
		t.Fatalf("server got %q", buf[:n])
	}
	if err := srv.WriteBatch([]byte("pong")); err != nil {
		t.Fatalf("server write: %v", err)
	}
	n, err = client.ReadBatch(buf)
	if err != nil {
		t.Fatalf("client read: %v", err)
	}
	if !bytes.Equal(buf[:n], []byte("pong")) {
		t.Fatalf("client got %q", buf[:n])
	}
}

func dialTLS(t *testing.T, addr locator.Locator, cfg *TLSConfig) (Link, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return DialerFor(locator.SchemeTLS).Dial(ctx, addr, LinkConfig{TLS: cfg})
}

// waitAccepted returns the next accepted link, failing the test if none
// arrives or Accept failed. The link is closed at cleanup.
func waitAccepted(t *testing.T, accepted <-chan acceptedTLS) acceptedTLS {
	t.Helper()
	select {
	case a := <-accepted:
		if a.link == nil {
			t.Fatal("accept failed")
		}
		t.Cleanup(func() { _ = a.link.Close() })
		return a
	case <-time.After(5 * time.Second):
		t.Fatal("no accepted link")
	}
	return acceptedTLS{}
}

// expectServerRejects checks that the server side refused the handshake.
// With TLS 1.3 the client's Dial succeeds before the server has looked at
// the client certificate, so only the server's result is conclusive.
func expectServerRejects(t *testing.T, dialed Link, dialErr error, accepted <-chan acceptedTLS) {
	t.Helper()
	if dialed != nil {
		defer dialed.Close()
	}
	if a := waitAccepted(t, accepted); a.handshakeErr == nil {
		t.Fatalf("server accepted the handshake (client dial error: %v)", dialErr)
	}
}

func TestTLSRoundtrip(t *testing.T) {
	certs := mustCerts(t, "127.0.0.1")
	ln, accepted := listenTLS(t, mustTLSConfig(t, serverOptions(certs, false)))
	if ln.Addr().Scheme != locator.SchemeTLS {
		t.Errorf("listener scheme = %q", ln.Addr().Scheme)
	}

	dialed, err := dialTLS(t, ln.Addr(), mustTLSConfig(t, TLSOptions{RootCA: certs.CA, VerifyName: true}))
	if err != nil {
		t.Fatal(err)
	}
	defer dialed.Close()
	srv := exchange(t, dialed, accepted)
	if srv.RemoteLocator().Scheme != locator.SchemeTLS {
		t.Errorf("accepted link scheme = %q", srv.RemoteLocator().Scheme)
	}
	if dialed.LocalAddress() == "" {
		t.Error("dialed link has no local address")
	}
}

func TestTLSMutual(t *testing.T) {
	certs := mustCerts(t, "127.0.0.1")
	srvCfg := mustTLSConfig(t, serverOptions(certs, true))

	t.Run("client presents certificate", func(t *testing.T) {
		ln, accepted := listenTLS(t, srvCfg)
		dialed, err := dialTLS(t, ln.Addr(), mustTLSConfig(t, TLSOptions{
			RootCA: certs.CA, ConnectCert: certs.ClientCert, ConnectKey: certs.ClientKey,
			EnableMTLS: true, VerifyName: true,
		}))
		if err != nil {
			t.Fatal(err)
		}
		defer dialed.Close()
		exchange(t, dialed, accepted)
	})

	t.Run("client without certificate is rejected", func(t *testing.T) {
		ln, accepted := listenTLS(t, srvCfg)
		dialed, err := dialTLS(t, ln.Addr(), mustTLSConfig(t, TLSOptions{RootCA: certs.CA, VerifyName: true}))
		expectServerRejects(t, dialed, err, accepted)
	})

	t.Run("client certificate from another CA is rejected", func(t *testing.T) {
		other := mustCerts(t, "127.0.0.1")
		ln, accepted := listenTLS(t, srvCfg)
		dialed, err := dialTLS(t, ln.Addr(), mustTLSConfig(t, TLSOptions{
			RootCA: certs.CA, ConnectCert: other.ClientCert, ConnectKey: other.ClientKey,
			EnableMTLS: true, VerifyName: true,
		}))
		expectServerRejects(t, dialed, err, accepted)
	})
}

func TestTLSServerVerification(t *testing.T) {
	// The server certificate names only "example.test", not 127.0.0.1.
	certs := mustCerts(t, "example.test")
	srvCfg := mustTLSConfig(t, serverOptions(certs, false))

	t.Run("name mismatch fails", func(t *testing.T) {
		ln, _ := listenTLS(t, srvCfg)
		_, err := dialTLS(t, ln.Addr(), mustTLSConfig(t, TLSOptions{RootCA: certs.CA, VerifyName: true}))
		if err == nil {
			t.Fatal("dial succeeded despite name mismatch")
		}
	})

	t.Run("name check off still verifies chain", func(t *testing.T) {
		ln, accepted := listenTLS(t, srvCfg)
		dialed, err := dialTLS(t, ln.Addr(), mustTLSConfig(t, TLSOptions{RootCA: certs.CA, VerifyName: false}))
		if err != nil {
			t.Fatal(err)
		}
		defer dialed.Close()
		exchange(t, dialed, accepted)
	})

	t.Run("name check off rejects unknown CA", func(t *testing.T) {
		other := mustCerts(t, "example.test")
		ln, _ := listenTLS(t, srvCfg)
		_, err := dialTLS(t, ln.Addr(), mustTLSConfig(t, TLSOptions{RootCA: other.CA, VerifyName: false}))
		if err == nil {
			t.Fatal("dial succeeded against a server signed by an untrusted CA")
		}
	})
}

func TestTLSConfigErrors(t *testing.T) {
	certs := mustCerts(t, "127.0.0.1")

	if _, err := NewTLSConfig(TLSOptions{RootCA: []byte("not pem")}); err == nil {
		t.Error("garbage root CA accepted")
	}
	// A bundle with one good and one damaged CA must fail at load, not
	// when a peer signed by the damaged one connects.
	damaged := append(append([]byte{}, certs.CA...), []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n")...)
	if _, err := NewTLSConfig(TLSOptions{RootCA: damaged}); err == nil {
		t.Error("CA bundle with a damaged certificate accepted")
	}
	if _, err := NewTLSConfig(TLSOptions{ListenCert: certs.ServerCert, ListenKey: certs.ClientKey}); err == nil {
		t.Error("mismatched listen key accepted")
	}

	mtlsNoCert := mustTLSConfig(t, TLSOptions{RootCA: certs.CA, EnableMTLS: true})
	if mtlsNoCert.ClientErr() == nil {
		t.Error("enable_mtls without connect certificate: ClientErr is nil")
	}
	loc, _ := locator.Parse("tls/127.0.0.1:1")
	if _, err := dialTLS(t, loc, mtlsNoCert); err == nil || !strings.Contains(err.Error(), "connect_certificate") {
		t.Errorf("dial error = %v, want one naming connect_certificate", err)
	}

	// Without a CA, crypto/tls would check client certificates against
	// the system roots, so an mTLS listener must refuse to start.
	mtlsNoCA := mustTLSConfig(t, TLSOptions{ListenCert: certs.ServerCert, ListenKey: certs.ServerKey, EnableMTLS: true})
	if err := mtlsNoCA.ServerErr(); err == nil || !strings.Contains(err.Error(), "root_ca_certificate") {
		t.Errorf("enable_mtls without root CA: ServerErr = %v, want one naming root_ca_certificate", err)
	}

	f := ListenerFactoryFor(locator.SchemeTLS)
	for name, cfg := range map[string]LinkConfig{
		"nil TLS":           {},
		"no certificate":    {TLS: mustTLSConfig(t, TLSOptions{})},
		"mtls without a CA": {TLS: mtlsNoCA},
	} {
		if ln, err := f.Listen(context.Background(), tlsAnyPort, cfg); err == nil {
			_ = ln.Close()
			t.Errorf("%s: Listen succeeded", name)
		}
	}
}

// TestTLSCloseOnExpiration enables close_link_on_expiration on one side at
// a time, so each side must close by its own timer: the other side never
// closes on its own. No batch is sent, so the timer must start from the
// TLS handshake rather than from the first zenoh message.
func TestTLSCloseOnExpiration(t *testing.T) {
	cases := []struct {
		name           string
		client, server bool
	}{
		{"client side", true, false},
		{"server side", false, true},
		{"disabled", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			expiry := time.Now().Add(3 * time.Second)
			certs, err := testutil.GenerateTLSCertsUntil(expiry, "127.0.0.1")
			if err != nil {
				t.Fatal(err)
			}
			opts := serverOptions(certs, true)
			opts.CloseOnExpiration = tc.server
			ln, accepted := listenTLS(t, mustTLSConfig(t, opts))
			dialed, err := dialTLS(t, ln.Addr(), mustTLSConfig(t, TLSOptions{
				RootCA: certs.CA, ConnectCert: certs.ClientCert, ConnectKey: certs.ClientKey,
				EnableMTLS: true, VerifyName: true, CloseOnExpiration: tc.client,
			}))
			if err != nil {
				t.Fatal(err)
			}
			defer dialed.Close()
			a := waitAccepted(t, accepted)
			if a.handshakeErr != nil {
				t.Fatalf("server handshake: %v", a.handshakeErr)
			}

			if !tc.client && !tc.server {
				time.Sleep(time.Until(expiry) + 500*time.Millisecond)
				roundtrip(t, dialed, a.link)
				return
			}
			watched := a.link
			if tc.client {
				watched = dialed
			}
			done := make(chan error, 1)
			go func() {
				buf := make([]byte, 64)
				_, err := watched.ReadBatch(buf)
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("read returned data, want closed link")
				}
				// NotAfter is stored with second precision, so the
				// certificate can expire up to a second before expiry.
				if early := time.Until(expiry); early > time.Second {
					t.Errorf("link closed %v before the certificate expired", early)
				}
			case <-time.After(time.Until(expiry) + 3*time.Second):
				t.Fatal("link still open after certificate expiry")
			}
		})
	}
}

func TestTLSDialRespectsContext(t *testing.T) {
	// A TCP listener that never speaks TLS: the handshake can only end by
	// ctx cancellation.
	tcpLn, err := listenTCP(context.Background(), locator.Locator{Scheme: locator.SchemeTCP, Address: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	defer tcpLn.Close()
	go func() {
		c, err := tcpLn.acceptConn(context.Background())
		if err == nil {
			defer c.Close()
			time.Sleep(3 * time.Second)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	loc := locator.Locator{Scheme: locator.SchemeTLS, Address: tcpLn.Addr().Address}
	start := time.Now()
	if _, err := DialerFor(locator.SchemeTLS).Dial(ctx, loc, LinkConfig{}); err == nil {
		t.Fatal("dial succeeded against a silent server")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("dial took %v, ctx deadline was 200ms", d)
	}
}

// TestTLSHandshakeTimeout: a positive HandshakeTimeout lets a slow
// handshake outlive the dial context's deadline, while cancelling the
// dial context still aborts it.
func TestTLSHandshakeTimeout(t *testing.T) {
	certs := mustCerts(t, "127.0.0.1")
	server := mustTLSConfig(t, serverOptions(certs, false))
	client := mustTLSConfig(t, TLSOptions{RootCA: certs.CA, VerifyName: true})

	// slowServer answers the TLS handshake only after delay.
	slowServer := func(t *testing.T, delay time.Duration) locator.Locator {
		t.Helper()
		ln, err := listenTCP(context.Background(), locator.Locator{Scheme: locator.SchemeTLS, Address: "127.0.0.1:0"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			c, err := ln.acceptConn(context.Background())
			if err != nil {
				return
			}
			defer c.Close()
			time.Sleep(delay)
			tc := tls.Server(c, server.server)
			if tc.Handshake() == nil {
				_, _ = io.Copy(io.Discard, tc)
			}
		}()
		return ln.Addr()
	}
	dial := func(ctx context.Context, loc locator.Locator, budget time.Duration) error {
		link, err := DialerFor(locator.SchemeTLS).Dial(ctx, loc, LinkConfig{TLS: client, HandshakeTimeout: budget})
		if err == nil {
			_ = link.Close()
		}
		return err
	}

	t.Run("outlives the dial deadline", func(t *testing.T) {
		loc := slowServer(t, 300*time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if err := dial(ctx, loc, 5*time.Second); err != nil {
			t.Fatalf("dial: %v", err)
		}
	})
	t.Run("without a budget the dial deadline applies", func(t *testing.T) {
		loc := slowServer(t, 300*time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if err := dial(ctx, loc, 0); err == nil {
			t.Fatal("dial outlived its deadline")
		}
	})
	t.Run("cancel still aborts", func(t *testing.T) {
		loc := slowServer(t, 3*time.Second)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(100*time.Millisecond, cancel)
		start := time.Now()
		if err := dial(ctx, loc, 5*time.Second); err == nil {
			t.Fatal("dial succeeded")
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("cancel took %v to abort the handshake", d)
		}
	})
}
