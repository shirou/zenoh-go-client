// Package orchestrator owns the links of a session: it dials, accepts
// and handshakes them, starts a session.Runtime on each, replays local
// declarations onto fresh links, and redials when a link drops. In client
// mode it keeps one link to the first reachable endpoint; in peer mode it
// binds listeners, keeps a dial loop per connect endpoint or oneOf group,
// joins UDP multicast groups, and dials peers found by scouting or gossip.
package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/scout"
	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/session/handshake"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// Config is everything the orchestrator needs from the public
// configuration, already validated and converted.
type Config struct {
	// Peer selects peer mode; otherwise the session is a client.
	Peer bool
	// ZID and WhatAmI identify this session in handshakes and JOINs.
	ZID     wire.ZenohID
	WhatAmI wire.WhatAmI
	// Endpoints are the connect endpoints. In client mode the first
	// reachable one is used; in peer mode each gets its own dial loop,
	// and udp/ endpoints with a multicast address join that group.
	Endpoints []string
	// OneOfEndpoints are groups of alternative endpoints, most preferred
	// first. In peer mode each group gets one dial loop, which keeps one
	// link. Unused in client mode.
	OneOfEndpoints [][]string
	// ListenEndpoints are bound in peer mode.
	ListenEndpoints []string
	// Link is handed to every dial and listen (TLS material already
	// loaded).
	Link link.LinkConfig
	// Protocols are the schemes a discovered node may be dialled with; nil
	// allows all. The caller has checked the configured endpoints.
	Protocols []locator.Scheme
	// UsrPwd authenticates handshakes; nil when it is off.
	UsrPwd *handshake.UsrPwd
	// Compression offers or accepts LZ4 batch compression.
	Compression bool
	// Reconnect paces redials.
	Reconnect session.ReconnectConfig
	// MulticastTTL is the hop limit of the UDP multicast links.
	MulticastTTL int
	// MulticastQoS enables the QoS lanes on the UDP multicast links.
	MulticastQoS bool
	// Scout, when non-nil, runs scouting in peer mode and dials the
	// peers it finds. Its Timeout should be negative so scouting runs
	// until Close, and Repeat set so that a peer whose link is lost, or
	// that could not be dialled, is dialled again.
	Scout *scout.Options
	// AnswerScouting makes a peer answer the scouting of others on the
	// multicast group of Scout, which must be set.
	AnswerScouting bool
	// AutoconnectMask selects which scouted nodes to dial: bit
	// 1<<WhatAmI set means dial nodes of that role. With no bit set the
	// peer sends no SCOUT, but still answers those of others if
	// AnswerScouting is set.
	AutoconnectMask uint8
	// Gossip makes a peer tell the routers and peers it is linked to about
	// each other, and listen to what they tell.
	Gossip bool
	// GossipAutoconnectMask is AutoconnectMask for the nodes known from
	// gossip.
	GossipAutoconnectMask uint8
}

// closeDrainTimeout bounds how long Close waits for each runtime to flush
// pending outbound items before tearing the link down. A misbehaving link
// or a sustained sender can keep the writer busy past this deadline; we
// then fall back to the fast-stop path so Close itself can never hang.
const closeDrainTimeout = 2 * time.Second

// handshakeTimeout bounds an INIT/OPEN handshake that has no caller-owned
// deadline: the responder side on accepted links, and the initiator side
// of background dial attempts. Matches zenoh-rust's default
// transport.unicast.accept_timeout.
const handshakeTimeout = 10 * time.Second

// datagramHandshakeTimeout bounds the handshake of a client on a datagram link
// when it has other endpoints to try.
const datagramHandshakeTimeout = 3 * time.Second

