//go:build js

package transport

import "github.com/shirou/zenoh-go-client/internal/locator"

// The ws transport relies on net/http options that coder/websocket does
// not offer under js, so the scheme stays a stub there.
func init() {
	RegisterDialer(stubDialer(locator.SchemeWS))
	RegisterListenerFactory(stubListenerFactory(locator.SchemeWS))
}
