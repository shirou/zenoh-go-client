//go:build !tinygo

package link

import (
	"context"
	"errors"
	"net/url"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

// This file holds what the native and the js/wasm builds share.

func init() {
	RegisterDialer(wsDialer{locator.SchemeWS})
	RegisterDialer(wsDialer{locator.SchemeWSS})
	RegisterListenerFactory(wsListenerFactory{})
	RegisterListenerFactory(wssListenerFactory{})
}

// wsDialer dials ws, or wss: the same link inside TLS. zenoh itself has no
// wss scheme, so the far end of a wss link is a TLS-terminating proxy in
// front of a ws listener.
type wsDialer struct{ scheme locator.Scheme }

func (d wsDialer) Scheme() locator.Scheme { return d.scheme }

// wsURL builds the URL to dial for a ws or wss locator. url.URL escapes the
// % of an IPv6 zone, and characters such as / that would otherwise end the
// host early and leave the port out of it.
func wsURL(loc locator.Locator) string {
	return (&url.URL{Scheme: string(loc.Scheme), Host: loc.Address, Path: "/"}).String()
}

// wssListenerFactory fails every Listen: terminating TLS is the proxy's job.
type wssListenerFactory struct{}

func (wssListenerFactory) Scheme() locator.Scheme { return locator.SchemeWSS }

func (wssListenerFactory) Listen(context.Context, locator.Locator, LinkConfig) (Listener, error) {
	return nil, errors.New("wss: listening is not supported; put a TLS-terminating proxy in front of a ws/ listener")
}
