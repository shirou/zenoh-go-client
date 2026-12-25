//go:build tinygo

package link

import "github.com/shirou/zenoh-go-client/internal/locator"

// The standard library of TinyGo lacks what these need.
func init() {
	for _, s := range []locator.Scheme{
		locator.SchemeTLS,
		locator.SchemeUnix,
		locator.SchemeWS,
		locator.SchemeWSS,
	} {
		RegisterDialer(stubDialer(s))
		RegisterListenerFactory(stubListenerFactory(s))
	}
}
