package session

import (
	"sync"

	"github.com/shirou/zenoh-go-client/internal/session/mcast"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// Connection is a node the session is connected to, over a unicast link or
// as a member of a multicast group.
type Connection struct {
	PeerZID wire.ZenohID
	WhatAmI wire.WhatAmI
	QoS     bool

	// Runtime is the unicast link, nil for a multicast peer.
	Runtime *Runtime

	// member is the multicast peer's membership, nil for unicast.
	member *mcast.PeerEntry
}

// ConnectionEvent says that a connection came up or went down.
type ConnectionEvent struct {
	Up bool
	Connection
}

type connectionKey struct {
	group *mcast.Runtime // nil for unicast
	zid   string
}

// ConnectionListener is a registration made by AddConnectionListener.
type ConnectionListener struct {
	deliver func(ConnectionEvent)
	onClose func()
}

// connections tracks the live connections and their listeners. Changes and
// their delivery happen under one lock, so every listener sees them in
// order, starting from the snapshot it got. Its methods are called with mu
// held; deliver functions must not call back into the session.
type connections struct {
	mu        sync.Mutex
	closed    bool
	live      map[connectionKey]Connection
	listeners map[*ConnectionListener]struct{}
}

func (c *connections) up(key connectionKey, conn Connection) {
	if c.closed {
		return
	}
	c.down(key) // a link that replaces another one to the same node
	if c.live == nil {
		c.live = map[connectionKey]Connection{}
	}
	c.live[key] = conn
	c.notify(ConnectionEvent{Up: true, Connection: conn})
}

func (c *connections) down(key connectionKey) {
	conn, ok := c.live[key]
	if !ok {
		return
	}
	delete(c.live, key)
	c.notify(ConnectionEvent{Connection: conn})
}

func (c *connections) notify(ev ConnectionEvent) {
	for l := range c.listeners {
		l.deliver(ev)
	}
}

func runtimeConnection(rt *Runtime) Connection {
	conn := Connection{Runtime: rt}
	if rt.Result != nil {
		conn.PeerZID = rt.Result.PeerZID
		conn.WhatAmI = rt.Result.PeerWhatAmI
		conn.QoS = rt.Result.QoSEnabled
	}
	return conn
}

// MulticastPeerUp records a peer that joined the group of rt. If e already
// expired, MulticastPeerDown may have run and will not come again.
func (s *Session) MulticastPeerUp(rt *mcast.Runtime, e *mcast.PeerEntry) {
	s.connections.mu.Lock()
	defer s.connections.mu.Unlock()
	if e.Evicted.Load() {
		return
	}
	s.connections.up(connectionKey{rt, string(e.ZID.Bytes)},
		Connection{PeerZID: e.ZID, WhatAmI: e.WhatAmI, QoS: e.LaneSNs != nil, member: e})
}

// MulticastPeerDown records that a peer left the group of rt. That e
// expired may be reported only after the peer joined again, which must not
// remove the new membership. What the peer declared is forgotten unless
// something else still connects it.
func (s *Session) MulticastPeerDown(rt *mcast.Runtime, e *mcast.PeerEntry) {
	s.connections.mu.Lock()
	key := connectionKey{rt, string(e.ZID.Bytes)}
	if s.connections.live[key].member == e {
		s.connections.down(key)
	}
	s.connections.mu.Unlock()
	s.forgetPeerIfGone(e.ZID.Bytes)
}

// Connections returns the live connections.
func (s *Session) Connections() []Connection {
	s.connections.mu.Lock()
	defer s.connections.mu.Unlock()
	out := make([]Connection, 0, len(s.connections.live))
	for _, conn := range s.connections.live {
		out = append(out, conn)
	}
	return out
}

// AddConnectionListener calls deliver for every later change and, with
// history, first for each live connection. onClose runs if CloseConnections
// ends the registration. ok is false once that has been called.
func (s *Session) AddConnectionListener(history bool, deliver func(ConnectionEvent), onClose func()) (l *ConnectionListener, ok bool) {
	c := &s.connections
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, false
	}
	if history {
		for _, conn := range c.live {
			deliver(ConnectionEvent{Up: true, Connection: conn})
		}
	}
	l = &ConnectionListener{deliver: deliver, onClose: onClose}
	if c.listeners == nil {
		c.listeners = map[*ConnectionListener]struct{}{}
	}
	c.listeners[l] = struct{}{}
	return l, true
}

// RemoveConnectionListener reports whether l was still registered. No
// delivery is under way or follows once it returns, and onClose does not
// run if it returns true.
func (s *Session) RemoveConnectionListener(l *ConnectionListener) bool {
	s.connections.mu.Lock()
	defer s.connections.mu.Unlock()
	_, ok := s.connections.listeners[l]
	delete(s.connections.listeners, l)
	return ok
}

// CloseConnections reports every remaining connection as down and ends all
// registrations.
func (s *Session) CloseConnections() {
	c := &s.connections
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	for key := range c.live {
		c.down(key)
	}
	listeners := c.listeners
	c.listeners = nil
	c.mu.Unlock()
	for l := range listeners {
		l.onClose()
	}
}
