package session

import "github.com/shirou/zenoh-go-client/internal/keyexpr"

const (
	// maxRoutes bounds the keys one link can make a routeCache remember.
	maxRoutes = 1024
	// maxRouteKeyLen keeps long keys, which are rare, from holding memory.
	maxRouteKeyLen = 256
	// missesToRefill is how many misses a full cache takes before it starts
	// over. Until then it does not try to follow keys that are too many for
	// it, which would cost more than it saves.
	missesToRefill = 16 * maxRoutes
)

// route is what receiving one key amounts to: the validated key, and the
// subscribers that get its samples.
type route struct {
	ke keyexpr.KeyExpr
	// subIDs are the matches as of generation gen of the subscriber
	// registry. They are ids, not entries, so that an idle link does not
	// keep the handler of a dropped subscriber alive.
	subIDs []uint32
	gen    uint64
}

// routeCache remembers the routes of the keys a link received. Publishers
// repeat their keys, so most messages need neither validation nor matching.
// It belongs to one dispatcher, whose calls never overlap, and has no lock.
type routeCache struct {
	last   *route // the route of the previous message, often the next one too
	byKey  map[string]*route
	misses int   // since byKey is full
	spare  route // reused for the keys that byKey does not take
}

func newRouteCache() *routeCache {
	return &routeCache{byKey: map[string]*route{}}
}

// get returns the route of key, or an error if key is not a valid key
// expression. The route is valid until the next call. Its matches may be out
// of date; see Session.dispatchRoute.
func (c *routeCache) get(key string) (*route, error) {
	if c.last != nil && c.last.ke.String() == key {
		return c.last, nil
	}
	rt := c.byKey[key]
	if rt == nil {
		ke, err := keyexpr.New(key)
		if err != nil {
			return nil, err
		}
		rt = c.add(ke)
	}
	c.last = rt
	return rt, nil
}

// add returns a route for ke without matches, and remembers it if there is
// room.
func (c *routeCache) add(ke keyexpr.KeyExpr) *route {
	key := ke.String()
	if len(c.byKey) >= maxRoutes {
		if c.misses++; c.misses >= missesToRefill {
			clear(c.byKey)
			c.misses = 0
		}
	}
	if len(key) > maxRouteKeyLen || len(c.byKey) >= maxRoutes {
		c.spare = route{ke: ke, subIDs: c.spare.subIDs[:0]}
		return &c.spare
	}
	rt := &route{ke: ke.Clone()}
	c.byKey[rt.ke.String()] = rt
	return rt
}
