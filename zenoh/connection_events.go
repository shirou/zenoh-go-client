package zenoh

import (
	"sync"

	"github.com/shirou/zenoh-go-client/internal/session"
)

// Transport is a node the session is connected to. It is a snapshot.
type Transport struct {
	zid         Id
	whatAmI     WhatAmI
	isQos       bool
	isMulticast bool
}

// ZId returns the remote node's ZenohID.
func (t Transport) ZId() Id { return t.zid }

// WhatAmI returns the remote node's role.
func (t Transport) WhatAmI() WhatAmI { return t.whatAmI }

// IsQos reports whether messages travel on one lane per priority.
func (t Transport) IsQos() bool { return t.isQos }

// IsMulticast reports whether the node is reached through a multicast group.
func (t Transport) IsMulticast() bool { return t.isMulticast }

func transportFrom(c session.Connection) Transport {
	return Transport{
		zid:         IdFromWireID(c.PeerZID),
		whatAmI:     WhatAmI(c.WhatAmI),
		isQos:       c.QoS,
		isMulticast: c.Runtime == nil,
	}
}

// TransportEvent says that the session connected to a node or lost it. A
// reconnect is a Delete event followed by a Put event.
type TransportEvent struct {
	kind      SampleKind
	transport Transport
}

// Kind is SampleKindPut for a new transport and SampleKindDelete for a
// lost one.
func (e TransportEvent) Kind() SampleKind { return e.kind }

// Transport returns the transport the event is about.
func (e TransportEvent) Transport() Transport { return e.transport }

// LinkEvent says that a unicast link came up or went down.
type LinkEvent struct {
	kind SampleKind
	link LinkInfo
}

// Kind is SampleKindPut for a new link and SampleKindDelete for a lost one.
func (e LinkEvent) Kind() SampleKind { return e.kind }

// Link returns the link the event is about.
func (e LinkEvent) Link() LinkInfo { return e.link }

// TransportEventsListenerOptions controls DeclareTransportEventsListener.
type TransportEventsListenerOptions struct {
	// History first reports the transports that already exist.
	History bool
}

// LinkEventsListenerOptions controls DeclareLinkEventsListener.
type LinkEventsListenerOptions struct {
	// History first reports the links that already exist.
	History bool
	// Transport, if not nil, limits the events to links of this transport,
	// also after a reconnect to the same node.
	Transport *Transport
}

// InfoLinksOptions controls Session.Links.
type InfoLinksOptions struct {
	// Transport, if not nil, limits the result to links of this transport.
	Transport *Transport
}

// Transports returns the nodes the session is connected to.
func (s *Session) Transports() []Transport {
	var out []Transport
	for _, c := range s.inner.Connections() {
		out = append(out, transportFrom(c))
	}
	return out
}

// Links returns the session's unicast links. A peer can have several, a
// client has at most one. opts may be nil.
func (s *Session) Links(opts *InfoLinksOptions) []LinkInfo {
	var filter *Transport
	if opts != nil {
		filter = opts.Transport
	}
	var out []LinkInfo
	for _, c := range s.inner.Connections() {
		if link, ok := linkOf(c, filter); ok {
			out = append(out, link)
		}
	}
	return out
}

// linkOf describes the link of c. ok is false for a multicast peer, which
// has none, and for a connection other than filter, if that is not nil.
func linkOf(c session.Connection, filter *Transport) (link LinkInfo, ok bool) {
	if filter != nil {
		// Whether QoS is in use may change with a reconnect.
		if t := transportFrom(c); !t.zid.Equal(filter.zid) || t.isMulticast != filter.isMulticast {
			return LinkInfo{}, false
		}
	}
	return linkInfoFrom(c.Runtime)
}

// TransportEventsListener is a registration made by
// DeclareTransportEventsListener. Drop it when done.
type TransportEventsListener struct {
	connectionListener
	handle <-chan TransportEvent
}

// Handler returns the channel of a FifoChannel or RingChannel, nil for a
// Closure.
func (l *TransportEventsListener) Handler() <-chan TransportEvent { return l.handle }

// LinkEventsListener is a registration made by DeclareLinkEventsListener.
// Drop it when done.
type LinkEventsListener struct {
	connectionListener
	handle <-chan LinkEvent
}

