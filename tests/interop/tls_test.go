//go:build interop

package interop

import (
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/testutil"
	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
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
	zenohtest.RequireReachable(t, "tcp", "127.0.0.1:7448", "zenohd TLS port", "interop-up")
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

	session := zenohtest.MustOpen(t, tlsHostEndpoint, func(c *zenoh.Config) { c.TLS = mtlsConfig() })
	defer session.Close()
	requireRemoteLocator(t, session, tlsHostEndpoint)
	putAndExpectPython(t, session, sub, key, "over-tls")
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
			cfg := zenoh.NewConfig().WithEndpoint(tlsHostEndpoint)
			cfg.TLS = tc.tls
			s, err := zenohtest.Open(cfg)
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
