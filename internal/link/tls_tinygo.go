//go:build tinygo

package link

import "errors"

// The crypto/tls of TinyGo can neither load a certificate nor listen.

var errNoTLS = errors.New("tls: not supported in TinyGo builds")

// TLSConfig is the TLS share of LinkConfig. It can neither dial nor listen.
type TLSConfig struct{}

// NewTLSConfig ignores its argument, so that a config whose TLS settings are
// not used by any endpoint works.
func NewTLSConfig(TLSOptions) (*TLSConfig, error) { return &TLSConfig{}, nil }

// ClientErr reports why this config cannot dial.
func (*TLSConfig) ClientErr() error { return errNoTLS }

// ServerErr reports why this config cannot listen.
func (*TLSConfig) ServerErr() error { return errNoTLS }