// Orchestrator runs the link lifecycle of one session.
type Orchestrator struct {
	cfg   Config
	inner *session.Session
	// done is closed when the reconnect loop (client mode) or the peer
	// supervisor (peer mode) has exited.
	done chan struct{}

	// curRuntime is the reconnect loop's view of the live client
	// runtime, swapped atomically so readers stay lock-free. The inner
	// session's runtime registry is the authoritative multi-Runtime
	// store for peer mode; in client mode this pointer mirrors the
	// singleton entry of that map.
	curRuntime atomic.Pointer[session.Runtime]

	// userCtx is a context derived from UserCloseCh, lazily built and
	// cached. Used by dialContext to cancel in-flight dials and
	// handshakes on Close.
	userCtxOnce sync.Once
	userCtx     context.Context

	// peerWG tracks dial loops (per endpoint or oneOf group) + accept
	// loops + per-runtime watcher goroutines spawned in peer mode. Close
	// awaits them.
	peerWG sync.WaitGroup
	// peerInstallMu serialises startRuntimeForPeer's "check existing →
	// register" sequence so the canonical-link tiebreak observes a stable
	// registry. Without it, two concurrent mutual-dial handshakes can
	// both see no existing entry and overwrite each other, leaving the
	// non-canonical link installed and triggering a teardown cascade.
	peerInstallMu sync.Mutex
	// listeners is the list of bound link.Listener instances in peer
	// mode. Close iterates them.
	listenersMu sync.Mutex
	listeners   []link.Listener

	// gossip is nil unless Config.Gossip is set.
	gossip *gossip

	// scoutDials holds the ZIDs of the scouted or gossiped nodes that are
	// being dialled, or that could not be reached a moment ago.
	scoutDialsMu sync.Mutex
	scoutDials   map[string]struct{}
}

// Start brings the session's links up. In client mode it dials the first
// reachable endpoint and completes the handshake before returning, bounded
// by ctx; in peer mode it binds every listen endpoint and starts the
// dial loops, which retry in the background. On error the listeners
// bound so far are closed; closing inner is left to the caller.
func Start(ctx context.Context, inner *session.Session, cfg Config) (*Orchestrator, error) {
	o := &Orchestrator{
		cfg:   cfg,
		inner: inner,
		done:  make(chan struct{}),

		scoutDials: make(map[string]struct{}),
	}
	if cfg.Peer {
		if err := o.openPeer(ctx); err != nil {
			return nil, err
		}
		go o.runPeerSupervisor()
		return o, nil
	}

	rt, err := o.dialAndRun(ctx, false)
	if err != nil {
		return nil, err
	}
	o.installRuntime(rt)

	go o.runReconnectLoop()
	return o, nil
}

// Close sends a best-effort CLOSE to every peer, closes the inner session
// so nothing redials, gives each runtime closeDrainTimeout to flush its
// pending outbound items (including the farewell CLOSE), closes every
// listener and multicast runtime, and waits for all goroutines to finish.
// So a fire-and-forget Put immediately followed by Close still reaches
// the peer.
func (o *Orchestrator) Close() {
	o.inner.BroadcastFarewellClose()
	_ = o.inner.Close()
	o.inner.ForEachRuntime(func(_ []byte, rt *session.Runtime) {
		rt.GracefulShutdown(closeDrainTimeout)
	})
	o.closeAllListeners()
	o.inner.CloseMulticastRuntimes()
	<-o.done
	// Losing a link ends the Gets that wait for that peer. One that waits
	// only for this session's own queryables would otherwise stay open.
	o.inner.CancelQueries()
}

// CurrentRuntime returns the currently-live Runtime, or nil if there is
// no active link (session closed, or the reconnect loop between
// Runtimes). In peer mode there may be multiple live Runtimes — this
// returns the most recently installed one; callers that need every peer
// should use the inner session's SnapshotRuntimes.
func (o *Orchestrator) CurrentRuntime() *session.Runtime {
	return o.curRuntime.Load()
}

// installRuntime registers rt in the inner Session's runtime registry and
// updates curRuntime so the hot path picks it up. If the session has been
// closed in the meantime, it shuts rt down as Close does.
func (o *Orchestrator) installRuntime(rt *session.Runtime) {
	if rt == nil {
		return
	}
	// In this order a connection listener finds rt as the current one.
	o.curRuntime.Store(rt)
	o.inner.RegisterRuntime(rt.PeerZIDBytes(), rt)
	if o.inner.IsClosed() {
		// Close may have shut the registered runtimes down before this one
		// was among them, and it waits for all of them.
		rt.GracefulShutdown(closeDrainTimeout)
	}
}

// uninstallRuntime is the inverse of installRuntime; called when a runtime
// finishes tearing down so the registry no longer references it.
func (o *Orchestrator) uninstallRuntime(rt *session.Runtime) {
	if rt == nil {
		return
	}
	// In this order a connection listener no longer finds rt.
	o.curRuntime.CompareAndSwap(rt, nil)
	o.inner.UnregisterRuntime(rt.PeerZIDBytes(), rt)
}

// closeAllListeners closes every link.Listener openPeer bound.
// Idempotent.
func (o *Orchestrator) closeAllListeners() {
	o.listenersMu.Lock()
	lns := o.listeners
	o.listeners = nil
	o.listenersMu.Unlock()
	for _, ln := range lns {
		_ = ln.Close()
	}
}

