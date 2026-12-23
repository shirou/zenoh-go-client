package link

import (
	"context"
	"errors"
	"fmt"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

// DialOne dials a single endpoint and returns the resulting Link.
func DialOne(ctx context.Context, endpoint string, cfg LinkConfig) (Link, error) {
	loc, err := locator.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("parse %q: %w", endpoint, err)
	}
	d := DialerFor(loc.Scheme)
	if d == nil {
		return nil, fmt.Errorf("no dialer for scheme %q", loc.Scheme)
	}
	link, err := d.Dial(ctx, loc, cfg)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", endpoint, err)
	}
	return link, nil
}

// DialFirst iterates endpoints in order and returns the first successfully
// connected Link and how many endpoints it took. Errors from every endpoint
// are joined so the caller can see which ones failed.
//
// ctx is passed through to each dialer, so a deadline or cancellation
// short-circuits the remaining attempts.
func DialFirst(ctx context.Context, endpoints []string, cfg LinkConfig) (lnk Link, tried int, err error) {
	if len(endpoints) == 0 {
		return nil, 0, fmt.Errorf("dialer: no endpoints")
	}
	var attempts []error
	for i, ep := range endpoints {
		if err := ctx.Err(); err != nil {
			attempts = append(attempts, fmt.Errorf("%s: %w", ep, err))
			break
		}

		link, err := DialOne(ctx, ep, cfg)
		if err == nil {
			return link, i + 1, nil
		}
		attempts = append(attempts, err)
	}
	return nil, len(endpoints), fmt.Errorf("dialer: all endpoints failed: %w", errors.Join(attempts...))
}
