package orchestrator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/scout"
	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/session/handshake"
	"github.com/shirou/zenoh-go-client/internal/session/mcast"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// openPeer brings up listeners and outbound dial loops in peer mode.
// Listeners are bound synchronously so the session is guaranteed to be
// reachable when Start returns; outbound dials retry in the background.
//
// Endpoints are parse-validated up front so a malformed entry fails Start
// immediately rather than feeding an infinite log-spam retry loop.
func (o *Orchestrator) openPeer(ctx context.Context) error {
	udpEndpoints, unicastEndpoints, err := splitMulticastEndpoints(o.cfg.Endpoints)
	if err != nil {
		return fmt.Errorf("connect endpoint: %w", err)
	}
	for _, group := range o.cfg.OneOfEndpoints {
		if err := validateEndpointsParse(group); err != nil {
			return fmt.Errorf("connect endpoint: %w", err)
		}
	}
	if err := validateEndpointsParse(o.cfg.ListenEndpoints); err != nil {
		return fmt.Errorf("listen endpoint: %w", err)
	}

	for _, ep := range o.cfg.ListenEndpoints {
		ln, err := o.bindListener(ctx, ep)
		if err != nil {
			o.closeAllListeners()
			return fmt.Errorf("listen %q: %w", ep, err)
		}
		o.listenersMu.Lock()
		o.listeners = append(o.listeners, ln)
		o.listenersMu.Unlock()
		o.peerWG.Go(func() { o.runAcceptLoop(ln) })
	}
	for _, ep := range unicastEndpoints {
		o.peerWG.Go(func() { o.runOutboundLoop([]string{ep}) })
	}
	for _, group := range o.cfg.OneOfEndpoints {
		if len(group) > 0 {
			o.peerWG.Go(func() { o.runOutboundLoop(group) })
		}
	}
	for _, ep := range udpEndpoints {
		if err := o.startMulticastEndpoint(ep); err != nil {
			o.inner.Logger().Warn("multicast peer endpoint failed", "endpoint", ep, "err", err)
		}
	}
	if o.cfg.Scout != nil {
		if o.cfg.AnswerScouting {
			o.startScoutResponder()
		}
		if o.cfg.AutoconnectMask != 0 {
			o.peerWG.Go(o.runScoutDiscovery)
		}
	}
	return nil
}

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

// splitMulticastEndpoints partitions Endpoints into UDP (multicast peer
// transports) and everything else (unicast). A parse failure is surfaced
// as an error so the caller can fail Start instead of letting the bad
// endpoint loop forever in runOutboundLoop.
func splitMulticastEndpoints(eps []string) (udp, unicast []string, err error) {
	for _, ep := range eps {
		loc, perr := locator.Parse(ep)
		if perr != nil {
			return nil, nil, fmt.Errorf("invalid endpoint %q: %w", ep, perr)
		}
		if loc.Scheme == locator.SchemeUDP {
			udp = append(udp, ep)
		} else {
			unicast = append(unicast, ep)
		}
	}
	return udp, unicast, nil
}

// validateEndpointsParse checks every entry parses as a locator. Used for
// listen endpoints and oneOf groups; the other connect endpoints are
// covered by splitMulticastEndpoints.
func validateEndpointsParse(eps []string) error {
	for _, ep := range eps {
		if _, err := locator.Parse(ep); err != nil {
			return fmt.Errorf("invalid endpoint %q: %w", ep, err)
		}
	}
	return nil
}

