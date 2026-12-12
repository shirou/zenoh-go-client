package zenoh

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/testutil"
)

// writeTestCerts generates a CA, server and client certificate for
// 127.0.0.1 into a temp dir and returns the dir and the PEM material.
func writeTestCerts(t *testing.T) (string, *testutil.TLSCerts) {
	t.Helper()
	certs, err := testutil.GenerateTLSCerts("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := certs.WriteFiles(dir); err != nil {
		t.Fatal(err)
	}
	return dir, certs
}

// TestInsertJSON5TLS writes each transport/link/tls key on its own and
// checks it lands in its own field, catching a handler wired to the wrong
// one, then checks the null handling zenohd's DEFAULT_CONFIG.json5 relies on.
func TestInsertJSON5TLS(t *testing.T) {
	stringKeys := map[string]func(*TLSConfig) string{
		"root_ca_certificate":        func(t *TLSConfig) string { return t.RootCACertificate },
		"root_ca_certificate_base64": func(t *TLSConfig) string { return t.RootCACertificateBase64 },
		"listen_certificate":         func(t *TLSConfig) string { return t.ListenCertificate },
		"listen_certificate_base64":  func(t *TLSConfig) string { return t.ListenCertificateBase64 },
		"listen_private_key":         func(t *TLSConfig) string { return t.ListenPrivateKey },
		"listen_private_key_base64":  func(t *TLSConfig) string { return t.ListenPrivateKeyBase64 },
		"connect_certificate":        func(t *TLSConfig) string { return t.ConnectCertificate },
		"connect_certificate_base64": func(t *TLSConfig) string { return t.ConnectCertificateBase64 },
		"connect_private_key":        func(t *TLSConfig) string { return t.ConnectPrivateKey },
		"connect_private_key_base64": func(t *TLSConfig) string { return t.ConnectPrivateKeyBase64 },
	}
	for key, get := range stringKeys {
		var c Config
		mustInsert(t, &c, "transport/link/tls/"+key, `"value"`)
		if get(&c.TLS) != "value" {
			t.Errorf("%s did not land in its field: %+v", key, c.TLS)
		}
		c.TLS = TLSConfig{}
		mustInsert(t, &c, "transport/link/tls/"+key, `"value"`)
		mustInsert(t, &c, "transport/link/tls/"+key, `null`)
		if c.TLS != (TLSConfig{}) {
			t.Errorf("%s=null did not clear the field: %+v", key, c.TLS)
		}
	}

	var c Config
	mustInsert(t, &c, "transport/link/tls/enable_mtls", `true`)
	mustInsert(t, &c, "transport/link/tls/verify_name_on_connect", `false`)
	mustInsert(t, &c, "transport/link/tls/close_link_on_expiration", `true`)
	want := TLSConfig{EnableMTLS: true, SkipNameVerification: true, CloseLinkOnExpiration: true}
	if c.TLS != want {
		t.Errorf("TLS = %+v, want %+v", c.TLS, want)
	}
	for _, key := range []string{"enable_mtls", "verify_name_on_connect", "close_link_on_expiration"} {
		mustInsert(t, &c, "transport/link/tls/"+key, `null`)
	}
	if c.TLS != want {
		t.Errorf("null bools changed the config: %+v, want %+v", c.TLS, want)
	}
	mustInsert(t, &c, "transport/link/tls/verify_name_on_connect", `true`)
	if c.TLS.SkipNameVerification {
		t.Error("verify_name_on_connect=true did not clear SkipNameVerification")
	}
}

// TestOpenIgnoresTLSGapsOfUnusedSide checks that a TLS side the session
// does not use is not required: mTLS without a client certificate, and no
// listen certificate, are fine for a session that only dials TCP.
func TestOpenIgnoresTLSGapsOfUnusedSide(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	s, err := Open(ctx, Config{
		Endpoints: []string{"tcp/" + testutil.RefusedTCPAddr(t)},
		TLS:       TLSConfig{EnableMTLS: true},
	})
	if err == nil {
		_ = s.Close()
		t.Fatal("Open succeeded against a refused port")
	}
	if strings.Contains(err.Error(), "tls") {
		t.Errorf("Open failed on TLS settings the session does not use: %v", err)
	}
}

