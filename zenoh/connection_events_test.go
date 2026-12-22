package zenoh

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestConnectionEvents(t *testing.T) {
	router, s := openMockSession(t, fastReconnect)
	transports, err := s.DeclareTransportEventsListener(NewFifoChannel[TransportEvent](16), &TransportEventsListenerOptions{History: true})
	if err != nil {
		t.Fatal(err)
	}
	defer transports.Drop()
	links, err := s.DeclareLinkEventsListener(NewFifoChannel[LinkEvent](16), nil)
	if err != nil {
		t.Fatal(err)
	}
	dropped, err := s.DeclareLinkEventsListener(NewFifoChannel[LinkEvent](16), nil)
	if err != nil {
		t.Fatal(err)
	}
	dropped.Drop()
	dropped.Drop()

	expect := func(kind SampleKind) {
		t.Helper()
		e := receive(t, transports.Handler(), "transport event")
		if tr := e.Transport(); e.Kind() != kind || tr.ZId().String() != "cdab" || tr.WhatAmI() != WhatAmIRouter || !tr.IsQos() || tr.IsMulticast() {
			t.Errorf("transport event = %+v, want %v of the router", e, kind)
		}
	}
	expectLink := func(kind SampleKind) {
		t.Helper()
		if e := receive(t, links.Handler(), "link event"); e.Kind() != kind || e.Link().RemoteLocator != "tcp/"+router.Addr() {
			t.Errorf("link event = %+v, want %v to the router", e, kind)
		}
		if kind == SampleKindPut && s.LinkInfo() == nil {
			t.Error("LinkInfo does not know the new link yet")
		}
	}
	expect(SampleKindPut) // history
	if got := s.Transports(); len(got) != 1 || got[0].ZId().String() != "cdab" {
		t.Errorf("Transports = %+v", got)
	}
	if got := s.Links(nil); len(got) != 1 || !reflect.DeepEqual(got[0], *s.LinkInfo()) {
		t.Errorf("Links = %+v, want %+v", got, s.LinkInfo())
	}

	_ = router.currentConn().Close()
	for _, kind := range []SampleKind{SampleKindDelete, SampleKindPut} {
		expect(kind)
		expectLink(kind)
	}

	_ = s.Close()
	expect(SampleKindDelete)
	expectLink(SampleKindDelete)
	select {
	case _, ok := <-transports.Handler():
		if ok {
			t.Error("event after the session closed")
		}
	case <-time.After(3 * time.Second):
		t.Error("the listener's channel is still open after the session closed")
	}
	if _, ok := <-dropped.Handler(); ok {
		t.Error("event after Drop")
	}
	if len(s.Transports()) != 0 {
		t.Error("transports left after Close")
	}
	if _, err := s.DeclareTransportEventsListener(NewFifoChannel[TransportEvent](1), nil); !errors.Is(err, ErrSessionClosed) {
		t.Errorf("declare after Close = %v", err)
	}
}

// A callback may close the session, which ends the listener it runs in.
func TestCloseFromConnectionEvent(t *testing.T) {
	router, s := openMockSession(t, fastReconnect)
	closed, dropped := make(chan struct{}), make(chan struct{})
	if err := s.DeclareBackgroundTransportEventsListener(Closure[TransportEvent]{
		Call: func(e TransportEvent) {
			if e.Kind() == SampleKindDelete && !s.IsClosed() {
				_ = s.Close()
				close(closed)
			}
		},
		Drop: func() { close(dropped) },
	}, nil); err != nil {
		t.Fatal(err)
	}
	_ = router.currentConn().Close()
	receive(t, closed, "return from Close")
	receive(t, dropped, "Drop of the closure")
}

func TestPeerConnectionEvents(t *testing.T) {
	endpoint := "tcp/" + peerListenAddr(t)
	peer := openPeer(t, endpoint, Config{})
	l, err := peer.DeclareTransportEventsListener(NewFifoChannel[TransportEvent](16), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Drop()
	var clients []*Session
	var links []*LinkEventsListener // each limited to one client, by history and live
	for range 2 {
		c := mustOpen(t, Config{Endpoints: []string{endpoint}})
		clients = append(clients, c)
		e := receive(t, l.Handler(), "event")
		if e.Kind() != SampleKindPut || !e.Transport().ZId().Equal(c.ZId()) || e.Transport().WhatAmI() != WhatAmIClient {
			t.Errorf("event = %+v, want a new client %v", e, c.ZId())
		}
		filter := e.Transport()
		filter.isQos = !filter.isQos // may differ after a reconnect, so it does not count
		link, err := peer.DeclareLinkEventsListener(NewFifoChannel[LinkEvent](16), &LinkEventsListenerOptions{History: true, Transport: &filter})
		if err != nil {
			t.Fatal(err)
		}
		defer link.Drop()
		links = append(links, link)
		if got := peer.Links(&InfoLinksOptions{Transport: &filter}); len(got) != 1 || !got[0].PeerZID.Equal(c.ZId()) {
			t.Errorf("links of client %v = %+v", c.ZId(), got)
		}
		filter.isMulticast = true // must not reach the listener
		if got := peer.Links(&InfoLinksOptions{Transport: &filter}); len(got) != 0 {
			t.Errorf("links of a multicast transport = %+v", got)
		}
	}
	if n := len(peer.Links(nil)); n != 2 {
		t.Errorf("%d links, want 2", n)
	}
	for _, c := range clients {
		_ = c.Close()
		if e := receive(t, l.Handler(), "event"); e.Kind() != SampleKindDelete || !e.Transport().ZId().Equal(c.ZId()) {
			t.Errorf("event = %+v, want the loss of %v", e, c.ZId())
		}
	}
	for i, c := range clients {
		for _, kind := range []SampleKind{SampleKindPut, SampleKindDelete} {
			if e := receive(t, links[i].Handler(), "link event"); e.Kind() != kind || !e.Link().PeerZID.Equal(c.ZId()) {
				t.Errorf("link event of client %d = %+v, want %v of %v", i, e, kind, c.ZId())
			}
		}
		if n := len(links[i].Handler()); n != 0 {
			t.Errorf("%d more link events of client %d", n, i)
		}
	}
}
