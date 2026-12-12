//go:build interop

package interop

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/testutil"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// zenohd in docker-compose.yml also listens on tls/[::]:7448 with mutual
// TLS, using the certificates `make interop-certs` writes to ./certs.
const tlsHostEndpoint = "tls/127.0.0.1:7448"

// tlsCertDir is where gencerts puts the CA and the client certificate that
// zenohd trusts.
var tlsCertDir = func() string {
	wd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	return filepath.Join(wd, "certs")
}()

// requireZenohdTLS skips unless zenohd's TLS port accepts connections and
// the certificates it was started with are present.
func requireZenohdTLS(t *testing.T) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", "127.0.0.1:7448", 2*time.Second)
	if err != nil {
		t.Skipf("zenohd TLS port not reachable at 127.0.0.1:7448 (run `make interop-up` first): %v", err)
	}
	_ = conn.Close()
	if _, err := os.Stat(filepath.Join(tlsCertDir, testutil.TLSCAFile)); err != nil {
		t.Skipf("TLS test certificates missing (run `make interop-certs`): %v", err)
	}
}

// mtlsConfig returns a client TLS config zenohd accepts.
func mtlsConfig() zenoh.TLSConfig {
	return zenoh.TLSConfig{
		RootCACertificate:  filepath.Join(tlsCertDir, testutil.TLSCAFile),
		ConnectCertificate: filepath.Join(tlsCertDir, testutil.TLSClientCertFile),
		ConnectPrivateKey:  filepath.Join(tlsCertDir, testutil.TLSClientKeyFile),
		EnableMTLS:         true,
	}
}

// TestGoTLSPublisherPySub: Go publishes through zenohd's mutual-TLS
// listener; Python subscribes over plain TCP, so the sample crosses
// transports inside the router.
func TestGoTLSPublisherPySub(t *testing.T) {
	requireZenohdTLS(t)

	const key = "interop/tls/pub"
	sub := startPython(t, "python_sub.py", "--key", key, "--count", "1")
	defer sub.close(t)
	sub.waitFor(t, readyMarker, readyTimeout)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cfg := zenoh.NewConfig().WithEndpoint(tlsHostEndpoint)
	cfg.TLS = mtlsConfig()
	session, err := zenoh.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("zenoh.Open over TLS: %v", err)
	}
	defer session.Close()

	if info := session.LinkInfo(); info == nil || info.RemoteLocator != tlsHostEndpoint {
		t.Errorf("LinkInfo = %+v, want remote locator %s", info, tlsHostEndpoint)
	}

	time.Sleep(subPropagationDelay)
	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Put(ke, zenoh.NewZBytesFromString("over-tls"), nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	rec, payload := decodeRecord(t, sub.readLine(t, ioTimeout))
	if rec.Key != key || string(payload) != "over-tls" {
		t.Errorf("python got key=%q payload=%q", rec.Key, payload)
	}
	sub.waitFor(t, doneMarker, ioTimeout)
}

// TestGoTLSRejectedByZenohd: zenohd demands a client certificate, so a
// session without one, or one that does not trust zenohd's CA, must fail
// to open.
func TestGoTLSRejectedByZenohd(t *testing.T) {
	requireZenohdTLS(t)

	other, err := testutil.GenerateTLSCerts("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	otherDir := t.TempDir()
	if err := other.WriteFiles(otherDir); err != nil {
		t.Fatal(err)
	}

	noClientCert := mtlsConfig()
	noClientCert.EnableMTLS = false
	noClientCert.ConnectCertificate, noClientCert.ConnectPrivateKey = "", ""

	untrustedClient := mtlsConfig()
	untrustedClient.ConnectCertificate = filepath.Join(otherDir, testutil.TLSClientCertFile)
	untrustedClient.ConnectPrivateKey = filepath.Join(otherDir, testutil.TLSClientKeyFile)

	wrongCA := mtlsConfig()
	wrongCA.RootCACertificate = filepath.Join(otherDir, testutil.TLSCAFile)

	// Each case must fail for its own reason: a timeout, a refused
	// connection or a local config error would otherwise pass too.
	// zenohd's refusals reach us as TLS alerts it sends; our refusal of
	// its certificate is an x509 error.
	alertFromZenohd := func(err error) bool { return strings.Contains(err.Error(), "remote error: tls:") }
	unknownCA := func(err error) bool {
		var target x509.UnknownAuthorityError
		return errors.As(err, &target)
	}
	cases := map[string]struct {
		tls    zenoh.TLSConfig
		reason func(error) bool
	}{
		"no client certificate":        {noClientCert, alertFromZenohd},
		"client certificate untrusted": {untrustedClient, alertFromZenohd},
		"server CA untrusted":          {wrongCA, unknownCA},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cfg := zenoh.NewConfig().WithEndpoint(tlsHostEndpoint)
			cfg.TLS = tc.tls
			s, err := zenoh.Open(ctx, cfg)
			if err == nil {
				_ = s.Close()
				t.Fatal("zenoh.Open succeeded")
			}
			if !tc.reason(err) {
				t.Fatalf("zenoh.Open failed for another reason than the TLS rejection: %v", err)
			}
		})
	}
}