// TestOpenSkipsTLSMaterialOfUnusedSide: a client can reuse a router's
// config even though the router's key files are not on its host.
func TestOpenSkipsTLSMaterialOfUnusedSide(t *testing.T) {
	dir, _ := writeTestCerts(t)
	missing := filepath.Join(dir, "not-on-this-host.pem")
	tlsCfg := TLSConfig{
		RootCACertificate:  filepath.Join(dir, testutil.TLSCAFile),
		ListenCertificate:  missing,
		ListenPrivateKey:   missing,
		ConnectCertificate: missing,
		ConnectPrivateKey:  missing,
	}
	if _, err := buildLinkConfig(Config{Endpoints: []string{"tls/127.0.0.1:1"}, TLS: tlsCfg}); err != nil {
		t.Errorf("client without mTLS read unused material: %v", err)
	}
	// A peer that listens on tcp only does not need the listen pair either.
	peer := Config{Mode: ModePeer, ListenEndpoints: []string{"tcp/127.0.0.1:7"}, TLS: tlsCfg}
	if _, err := buildLinkConfig(peer); err != nil {
		t.Errorf("tcp-only peer read the listen pair: %v", err)
	}
	// Once a side is used, its material is read.
	peer.ListenEndpoints = []string{"tls/127.0.0.1:7"}
	if _, err := buildLinkConfig(peer); err == nil || !strings.Contains(err.Error(), "listen_certificate") {
		t.Errorf("tls listener err = %v, want a listen_certificate error", err)
	}
	tlsCfg.EnableMTLS = true
	if _, err := buildLinkConfig(Config{Endpoints: []string{"tls/127.0.0.1:1"}, TLS: tlsCfg}); err == nil || !strings.Contains(err.Error(), "connect_certificate") {
		t.Errorf("mTLS client err = %v, want a connect_certificate error", err)
	}
}

// TestOpenRejectsUnusableTLS checks that TLS problems a session would
// otherwise hit only in a background dial or listen loop fail Open.
func TestOpenRejectsUnusableTLS(t *testing.T) {
	dir, certs := writeTestCerts(t)
	ca := filepath.Join(dir, testutil.TLSCAFile)
	emptyFile := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(emptyFile, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		cfg     Config
		wantErr string
	}{
		"missing file": {
			cfg:     Config{Endpoints: []string{"tls/127.0.0.1:1"}, TLS: TLSConfig{RootCACertificate: filepath.Join(dir, "nope.pem")}},
			wantErr: "root_ca_certificate",
		},
		"path and base64 both set": {
			cfg: Config{Endpoints: []string{"tls/127.0.0.1:1"}, TLS: TLSConfig{
				RootCACertificate: ca, RootCACertificateBase64: base64.StdEncoding.EncodeToString(certs.CA),
			}},
			wantErr: "only one",
		},
		"empty CA file": {
			cfg:     Config{Endpoints: []string{"tls/127.0.0.1:1"}, TLS: TLSConfig{RootCACertificate: emptyFile}},
			wantErr: "root_ca_certificate is empty",
		},
		"mtls listen without CA": {
			cfg: Config{Mode: ModePeer, ListenEndpoints: []string{"tls/127.0.0.1:7"}, TLS: TLSConfig{
				ListenCertificate: filepath.Join(dir, testutil.TLSServerCertFile),
				ListenPrivateKey:  filepath.Join(dir, testutil.TLSServerKeyFile),
				EnableMTLS:        true,
			}},
			wantErr: "root_ca_certificate",
		},
		"bad base64": {
			cfg:     Config{Endpoints: []string{"tls/127.0.0.1:1"}, TLS: TLSConfig{RootCACertificateBase64: "%%%"}},
			wantErr: "root_ca_certificate_base64",
		},
		"peer mtls dial without client certificate": {
			// Peer mode dials in the background, so only buildLinkConfig
			// can make this fail Open.
			cfg: Config{Mode: ModePeer, Endpoints: []string{"tls/127.0.0.1:1"},
				Scouting: ScoutingConfig{MulticastMode: MulticastOff},
				TLS:      TLSConfig{RootCACertificate: ca, EnableMTLS: true}},
			wantErr: "connect_certificate",
		},
		"tls listen without certificate": {
			cfg:     Config{Mode: ModePeer, ListenEndpoints: []string{"tls/127.0.0.1:7"}},
			wantErr: "listen_certificate",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			s, err := Open(ctx, tc.cfg)
			if err == nil {
				_ = s.Close()
				t.Fatal("Open succeeded")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Open error = %v, want it to mention %q", err, tc.wantErr)
			}
		})
	}
}