// handshakeConfig is the handshake configuration of this session, used
// on either side.
func (o *Orchestrator) handshakeConfig() handshake.Config {
	hcfg := handshake.DefaultConfig()
	hcfg.ZID = o.cfg.ZID
	hcfg.WhatAmI = o.cfg.WhatAmI
	hcfg.UsrPwd = o.cfg.UsrPwd
	hcfg.EnableCompression = o.cfg.Compression
	return hcfg
}

// dialAndRun dials, handshakes, and starts a fresh Runtime. Used both for
// Start and for each reconnect attempt.
//
// With ownHandshakeBudget false, ctx bounds the handshake too, so the
// caller-owned deadline of Start covers the whole call. Reconnect
// attempts pass true so the dial window does not cut the handshake short
// (see runInitiatorHandshake).
func (o *Orchestrator) dialAndRun(ctx context.Context, ownHandshakeBudget bool) (*session.Runtime, error) {
	lnk, result, err := o.dialAndHandshake(ctx, o.cfg.Endpoints, ownHandshakeBudget)
	if err != nil {
		return nil, err
	}
	rt, err := o.inner.Run(session.RunConfig{
		Link:     lnk,
		Result:   result,
		Dispatch: o.inner.NetworkDispatcherForPeer,
	})
	if err != nil {
		session.CloseLink(lnk, result)
		return nil, fmt.Errorf("run: %w", err)
	}
	return rt, nil
}

// dialAndHandshake tries endpoints in order up to the first that can be
// dialled, and completes the handshake with it. Dialing a datagram link says
// nothing about the peer, so there a failed handshake also leads to the next
// endpoint.
func (o *Orchestrator) dialAndHandshake(ctx context.Context, endpoints []string, ownHandshakeBudget bool) (link.Link, *handshake.Result, error) {
	lnk, tried, err := link.DialFirst(ctx, endpoints, o.linkConfig(ownHandshakeBudget))
	if err != nil {
		return nil, nil, fmt.Errorf("dial: %w", err)
	}
	if err := o.inner.BeginHandshake(); err != nil {
		_ = lnk.Close()
		return nil, nil, err
	}
	rest := endpoints[tried:]
	if !link.IsDatagram(lnk) || len(rest) == 0 {
		result, err := o.runInitiatorHandshake(ctx, ownHandshakeBudget, lnk, o.handshakeConfig())
		if err != nil {
			_ = lnk.Close()
			return nil, nil, fmt.Errorf("handshake: %w", err)
		}
		return lnk, result, nil
	}

	hsParent := ctx
	if ownHandshakeBudget {
		hsParent = o.userCloseCtx()
	}
	hsCtx, cancel := context.WithTimeout(hsParent, datagramHandshakeTimeout)
	defer cancel()
	result, err := o.runInitiatorHandshake(hsCtx, false, lnk, o.handshakeConfig())
	if err == nil {
		return lnk, result, nil
	}
	_ = lnk.Close()
	failed := fmt.Errorf("handshake with %s: %w", lnk.RemoteLocator(), err)
	if ownHandshakeBudget {
		// The handshake may have outlasted the dial window.
		var cancel context.CancelFunc
		ctx, cancel = o.dialContext(o.dialWindow())
		defer cancel()
	}
	o.inner.Logger().Info("trying the next endpoint", "err", failed)
	lnk, result, err = o.dialAndHandshake(ctx, rest, ownHandshakeBudget)
	if err != nil {
		return nil, nil, errors.Join(failed, err)
	}
	return lnk, result, nil
}

// runReconnectLoop watches the current Runtime for completion. On
// user-initiated close it exits; otherwise it enters Reconnecting, dials
// with backoff, and, on success, swaps in a fresh Runtime and replays
// every live entity.
func (o *Orchestrator) runReconnectLoop() {
	defer close(o.done)
	logger := o.inner.Logger()

	for {
		rt := o.curRuntime.Load()
		if rt == nil {
			return
		}
		// Wait for the current runtime to finish tearing down.
		<-rt.Done()
		o.uninstallRuntime(rt)

		// User Close? Stop here.
		select {
		case <-o.inner.UserCloseCh():
			return
		default:
		}

		if err := o.inner.EnterReconnecting(); err != nil {
			// State is Closed already — exit.
			return
		}
		logger.Info("link lost, reconnecting", "endpoints", o.cfg.Endpoints)

		newRt, ok := o.reconnectWithBackoff()
		if !ok {
			return
		}

		o.installRuntime(newRt)

		if err := o.replayEntities(); err != nil {
			logger.Warn("reconnect: entity replay failed", "err", err)
		}
		logger.Info("reconnected")
	}
}

