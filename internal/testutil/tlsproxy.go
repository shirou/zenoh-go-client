package testutil

import (
	"crypto/tls"
	"crypto/x509"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"testing"
)

// StartTLSProxy starts an HTTP reverse proxy that terminates TLS with the
// server certificate of certs and forwards to backend, a "host:port" that
// speaks plain HTTP. With mtls it demands the client certificate. It offers
// HTTP/2 too, as public proxies do. It returns the proxy's "host:port".
func StartTLSProxy(t testing.TB, backend string, certs *TLSCerts, mtls bool) string {
	t.Helper()
	pair, err := tls.X509KeyPair(certs.ServerCert, certs.ServerKey)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: backend}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
	if mtls {
		srv.TLS.ClientAuth = tls.RequireAndVerifyClientCert
		srv.TLS.ClientCAs = x509.NewCertPool()
		srv.TLS.ClientCAs.AppendCertsFromPEM(certs.CA)
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}
