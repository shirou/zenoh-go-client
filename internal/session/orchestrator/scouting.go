package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"net"
	"time"

	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/scout"
)

// startScoutResponder lets others find this peer until the user closes the
// session. A failure is only logged: the peer works without it, and the
// port may be taken by a program that does not share it.
func (o *Orchestrator) startScoutResponder() {
	r, err := scout.NewResponder(scout.ResponderOptions{
		MulticastAddress:   o.cfg.Scout.MulticastAddress,
		MulticastInterface: o.cfg.Scout.MulticastInterface,
		ZID:                o.cfg.ZID,
		WhatAmI:            o.cfg.WhatAmI,
		Locators:           o.locatorsFor,
	})
	if err != nil {
		o.inner.Logger().Warn("cannot answer scouting; other nodes will not find this peer", "err", err)
		return
	}
	closeCtx := o.userCloseCtx()
	o.peerWG.Go(func() { r.Run(closeCtx) })
}

// locatorsFor returns the locators to advertise to the scouter at src.
func (o *Orchestrator) locatorsFor(src net.IP) []string {
	o.listenersMu.Lock()
	bound := make([]locator.Locator, len(o.listeners))
	for i, ln := range o.listeners {
		bound[i] = ln.Addr()
	}
	o.listenersMu.Unlock()
	// Read each time, since the addresses of a host change.
	ifaceAddrs, err := net.InterfaceAddrs()
	if err != nil {
		o.inner.Logger().Debug("cannot list interface addresses", "err", err)
	}
	return helloLocators(bound, ifaceAddrs, src)
}

// runScoutDiscovery runs scout.Run in the background, auto-dialling
// peers whose WhatAmI matches AutoconnectMask.
func (o *Orchestrator) runScoutDiscovery() {
	closeCtx := o.userCloseCtx()
	if err := scout.Run(closeCtx, *o.cfg.Scout, o.onHello); err != nil && !errors.Is(err, context.Canceled) {
		o.inner.Logger().Debug("scout discovery exited", "err", err)
	}
}

// maxScoutDials bounds the goroutines that HELLOs can start, as anyone on
// the network can send them with made-up ZIDs. A peer beyond it is picked up
// by a later HELLO.
const maxScoutDials = 64

// onHello is the deliver callback for scout.Run. It filters the reply
// against AutoconnectMask, skips peers we already have a Runtime for or
// are dialling, and dials the others. A peer answers every SCOUT, so one
// that could not be reached is left alone for the longest redial period.
func (o *Orchestrator) onHello(h scout.Hello) {
	if (1<<h.WhatAmI)&o.cfg.AutoconnectMask == 0 {
		return
	}
	// Skip self and any peer we already have an established runtime for.
	if bytes.Equal(h.ZID.Bytes, o.cfg.ZID.Bytes) {
		return
	}
	if o.inner.RuntimeFor(h.ZID.Bytes) != nil {
		return
	}
	if h.Locators = dialableLocators(h.Locators); len(h.Locators) == 0 {
		return
	}
	key := string(h.ZID.Bytes)
	o.scoutDialsMu.Lock()
	defer o.scoutDialsMu.Unlock()
	if _, busy := o.scoutDials[key]; busy {
		return
	}
	if len(o.scoutDials) >= maxScoutDials {
		o.inner.Logger().Debug("too many scouted peers being dialled, peer skipped", "limit", maxScoutDials)
		return
	}
	o.scoutDials[key] = struct{}{}
	o.peerWG.Go(func() {
		o.DialDiscoveredPeer(h)
		if o.inner.RuntimeFor(h.ZID.Bytes) == nil {
			select {
			case <-time.After(time.Duration(o.cfg.Reconnect.MaxMs) * time.Millisecond):
			case <-o.userCloseCtx().Done():
			}
		}
		o.scoutDialsMu.Lock()
		defer o.scoutDialsMu.Unlock()
		delete(o.scoutDials, key)
	})
}

// dialableLocators returns the locators of a HELLO that are worth dialling.
//
// Unix socket locators are not: a HELLO can come from another host, and its
// socket path would name a file on this one. Nor are those of the schemes
// without a working dialer. For udp/ that is not rare, as scout.Run makes up
// such a locator for a HELLO without any.
func dialableLocators(locators []string) []string {
	var out []string
	for _, ep := range locators {
		loc, err := locator.Parse(ep)
		if err != nil {
			continue
		}
		switch loc.Scheme {
		case locator.SchemeUnix, locator.SchemeUDP, locator.SchemeQUIC, locator.SchemeSerial:
			continue
		}
		out = append(out, ep)
	}
	return out
}

// DialDiscoveredPeer tries each dialable locator in order, stopping on
// the first successful handshake. Failures are logged at Debug since
// scouting can produce noisy "down peer" results.
func (o *Orchestrator) DialDiscoveredPeer(h scout.Hello) {
	closeCtx := o.userCloseCtx()
	for _, ep := range dialableLocators(h.Locators) {
		select {
		case <-closeCtx.Done():
			return
		default:
		}
		// Bail out if a parallel direction (incoming connection or another
		// HELLO) already established the runtime.
		if o.inner.RuntimeFor(h.ZID.Bytes) != nil {
			return
		}
		ctx, cancel := o.dialContext(o.dialWindow())
		_, err := o.dialOneAndRun(ctx, ep, h.ZID)
		cancel()
		if err == nil {
			return
		}
		o.inner.Logger().Debug("scout-driven dial failed", "endpoint", ep, "err", err)
	}
}
