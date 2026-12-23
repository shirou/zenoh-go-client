package zenoh

import (
	"encoding/base64"
	"fmt"
	"os"

	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/locator"
)

// TLSConfig configures the tls/ scheme and dialing wss/. Under js/wasm
// leave it zero: the browser does the TLS of wss/ by its own settings, but
// Open still loads and checks what is set here.
//
// Fields map to zenoh-rust's transport/link/tls config keys, so the same
// certificates and settings work for zenohd and for this client.
//
// Every certificate and key is PEM. Each one can be given as a file path or
// as the base64 encoding of the PEM text (the *Base64 fields, matching the
// rust *_base64 keys); setting both for the same item is an error.
//
// The zero value dials with the system root CAs, verifies the server name
// against the locator's host, sends no client certificate, and cannot
// listen.
type TLSConfig struct {
	// RootCACertificate verifies the remote side: the server when dialing,
	// and the client certificate when listening with EnableMTLS. Empty uses
	// the system roots for dialing; a tls/ listener with EnableMTLS
	// requires it, so that only clients of this CA are admitted.
	// (root_ca_certificate)
	RootCACertificate       string
	RootCACertificateBase64 string

	// ListenCertificate / ListenPrivateKey are presented to connecting
	// clients. Required for a tls/ listen endpoint.
	// (listen_certificate, listen_private_key)
	ListenCertificate       string
	ListenCertificateBase64 string
	ListenPrivateKey        string
	ListenPrivateKeyBase64  string

	// ConnectCertificate / ConnectPrivateKey are presented to the server
	// when EnableMTLS is set. (connect_certificate, connect_private_key)
	ConnectCertificate       string
	ConnectCertificateBase64 string
	ConnectPrivateKey        string
	ConnectPrivateKeyBase64  string

	// EnableMTLS turns on mutual TLS: listeners demand a client certificate
	// signed by RootCACertificate, and dialers present ConnectCertificate.
	// (enable_mtls)
	EnableMTLS bool

	// SkipNameVerification stops checking that the server certificate
	// names the host in the endpoint; the chain is still verified against
	// RootCACertificate. It is verify_name_on_connect inverted, so the
	// zero value keeps the check on.
	SkipNameVerification bool

	// CloseLinkOnExpiration closes a link when the remote certificate
	// expires. (close_link_on_expiration)
	CloseLinkOnExpiration bool
}

// String and GoString keep the base64 private keys out of %v / %+v / %#v
// output, for example when a whole Config is logged. Paths are printed
// as is: they are not secret.
func (t TLSConfig) String() string { return fmt.Sprintf("%+v", t.redacted()) }

// GoString implements fmt.GoStringer; see String.
func (t TLSConfig) GoString() string { return fmt.Sprintf("%#v", t.redacted()) }

// tlsConfigFields has TLSConfig's fields but none of its methods, so
// formatting it does not recurse into String / GoString.
type tlsConfigFields TLSConfig

func (t TLSConfig) redacted() tlsConfigFields {
	const mask = "[REDACTED]"
	if t.ListenPrivateKeyBase64 != "" {
		t.ListenPrivateKeyBase64 = mask
	}
	if t.ConnectPrivateKeyBase64 != "" {
		t.ConnectPrivateKeyBase64 = mask
	}
	return tlsConfigFields(t)
}

// buildLinkConfig loads the certificate material named in c.TLS and checks
// that every tls/ or wss/ endpoint the session will use has what it
// needs. Problems surface from Open rather than from a background dial loop.
//
// Material is read only for the side that uses it, so one config file can
// serve a router and its clients: the listen pair when the session
// listens on tls/, the connect pair when mTLS sends it. The root CA is
// always read, since dials to scouted peers need it too.
func buildLinkConfig(c Config) (link.LinkConfig, error) {
	t := c.TLS
	listening := c.Mode != ModeClient && hasScheme(c.ListenEndpoints, locator.SchemeTLS)
	var opts link.TLSOptions
	items := []struct {
		name      string
		path, b64 string
		dst       *[]byte
		used      bool
	}{
		{"root_ca_certificate", t.RootCACertificate, t.RootCACertificateBase64, &opts.RootCA, true},
		{"listen_certificate", t.ListenCertificate, t.ListenCertificateBase64, &opts.ListenCert, listening},
		{"listen_private_key", t.ListenPrivateKey, t.ListenPrivateKeyBase64, &opts.ListenKey, listening},
		{"connect_certificate", t.ConnectCertificate, t.ConnectCertificateBase64, &opts.ConnectCert, t.EnableMTLS},
		{"connect_private_key", t.ConnectPrivateKey, t.ConnectPrivateKeyBase64, &opts.ConnectKey, t.EnableMTLS},
	}
	for _, it := range items {
		if !it.used {
			continue
		}
		data, err := loadPEMSource(it.name, it.path, it.b64)
		if err != nil {
			return link.LinkConfig{}, err
		}
		*it.dst = data
	}
	opts.EnableMTLS = t.EnableMTLS
	opts.VerifyName = !t.SkipNameVerification
	opts.CloseOnExpiration = t.CloseLinkOnExpiration

	tc, err := link.NewTLSConfig(opts)
	if err != nil {
		return link.LinkConfig{}, fmt.Errorf("zenoh: %w", err)
	}
	connect := c.connectLocators()
	dialing := hasScheme(connect, locator.SchemeTLS) || hasScheme(connect, locator.SchemeWSS)
	if dialing && tc.ClientErr() != nil {
		return link.LinkConfig{}, fmt.Errorf("zenoh: %w", tc.ClientErr())
	}
	if listening && tc.ServerErr() != nil {
		return link.LinkConfig{}, fmt.Errorf("zenoh: %w", tc.ServerErr())
	}
	return link.LinkConfig{TLS: tc}, nil
}

// loadPEMSource returns the bytes of one certificate or key given either as
// a file path or as base64. Both empty yields nil.
//
// A source that is set but empty is an error: downstream, empty means "not
// configured", which for root_ca_certificate silently falls back to the
// system roots (for example when a CA file was truncated during rotation).
func loadPEMSource(name, path, b64 string) ([]byte, error) {
	var (
		data []byte
		err  error
	)
	switch {
	case path != "" && b64 != "":
		return nil, fmt.Errorf("zenoh: tls: set only one of %s and %s_base64", name, name)
	case path != "":
		if data, err = os.ReadFile(path); err != nil {
			return nil, fmt.Errorf("zenoh: tls: %s: %w", name, err)
		}
	case b64 != "":
		name += "_base64"
		if data, err = base64.StdEncoding.DecodeString(b64); err != nil {
			return nil, fmt.Errorf("zenoh: tls: %s: %w", name, err)
		}
	default:
		return nil, nil
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("zenoh: tls: %s is empty", name)
	}
	return data, nil
}

// hasScheme reports whether any endpoint parses to scheme. Endpoints that
// do not parse are left for the dial or listen path to report.
func hasScheme(endpoints []string, scheme locator.Scheme) bool {
	for _, ep := range endpoints {
		if loc, err := locator.Parse(ep); err == nil && loc.Scheme == scheme {
			return true
		}
	}
	return false
}