// startMulticastEndpoint dials the given multicast group locator and
// starts a mcast.Runtime against it. The runtime carries both the
// JOIN-based discovery and the bidirectional FRAME / FRAGMENT data
// path, so peers reachable only via this multicast group can exchange
// PUSH and DECLARE traffic without a unicast peer or zenohd in the
// middle.
func (o *Orchestrator) startMulticastEndpoint(endpoint string) error {
	loc, err := locator.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("parse %q: %w", endpoint, err)
	}
	lnk, err := link.DialMulticastUDP(loc, link.MulticastDialOpts{
		Interface: nil,
		TTL:       o.cfg.MulticastTTL,
		// LoopbackDisabled is intentionally left false. Setting
		// IP_MULTICAST_LOOP=0 on Linux/WSL2 silently drops our outbound
		// multicast for *every* listener including peers on other
		// hosts, not just our own listen socket. Self-loopback
		// filtering is handled at the JOIN/FRAME layer via the
		// self-ZID guard in handleDatagram, which is already covered
		// by TestMulticastSelfFilterLoopback.
	})
	if err != nil {
		return fmt.Errorf("dial multicast %q: %w", endpoint, err)
	}
	// OnPeerJoin replays our local DECLAREs to the new peer through
	// this multicast runtime so the freshly-arrived peer learns about
	// our existing entities without waiting for us to declare anything
	// else. The runtime is passed alongside the entry, eliminating the
	// "first JOIN arrives before we've stored the runtime pointer
	// externally" race that a captured-pointer pattern would have.
	cfg := mcast.Config{
		Link:        lnk,
		ZID:         o.cfg.ZID,
		WhatAmI:     o.cfg.WhatAmI,
		LeaseMillis: 10000,
		BatchSize:   uint16(link.MulticastBatchSize),
		QoS:         o.cfg.MulticastQoS,
		Logger:      o.inner.Logger(),
		OnPeerGone: func(mrt *mcast.Runtime, e *mcast.PeerEntry) {
			// Under the lock, as when a link closes: a unicast link that
			// comes up now brings declarations that must not be forgotten.
			o.peerInstallMu.Lock()
			defer o.peerInstallMu.Unlock()
			o.inner.MulticastPeerDown(mrt, e)
		},
		OnPeerJoin: func(mrt *mcast.Runtime, e *mcast.PeerEntry) {
			o.inner.MulticastPeerUp(mrt, e)
			// Off the JOIN reader goroutine: replay can do many
			// enqueues, and we don't want to block JOIN processing.
			o.peerWG.Go(func() {
				if err := o.inner.ReplayTo(mrt); err != nil {
					o.inner.Logger().Debug("multicast: replay to new peer failed", "err", err)
				}
			})
		},
	}
	rt, err := o.inner.StartMulticastPeer(cfg)
	if err != nil {
		_ = lnk.Close()
		return err
	}
	o.inner.AddMulticastRuntime(rt)
	// When the user closes the session, master ctx → cancel → runtime
	// observes via its own ctx. Tie that here so peerWG.Wait blocks until
	// the runtime exits.
	closeCtx := o.userCloseCtx()
	o.peerWG.Go(func() {
		<-closeCtx.Done()
		_ = rt.Close()
	})
	return nil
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

// runPeerSupervisor waits for every spawned goroutine to exit and closes
// o.done. Mirrors runReconnectLoop's role of fronting Close().
func (o *Orchestrator) runPeerSupervisor() {
	defer close(o.done)
	o.peerWG.Wait()
}

// bindListener resolves an endpoint string into a link.Listener.
// Errors out with a clear message if the scheme has no listener factory.
func (o *Orchestrator) bindListener(ctx context.Context, endpoint string) (link.Listener, error) {
	loc, err := locator.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	factory := link.ListenerFactoryFor(loc.Scheme)
	if factory == nil {
		return nil, fmt.Errorf("no listener factory for scheme %q", loc.Scheme)
	}
	return factory.Listen(ctx, loc, o.cfg.Link)
}

// runAcceptLoop accepts incoming connections until the listener closes
// or the user closes the session. Each successful accept is handed off
// to a goroutine that runs the responder handshake.
func (o *Orchestrator) runAcceptLoop(ln link.Listener) {
	logger := o.inner.Logger()
	closeCtx := o.userCloseCtx()
	for {
		lnk, err := ln.Accept(closeCtx)
		if err != nil {
			if errors.Is(err, link.ErrListenerClosed) || errors.Is(err, context.Canceled) {
				return
			}
			// Transient accept errors: log and back off briefly.
			logger.Debug("accept failed", "err", err)
			select {
			case <-time.After(50 * time.Millisecond):
			case <-closeCtx.Done():
				return
			}
			continue
		}
		o.peerWG.Go(func() { o.handleAccepted(lnk) })
	}
}