// Handler returns the channel of a FifoChannel or RingChannel, nil for a
// Closure.
func (l *LinkEventsListener) Handler() <-chan LinkEvent { return l.handle }

// DeclareTransportEventsListener notifies handler when the session connects
// to a node or loses it. Closing the session reports every transport as
// lost and then ends the listener, which closes a handler's channel.
//
// An event for a new transport can arrive before the session's
// declarations were repeated there, which follows at once. A handler that
// is full loses events, as it does samples; Transports has the current
// state.
//
// A Closure may close the session but not drop its own listener, which
// would wait for the Closure to return. The deliver function of a Handler
// of your own must not call the session.
func (s *Session) DeclareTransportEventsListener(handler Handler[TransportEvent], opts *TransportEventsListenerOptions) (*TransportEventsListener, error) {
	l := &TransportEventsListener{}
	handle, err := attachConnectionListener(s, &l.connectionListener, handler, opts != nil && opts.History,
		func(kind SampleKind, c session.Connection) (TransportEvent, bool) {
			return TransportEvent{kind: kind, transport: transportFrom(c)}, true
		})
	if err != nil {
		return nil, err
	}
	l.handle = handle
	return l, nil
}

// DeclareBackgroundTransportEventsListener is DeclareTransportEventsListener
// for a listener that lives until the session is closed.
func (s *Session) DeclareBackgroundTransportEventsListener(closure Closure[TransportEvent], opts *TransportEventsListenerOptions) error {
	_, err := s.DeclareTransportEventsListener(closure, opts)
	return err
}

// DeclareLinkEventsListener notifies handler when a unicast link comes up
// or goes down. See DeclareTransportEventsListener, which also covers
// multicast peers; a link event says in addition which endpoint is used.
func (s *Session) DeclareLinkEventsListener(handler Handler[LinkEvent], opts *LinkEventsListenerOptions) (*LinkEventsListener, error) {
	var o LinkEventsListenerOptions
	if opts != nil {
		o = *opts
	}
	if o.Transport != nil {
		t := *o.Transport // the caller may reuse its variable
		o.Transport = &t
	}
	l := &LinkEventsListener{}
	handle, err := attachConnectionListener(s, &l.connectionListener, handler, o.History,
		func(kind SampleKind, c session.Connection) (LinkEvent, bool) {
			link, ok := linkOf(c, o.Transport)
			return LinkEvent{kind: kind, link: link}, ok
		})
	if err != nil {
		return nil, err
	}
	l.handle = handle
	return l, nil
}

// DeclareBackgroundLinkEventsListener is DeclareLinkEventsListener for a
// listener that lives until the session is closed.
func (s *Session) DeclareBackgroundLinkEventsListener(closure Closure[LinkEvent], opts *LinkEventsListenerOptions) error {
	_, err := s.DeclareLinkEventsListener(closure, opts)
	return err
}

// connectionListener is the part both kinds of listener share.
type connectionListener struct {
	session *Session
	reg     *session.ConnectionListener
	drop    func()
}

// Undeclare ends the notifications. Safe to call multiple times.
func (l *connectionListener) Undeclare() error {
	if l.session.inner.RemoveConnectionListener(l.reg) {
		l.drop()
	}
	return nil
}

// Drop is Undeclare without a result.
func (l *connectionListener) Drop() { _ = l.Undeclare() }

// attachConnectionListener registers handler for the events convert accepts
// and returns the handler's channel, if it has one.
func attachConnectionListener[E any](s *Session, l *connectionListener, handler Handler[E], history bool,
	convert func(SampleKind, session.Connection) (E, bool),
) (<-chan E, error) {
	deliver, drop, handle := handler.Attach()
	l.session, l.drop = s, sync.OnceFunc(func() {
		if drop != nil {
			drop()
		}
	})
	reg, ok := s.inner.AddConnectionListener(history,
		func(ev session.ConnectionEvent) {
			kind := SampleKindDelete
			if ev.Up {
				kind = SampleKindPut
			}
			if e, ok := convert(kind, ev.Connection); ok {
				deliver(e)
			}
		},
		// Dropping a Closure waits for its last call, which may be the one
		// that is closing the session.
		func() { go l.drop() })
	if !ok {
		l.drop()
		return nil, ErrSessionClosed
	}
	l.reg = reg
	ch, _ := handle.(<-chan E)
	return ch, nil
}
