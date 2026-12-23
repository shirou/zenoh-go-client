package zenoh

import (
	"errors"
	"fmt"
	"slices"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

// foreignProtocols are valid in Config.Protocols because zenoh-rust has them,
// though no locator of this client can use them.
var foreignProtocols = []string{"unixpipe", "vsock"}

// allowedSchemes converts c.Protocols, nil standing for all, and checks that
// it covers every endpoint the session uses.
func (c Config) allowedSchemes() ([]locator.Scheme, error) {
	if c.Protocols == nil {
		return nil, nil
	}
	// A list that was filtered down to nothing must not lift the limit.
	if len(c.Protocols) == 0 {
		return nil, errors.New("zenoh: Config.Protocols: empty list; use nil to allow all protocols")
	}
	allowed := make([]locator.Scheme, 0, len(c.Protocols))
	for _, p := range c.Protocols {
		switch s := locator.Scheme(p); {
		case s.IsKnown():
			allowed = append(allowed, s)
		case !slices.Contains(foreignProtocols, p):
			return nil, fmt.Errorf("zenoh: Config.Protocols: unknown protocol %q", p)
		}
	}
	endpoints := c.connectLocators()
	if c.Mode == ModePeer {
		endpoints = append(endpoints, c.ListenEndpoints...)
	}
	for _, ep := range endpoints {
		// One that does not parse is reported when it is used.
		if loc, err := locator.Parse(ep); err == nil && !slices.Contains(allowed, loc.Scheme) {
			return nil, fmt.Errorf("zenoh: endpoint %q: Config.Protocols does not allow %s", ep, loc.Scheme)
		}
	}
	return allowed, nil
}