// handleAccepted runs the responder handshake on link and installs the
// resulting Runtime. On any failure the link is closed and we return so
// the accept loop can take the next one.
func (o *Orchestrator) handleAccepted(lnk link.Link) {
	if err := o.inner.BeginHandshake(); err != nil {
		_ = lnk.Close()
		return
	}
	// Without a bound, a client that connects and never sends INIT SYN
	// would keep this goroutine (and therefore Close, which waits for
	// peerWG) blocked indefinitely.
	ctx, cancel := o.dialContext(handshakeTimeout)
	result, err := handshake.DoResponder(ctx, lnk, o.handshakeConfig())
	cancel()
	if err != nil {
		// A refused login is worth an operator's attention; other
		// handshake failures are routine noise from probes and restarts.
		if errors.Is(err, handshake.ErrAuthRejected) || errors.Is(err, handshake.ErrAuthMissing) {
			o.inner.Logger().Warn("refused incoming session: user/password authentication failed", "err", err)
		} else {
			o.inner.Logger().Debug("responder handshake failed", "err", err)
		}
		_ = lnk.Close()
		return
	}
	if _, err := o.startRuntimeForPeer(lnk, result, false); err != nil {
		// Only a session closed in the meantime gets here.
		o.inner.Logger().Debug("failed to start an accepted session", "err", err)
	}
}

// runOutboundLoop keeps one link to the first of endpoints that answers,
// until the user closes the session. It backs off only once all of them
// have failed. After a link drop it starts again from the first endpoint,
// so that one stays preferred; a link that is up is never replaced by one
// to a more preferred endpoint.
func (o *Orchestrator) runOutboundLoop(endpoints []string) {
	closeCtx := o.userCloseCtx()
	b := session.NewBackoff(o.cfg.Reconnect)
	for {
		select {
		case <-closeCtx.Done():
			return
		default:
		}
		rt := o.dialFirstAndRun(endpoints)
		if rt == nil {
			wait := b.Next()
			select {
			case <-time.After(wait):
				continue
			case <-closeCtx.Done():
				return
			}
		}
		b = session.NewBackoff(o.cfg.Reconnect) // reset backoff after success
		// Wait until the runtime tears down, then loop and re-dial. The
		// teardown watcher spawned in startRuntimeForPeer owns the actual
		// uninstallRuntime call; this loop only observes Done() to know
		// when to retry the dial.
		//
		// A link replaced by another one to the same peer is not lost.
		// Dialling again would replace that one in turn, and two loops
		// that reach the same peer would never settle.
		for rt != nil {
			<-rt.Done()
			rt = o.successorOf(rt)
		}
		select {
		case <-closeCtx.Done():
			return
		default:
		}
	}
}

// successorOf returns the Runtime that replaced rt, which is done, on the
// link to the same peer, or nil if rt's link was lost. Another loop may
// have linked to the peer again after a loss; that is no reason for this
// one not to start from its first endpoint.
func (o *Orchestrator) successorOf(rt *session.Runtime) *session.Runtime {
	// startRuntimeForPeer holds the lock from shutting the old Runtime down
	// until it has recorded the new one.
	o.peerInstallMu.Lock()
	defer o.peerInstallMu.Unlock()
	return rt.Successor
}

// dialFirstAndRun tries endpoints in order, each with its own dial window
// and handshake budget, and returns the Runtime of the first that
// completes the handshake, or nil if none does.
func (o *Orchestrator) dialFirstAndRun(endpoints []string) *session.Runtime {
	closeCtx := o.userCloseCtx()
	for _, ep := range endpoints {
		if closeCtx.Err() != nil {
			return nil
		}
		ctx, cancel := o.dialContext(o.dialWindow())
		rt, err := o.dialOneAndRun(ctx, ep, wire.ZenohID{})
		cancel()
		if err == nil {
			return rt
		}
		o.inner.Logger().Debug("outbound dial failed", "endpoint", ep, "err", err)
	}
	return nil
}

// dialOneAndRun dials a single endpoint, runs the initiator handshake,
// and installs the runtime via the tiebreak-aware path. ctx bounds the
// dial only; the handshake gets its own budget (see runInitiatorHandshake).
func (o *Orchestrator) dialOneAndRun(ctx context.Context, endpoint string, expectedZID wire.ZenohID) (*session.Runtime, error) {
	lnk, err := link.DialOne(ctx, endpoint, o.linkConfig(true))
	if err != nil {
		return nil, err
	}
	if err := o.inner.BeginHandshake(); err != nil {
		_ = lnk.Close()
		return nil, err
	}
	hcfg := o.handshakeConfig()
	hcfg.ExpectedZID = expectedZID
	result, err := o.runInitiatorHandshake(ctx, true, lnk, hcfg)
	if err != nil {
		_ = lnk.Close()
		return nil, fmt.Errorf("handshake: %w", err)
	}
	return o.startRuntimeForPeer(lnk, result, true)
}

