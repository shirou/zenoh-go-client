package testutil

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"
)

// TLSCerts is a throwaway PKI for tests: one CA plus a server and a client
// certificate signed by it. Every field is PEM-encoded.
//
// The certificates follow the rules rustls/webpki enforce (v3, SAN-only
// name matching, CA basic constraints, EKU per role) so the same files
// work against zenohd as well as against Go's crypto/tls.
type TLSCerts struct {
	CA         []byte
	ServerCert []byte
	ServerKey  []byte
	ClientCert []byte
	ClientKey  []byte
}

// The TLS*File constants are the file names WriteFiles uses inside its directory.
const (
	TLSCAFile         = "ca.pem"
	TLSServerCertFile = "server-cert.pem"
	TLSServerKeyFile  = "server-key.pem"
	TLSClientCertFile = "client-cert.pem"
	TLSClientKeyFile  = "client-key.pem"
)

// GenerateTLSCerts creates a fresh CA and issues a server certificate whose
// SANs are serverHosts (IP literals become IP SANs, anything else a DNS
// SAN) and a client certificate for mutual TLS.
func GenerateTLSCerts(serverHosts ...string) (*TLSCerts, error) {
	return GenerateTLSCertsUntil(time.Now().Add(10*365*24*time.Hour), serverHosts...)
}

// GenerateTLSCertsUntil is GenerateTLSCerts with the server and client
// certificates expiring at leafNotAfter, for tests of expiry handling. The
// CA stays valid for ten years.
func GenerateTLSCertsUntil(leafNotAfter time.Time, serverHosts ...string) (*TLSCerts, error) {
	notBefore := time.Now().Add(-time.Hour)
	notAfter := notBefore.Add(10 * 365 * 24 * time.Hour)

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "zenoh-go-client test CA"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("create CA: %w", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}

	issue := func(serial int64, cn string, eku x509.ExtKeyUsage, hosts []string) (certPEM, keyPEM []byte, err error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, nil, err
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    notBefore,
			NotAfter:     leafNotAfter,
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
		}
		for _, h := range hosts {
			if ip := net.ParseIP(h); ip != nil {
				tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
			} else {
				tmpl.DNSNames = append(tmpl.DNSNames, h)
			}
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		if err != nil {
			return nil, nil, fmt.Errorf("issue %s: %w", cn, err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return nil, nil, err
		}
		return pemBlock("CERTIFICATE", der), pemBlock("PRIVATE KEY", keyDER), nil
	}

	out := &TLSCerts{CA: pemBlock("CERTIFICATE", caDER)}
	if out.ServerCert, out.ServerKey, err = issue(2, "zenoh-go-client test server", x509.ExtKeyUsageServerAuth, serverHosts); err != nil {
		return nil, err
	}
	// webpki rejects an end-entity certificate without a SAN, so the
	// client certificate carries a DNS name even though no one matches it.
	if out.ClientCert, out.ClientKey, err = issue(3, "zenoh-go-client test client", x509.ExtKeyUsageClientAuth, []string{"client.test"}); err != nil {
		return nil, err
	}
	return out, nil
}

// WriteFiles writes the five PEM files into dir using the TLS*File names.
// Private keys are written 0600, everything else 0644.
func (c *TLSCerts) WriteFiles(dir string) error {
	files := []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{TLSCAFile, c.CA, 0o644},
		{TLSServerCertFile, c.ServerCert, 0o644},
		{TLSServerKeyFile, c.ServerKey, 0o600},
		{TLSClientCertFile, c.ClientCert, 0o644},
		{TLSClientKeyFile, c.ClientKey, 0o600},
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f.name), f.data, f.mode); err != nil {
			return err
		}
	}
	return nil
}

func pemBlock(typ string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
}