// TestTLSClientToPeer runs pub/sub from a client-mode session to a
// peer-mode session over mutual TLS, with the listener's material given as
// files and the client's as base64, the two forms rust configs use.
func TestTLSClientToPeer(t *testing.T) {
	dir, certs := writeTestCerts(t)
	addr := peerListenAddr(t)
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

	peerCfg := Config{
		Mode:            ModePeer,
		ListenEndpoints: []string{"tls/" + addr},
		// Keep routers or peers elsewhere on the network out of the test.
		Scouting: ScoutingConfig{MulticastMode: MulticastOff},
		TLS: TLSConfig{
			RootCACertificate: filepath.Join(dir, testutil.TLSCAFile),
			ListenCertificate: filepath.Join(dir, testutil.TLSServerCertFile),
			ListenPrivateKey:  filepath.Join(dir, testutil.TLSServerKeyFile),
			EnableMTLS:        true,
		},
	}
	clientCfg := Config{
		Endpoints: []string{"tls/" + addr},
		TLS: TLSConfig{
			RootCACertificateBase64:  b64(certs.CA),
			ConnectCertificateBase64: b64(certs.ClientCert),
			ConnectPrivateKeyBase64:  b64(certs.ClientKey),
			EnableMTLS:               true,
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	peer, err := Open(ctx, peerCfg)
	if err != nil {
		t.Fatalf("Open(peer): %v", err)
	}
	defer peer.Close()

	client, err := Open(ctx, clientCfg)
	if err != nil {
		t.Fatalf("Open(client): %v", err)
	}
	defer client.Close()

	// A peer with no link yet refuses declarations, so subscribe once the
	// client's link is installed on the peer side.
	if err := waitForCondition(2*time.Second, func() bool { return countRuntimes(peer) == 1 }); err != nil {
		t.Fatalf("peer never registered the client link: %v", err)
	}
	got := make(chan string, 1)
	ke, err := NewKeyExpr("demo/tls/**")
	if err != nil {
		t.Fatal(err)
	}
	sub, err := peer.DeclareSubscriber(ke, Closure[Sample]{
		Call: func(s Sample) { got <- string(s.Payload().Bytes()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()

	info := client.LinkInfo()
	if info == nil || !strings.HasPrefix(info.RemoteLocator, "tls/") {
		t.Errorf("client LinkInfo = %+v, want a tls/ remote locator", info)
	}

	putKE, err := NewKeyExpr("demo/tls/topic")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Put(putKE, NewZBytesFromString("over-tls"), nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	select {
	case v := <-got:
		if v != "over-tls" {
			t.Errorf("payload = %q", v)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("subscriber did not receive the Put sent over TLS")
	}
}

// TestTLSClientRejectedWithoutCertificate checks that a peer demanding
// mutual TLS refuses a client that has none, so Open fails instead of
// connecting.
func TestTLSClientRejectedWithoutCertificate(t *testing.T) {
	dir, _ := writeTestCerts(t)
	addr := peerListenAddr(t)
	ca := filepath.Join(dir, testutil.TLSCAFile)

	peer, err := Open(context.Background(), Config{
		Mode:            ModePeer,
		ListenEndpoints: []string{"tls/" + addr},
		// Keep routers or peers elsewhere on the network out of the test.
		Scouting: ScoutingConfig{MulticastMode: MulticastOff},
		TLS: TLSConfig{
			RootCACertificate: ca,
			ListenCertificate: filepath.Join(dir, testutil.TLSServerCertFile),
			ListenPrivateKey:  filepath.Join(dir, testutil.TLSServerKeyFile),
			EnableMTLS:        true,
		},
	})
	if err != nil {
		t.Fatalf("Open(peer): %v", err)
	}
	defer peer.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client, err := Open(ctx, Config{
		Endpoints: []string{"tls/" + addr},
		TLS:       TLSConfig{RootCACertificate: ca},
	})
	if err == nil {
		_ = client.Close()
		t.Fatal("client without a certificate connected to an mTLS peer")
	}
}

// TestTLSNameVerificationViaOpen checks that the zero value of
// SkipNameVerification really verifies the server name: the peer's
// certificate names only example.test, not the 127.0.0.1 being dialed.
func TestTLSNameVerificationViaOpen(t *testing.T) {
	certs, err := testutil.GenerateTLSCerts("example.test")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := certs.WriteFiles(dir); err != nil {
		t.Fatal(err)
	}
	addr := peerListenAddr(t)
	ca := filepath.Join(dir, testutil.TLSCAFile)
	peer, err := Open(context.Background(), Config{
		Mode:            ModePeer,
		ListenEndpoints: []string{"tls/" + addr},
		Scouting:        ScoutingConfig{MulticastMode: MulticastOff},
		TLS: TLSConfig{
			ListenCertificate: filepath.Join(dir, testutil.TLSServerCertFile),
			ListenPrivateKey:  filepath.Join(dir, testutil.TLSServerKeyFile),
		},
	})
	if err != nil {
		t.Fatalf("Open(peer): %v", err)
	}
	defer peer.Close()

	open := func(tc TLSConfig) error {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		s, err := Open(ctx, Config{Endpoints: []string{"tls/" + addr}, TLS: tc})
		if err == nil {
			_ = s.Close()
		}
		return err
	}
	if err := open(TLSConfig{RootCACertificate: ca}); err == nil {
		t.Error("default config connected to a server whose certificate names another host")
	}
	if err := open(TLSConfig{RootCACertificate: ca, SkipNameVerification: true}); err != nil {
		t.Errorf("SkipNameVerification: %v", err)
	}
}

// TestTLSConfigRedactsPrivateKeys checks that printing a Config does not
// print the base64 private keys it carries.
func TestTLSConfigRedactsPrivateKeys(t *testing.T) {
	const secret = "c2VjcmV0LWtleQ=="
	cfg := Config{TLS: TLSConfig{
		RootCACertificate:       "/ca.pem",
		ListenPrivateKeyBase64:  secret,
		ConnectPrivateKeyBase64: secret,
	}}
	for _, verb := range []string{"%v", "%+v", "%#v"} {
		out := fmt.Sprintf(verb, cfg)
		if strings.Contains(out, secret) {
			t.Errorf("%s output contains the private key: %s", verb, out)
		}
		if !strings.Contains(out, "/ca.pem") {
			t.Errorf("%s output lost the non-secret fields: %s", verb, out)
		}
	}
}