// startRuntimeForPeer wires up the Runtime, applies the duplicate-
// connection tiebreak, registers the survivor, and replays existing
// declarations so the freshly-connected peer learns about them.
//
// isInitiator is true when we dialled the link, false when we accepted
// it. The tiebreak rule keeps the link whose initiator has the
// lexicographically-smaller ZID — both sides reach the same decision
// because each evaluates the same predicate on the same pair.
func (o *Orchestrator) startRuntimeForPeer(lnk link.Link, result *handshake.Result, isInitiator bool) (*session.Runtime, error) {
	myZID := o.cfg.ZID.Bytes
	peerZID := result.PeerZID.Bytes

	// Serialise the canonical-link decision so two concurrent handshakes
	// for the same peer cannot both observe an empty registry and both
	// register. The lock spans Run as well so the loser's link is closed
	// before any rt.Done observer can register an unregister.
	o.peerInstallMu.Lock()
	defer o.peerInstallMu.Unlock()

	newCanonical := isCanonicalLink(myZID, peerZID, isInitiator)
	existing := o.inner.RuntimeFor(peerZID)
	var replaced *session.Runtime
	if newCanonical {
		// Also when its link is closed already: the peer applies the same
		// rule and may have closed it in favour of this one.
		replaced = existing
	}
	if existing != nil {
		select {
		case <-existing.LinkClosed:
			// The peer left and came back before the watcher below
			// noticed. It may have restarted, so what it declared before
			// must be forgotten first.
			<-existing.Done()
			o.uninstallRuntime(existing)
			existing = nil
		default:
		}
	}
	if existing != nil {
		if !newCanonical {
			// Existing wins. Close our link without ever spinning up a
			// runtime — that way the remote side, which kept this link's
			// far end, doesn't see it drop. Hand the surviving runtime
			// back so a dial-loop caller has something to observe via
			// Done() instead of dereferencing nil.
			_ = lnk.Close()
			return existing, nil
		}
		// New connection wins — drop the old one before installing.
		// It is the same peer, so its declarations stay valid.
		existing.Shutdown()
	}

	rt, err := o.inner.Run(session.RunConfig{
		Link:     lnk,
		Result:   result,
		Dispatch: o.inner.NetworkDispatcherForPeer,
	})
	if err != nil {
		_ = lnk.Close()
		return nil, fmt.Errorf("run: %w", err)
	}

	o.installRuntime(rt)
	if replaced != nil {
		replaced.Successor = rt
	}
	if o.inner.IsClosed() {
		// Close may have shut the registered runtimes down before this one
		// was among them, and it waits for all of them.
		rt.Shutdown()
	}
	if err := o.inner.ReplayTo(rt); err != nil {
		o.inner.Logger().Warn("peer-mode replay failed", "err", err)
	}
	// Watch for runtime teardown so accepted / scout-triggered runtimes
	// (which have no surrounding loop to call uninstallRuntime) leave
	// the registry when their Link drops. The outbound dial loop also
	// relies on this; it observes rt.Done() separately to know when to
	// re-dial, but the unregister itself is owned here.
	o.peerWG.Go(func() {
		<-rt.Done()
		// Under the lock, so that a returning peer's declarations are not
		// taken for repeats of the ones that are being forgotten.
		o.peerInstallMu.Lock()
		defer o.peerInstallMu.Unlock()
		o.uninstallRuntime(rt)
	})
	return rt, nil
}

// isCanonicalLink reports whether the link with the given local
// orientation is the survivor when both sides connect simultaneously.
// The rule is: keep the link whose initiator ZID is lexicographically
// smaller. Both ends reach the same answer.
func isCanonicalLink(myZID, peerZID []byte, isInitiator bool) bool {
	myLower := bytes.Compare(myZID, peerZID) < 0
	if isInitiator {
		return myLower
	}
	return !myLower
}
