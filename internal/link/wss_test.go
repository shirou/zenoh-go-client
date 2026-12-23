//go:build !js

package link

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/testutil"
)

func dialWSS(ctx context.Context, addr string, cfg LinkConfig) (Link, error) {
	return DialerFor(locator.SchemeWSS).Dial(ctx, locator.Locator{Scheme: locator.SchemeWSS, Address: addr}, cfg)
}

// connectWSS dials a ws listener through a TLS-terminating proxy.
func connectWSS(t *testing.T, certs *testutil.TLSCerts, mtls bool, o TLSOptions) (dialed, accepted Link) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ln := listenWS(t)
	wait := acceptOne(ctx, t, ln)
	proxy := testutil.StartTLSProxy(t, ln.Addr().Address, certs, mtls)
	dialed, err := dialWSS(ctx, proxy, LinkConfig{TLS: mustTLSConfig(t, o)})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = dialed.Close() })
	return dialed, wait()
}

func TestWSSThroughProxy(t *testing.T) {
	certs := mustCerts(t, "127.0.0.1")
	dialed, accepted := connectWSS(t, certs, true, TLSOptions{
		RootCA: certs.CA, ConnectCert: certs.ClientCert, ConnectKey: certs.ClientKey,
		EnableMTLS: true, VerifyName: true,
	})
	for _, size := range []int{1, 65535} {
		sendBatch(t, dialed, accepted, make([]byte, size))
		sendBatch(t, accepted, dialed, make([]byte, size))
	}
	if got := dialed.RemoteLocator().Scheme; got != locator.SchemeWSS {
		t.Errorf("RemoteLocator scheme = %q, want wss", got)
	}
	if dialed.LocalAddress() == "" {
		t.Error("LocalAddress is empty")
	}
}

// TestWSSVerifiesProxy checks that wss goes through the verification that
// tls_test.go covers in detail.
func TestWSSVerifiesProxy(t *testing.T) {
	certs := mustCerts(t, "127.0.0.1")
	proxy := testutil.StartTLSProxy(t, listenWS(t).Addr().Address, certs, false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	other := mustTLSConfig(t, TLSOptions{RootCA: mustCerts(t, "127.0.0.1").CA, VerifyName: true})
	link, err := dialWSS(ctx, proxy, LinkConfig{TLS: other})
	if err == nil {
		_ = link.Close()
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); !ok {
		t.Errorf("Dial = %v, want an unknown authority error", err)
	}
}

func TestWSSCloseOnExpiration(t *testing.T) {
	t.Parallel()
	expiry := time.Now().Add(3 * time.Second)
	certs, err := testutil.GenerateTLSCertsUntil(expiry, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	dialed, _ := connectWSS(t, certs, false, TLSOptions{RootCA: certs.CA, VerifyName: true, CloseOnExpiration: true})
	done := make(chan error, 1)
	go func() {
		_, err := dialed.ReadBatch(make([]byte, 16))
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("ReadBatch = %v, want net.ErrClosed", err)
		}
		// NotAfter has second precision.
		if early := time.Until(expiry); early > time.Second {
			t.Errorf("link closed %v before the certificate expired", early)
		}
	case <-time.After(time.Until(expiry) + 3*time.Second):
		t.Fatal("link still open after certificate expiry")
	}
}

// TestWSSStalledHandshake: a proxy that accepts but never answers the TLS
// handshake must not outlive the handshake context, nor keep its connection.
func TestWSSStalledHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	closed := make(chan struct{})
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(io.Discard, c)
		close(closed)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := dialWSS(ctx, ln.Addr().String(), LinkConfig{NewHandshakeContext: handshakeBudget(100 * time.Millisecond)}); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("Dial = %v, dial context: %v", err, ctx.Err())
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("connection still open after the failed dial")
	}
}