// replayEntities re-emits D_SUBSCRIBER / D_QUERYABLE / D_TOKEN /
// INTEREST for every entity that was live when the link dropped, on the
// freshly installed client runtime.
func (o *Orchestrator) replayEntities() error {
	rt := o.CurrentRuntime()
	if rt == nil {
		return session.ErrNoTransport
	}
	o.inner.ResetInboundTokens()
	// Matching counts/flags are tied to the old router's INTEREST snapshot;
	// clear them so the fresh link's snapshot-complete re-delivers the
	// correct state. Listeners survive the reset.
	o.inner.ResetMatching(rt)
	return o.inner.ReplayTo(rt)
}

// reconnectWithBackoff retries dialAndRun until success, user close, or
// the state is no longer Reconnecting. Returns (nil, false) on give-up.
func (o *Orchestrator) reconnectWithBackoff() (*session.Runtime, bool) {
	b := session.NewBackoff(o.cfg.Reconnect)
	logger := o.inner.Logger()
	for {
		select {
		case <-o.inner.UserCloseCh():
			return nil, false
		default:
		}

		// Each dial attempt is bounded by the backoff MaxMs window AND
		// cancelled immediately if the user calls Close — otherwise a
		// blocking dial could delay shutdown up to MaxMs. The handshake
		// gets its own budget so a small ReconnectMax cannot starve it.
		attemptCtx, cancel := o.dialContext(o.dialWindow())
		rt, err := o.dialAndRun(attemptCtx, true)
		cancel()
		if err == nil {
			return rt, true
		}
		logger.Debug("reconnect attempt failed", "err", err)

		wait := b.Next()
		select {
		case <-time.After(wait):
		case <-o.inner.UserCloseCh():
			return nil, false
		}
	}
}

// dialWindow bounds one background dial attempt: the backoff MaxMs.
func (o *Orchestrator) dialWindow() time.Duration {
	return time.Duration(o.cfg.Reconnect.MaxMs) * time.Millisecond
}

// runInitiatorHandshake runs the initiator handshake on link. With
// ownBudget false it is bounded by ctx; with ownBudget true it instead
// gets a fresh handshakeTimeout budget that is also cancelled on Close.
// Background dial loops bound the dial by the backoff window, which can
// be far shorter than a slow link's handshake round trips, so they use
// the separate budget.
func (o *Orchestrator) runInitiatorHandshake(ctx context.Context, ownBudget bool, lnk link.Link, cfg handshake.Config) (*handshake.Result, error) {
	if ownBudget {
		var cancel context.CancelFunc
		ctx, cancel = o.dialContext(handshakeTimeout)
		defer cancel()
	}
	return handshake.DoInitiator(ctx, lnk, cfg)
}

// linkConfig returns the transport configuration for one dial. With
// ownHandshakeBudget a TLS or WebSocket handshake gets handshakeTimeout of
// its own, as the zenoh handshake does, instead of whatever the dial window
// has left.
func (o *Orchestrator) linkConfig(ownHandshakeBudget bool) link.LinkConfig {
	cfg := o.cfg.Link
	if ownHandshakeBudget {
		cfg.NewHandshakeContext = func() (context.Context, context.CancelFunc) {
			return o.dialContext(handshakeTimeout)
		}
	}
	return cfg
}

// dialContext returns a context bounded by timeout and cancelled on user
// Close. It bounds outbound dial attempts and handshakes on either side
// alike. The returned cancel must be called on success to
// release the AfterFunc watcher.
func (o *Orchestrator) dialContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	// context.AfterFunc fires cancel when userCloseCtx is Done OR
	// produces a stop func to cancel the wait before it fires. Cheaper
	// and simpler than a dedicated watcher goroutine.
	stop := context.AfterFunc(o.userCloseCtx(), cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// userCloseCtx returns a context cancelled when the inner session is
// closed. Lazily constructed once and cached for the session's lifetime.
func (o *Orchestrator) userCloseCtx() context.Context {
	o.userCtxOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		o.userCtx = ctx
		go func() {
			<-o.inner.UserCloseCh()
			cancel()
		}()
	})
	return o.userCtx
}
