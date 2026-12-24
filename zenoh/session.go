package zenoh

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	intkeyexpr "github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/scout"
	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/session/orchestrator"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// Session is a client's connection to a router or peer, or a peer's
// connections to other nodes. Session values are safe for concurrent use.
//
// A Session survives transient link failures: when the current link drops
// without Close having been called, it dials the configured endpoints again
// with exponential backoff and, on success, restores every live declaration
// (subscribers, queryables, liveliness tokens) on the new link.
//
// Without a link, a client's calls that send to other nodes return
// ErrSessionNotReady rather than blocking. In peer mode they succeed and
// reach nobody, since a peer may have no other node to talk to.
type Session struct {
	cfg    Config
	inner  *session.Session
	orch   *orchestrator.Orchestrator
	zid    Id
	closed atomic.Bool

	// lastTimestamp is the NTP64 time NewTimestamp returned last.
	lastTimestamp atomic.Uint64

	// mark tells the keys this session declared from those of others.
	mark *sessionMark
}

// checkUsable returns ErrSessionClosed if the session is closed, and
// ErrInvalidKeyExpr if keyExpr is the zero value.
func (s *Session) checkUsable(keyExpr KeyExpr) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	if keyExpr.IsZero() {
		return ErrInvalidKeyExpr
	}
	return nil
}

// Open dials the first reachable endpoint in cfg.Endpoints, then
// cfg.OneOfEndpoints, and returns once the session with the remote node is
// established. The returned Session survives later link failures; see Session.
//
// ctx bounds both the dial and the handshake, so a router that accepts the
// TCP connection but never answers makes Open fail once ctx is done.
//
// In peer mode (cfg.Mode == ModePeer) Open returns once every listen endpoint
// is bound. It connects to each endpoint and to each group of
// cfg.OneOfEndpoints in the background, and retries until that succeeds. A
// udp/ endpoint with a multicast address is a group instead, which Open joins
// once: a failure is only logged.
func Open(ctx context.Context, cfg Config) (*Session, error) {
	if cfg.Mode == ModeRouter {
		return nil, fmt.Errorf("zenoh.Open: router mode is not yet implemented")
	}
	hasConnect := len(cfg.connectLocators()) > 0
	if cfg.Mode == ModeClient && !hasConnect {
		return nil, fmt.Errorf("zenoh.Open: no connect endpoints (set Config.Endpoints or Config.OneOfEndpoints)")
	}
	if cfg.Mode == ModePeer && !hasConnect && len(cfg.ListenEndpoints) == 0 {
		return nil, fmt.Errorf("zenoh.Open: peer mode requires connect or listen endpoints")
	}

	zid, err := resolveZID(cfg.ZID)
	if err != nil {
		return nil, err
	}
	if err := validateNamespace(cfg.Namespace); err != nil {
		return nil, err
	}
	protocols, err := cfg.allowedSchemes()
	if err != nil {
		return nil, err
	}
	linkCfg, err := buildLinkConfig(cfg)
	if err != nil {
		return nil, err
	}
	usrpwd, err := buildUsrPwd(cfg.Auth.UsrPwd)
	if err != nil {
		return nil, err
	}
	// usrpwd holds what handshakes need. Dropping the password from the
	// stored Config keeps it out of a formatted *Session, whose unexported
	// cfg field fmt prints without calling UsrPwdConfig.String.
	cfg.Auth.UsrPwd.Password = ""

	s := &Session{cfg: cfg, zid: zid, mark: new(sessionMark)}
	innerOpts := []session.Option{session.WithNamespace(cfg.Namespace), session.WithStampFunc(s.stamp)}
	if cfg.Mode == ModePeer {
		innerOpts = append(innerOpts, session.WithMultiRuntime())
	}
	inner := session.New(innerOpts...)
	s.inner = inner

	// The endpoints are copied: a reconnect must not use one that the caller
	// changed after allowedSchemes checked it.
	ocfg := orchestrator.Config{
		Peer:            cfg.Mode == ModePeer,
		ZID:             zid.toWireID(),
		WhatAmI:         wire.WhatAmI(cfg.Mode.AsWhatAmI()),
		ListenEndpoints: slices.Clone(cfg.ListenEndpoints),
		Link:            linkCfg,
		Protocols:       protocols,
		UsrPwd:          usrpwd,
		Compression:     cfg.Compression,
		Reconnect:       reconnectConfigFromUser(cfg),
		MulticastTTL:    cfg.Scouting.MulticastTTL,
		MulticastQoS:    cfg.MulticastQoS,
	}
	if cfg.Mode == ModePeer {
		ocfg.Endpoints = slices.Clone(cfg.Endpoints)
		for _, group := range cfg.OneOfEndpoints {
			ocfg.OneOfEndpoints = append(ocfg.OneOfEndpoints, slices.Clone(group))
		}
	} else {
		// A client has one link in any case, so groups make no difference.
		ocfg.Endpoints = cfg.connectLocators()
	}
	if cfg.Mode == ModePeer && cfg.Scouting.MulticastMode != MulticastOff {
		ocfg.Scout, ocfg.AutoconnectMask = peerScoutConfig(cfg, zid, inner.Logger())
		ocfg.AnswerScouting = !cfg.Scouting.DisableReplies
	}
	if g := cfg.Scouting.Gossip; cfg.Mode == ModePeer && !g.Disabled {
		ocfg.Gossip = true
		if mask := g.AutoconnectMask; mask != 0 {
			ocfg.GossipAutoconnectMask = uint8(mask)
		} else {
			ocfg.GossipAutoconnectMask = uint8(WhatDefault)
		}
		if g.DisableAutoconnect {
			ocfg.GossipAutoconnectMask = 0
		}
	}
	orch, err := orchestrator.Start(ctx, inner, ocfg)
	if err != nil {
		_ = inner.Close()
		return nil, err
	}
	s.orch = orch
	return s, nil
}

// peerScoutConfig builds the scouting a peer runs until Close, and the
// mask of the roles it dials. The mask defaults to WhatDefault
// (router|peer) when unset, and is 0 with DisableAutoconnect. A scouting
// setup error is logged and turns scouting off.
func peerScoutConfig(cfg Config, zid Id, logger *slog.Logger) (*scout.Options, uint8) {
	mask := cfg.AutoconnectMask
	if mask == 0 || cfg.DisableAutoconnect {
		mask = WhatDefault
	}
	opts, err := buildScoutOptions(cfg, &ScoutOptions{What: mask})
	if err != nil {
		logger.Warn("scout setup failed", "err", err)
		return nil, 0
	}
	// Disable the implicit timeout — peer-mode scouting runs until Close.
	opts.Timeout = -1
	// A peer whose link was lost must be dialled again when it answers.
	opts.Repeat = true
	opts.ZID = zid.toWireID()
	// buildScoutOptions fills in the udp/ connect endpoints, which a peer
	// dials or joins rather than asks for a HELLO.
	opts.UnicastAddresses = nil
	if cfg.DisableAutoconnect {
		// The options are still needed to answer the scouting of others.
		mask = 0
	}
	return &opts, uint8(mask)
}

// Close ends the session: it closes every link and listener, and waits for all
// of the session's own goroutines to finish.
//
// Messages still queued get a short grace period to be sent, so a Put or
// Delete immediately followed by Close normally reaches the other side. There
// is no such period on a multicast group, where they may be lost.
func (s *Session) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.orch.Close()
	s.inner.CloseConnections()
	return nil
}

// MulticastPeers returns the ZenohIDs of every peer currently visible
// on a multicast group this session participates in.
func (s *Session) MulticastPeers() []Id {
	var out []Id
	for _, rt := range s.inner.SnapshotMulticastRuntimes() {
		for _, e := range rt.Table().Snapshot() {
			out = append(out, idFromWireID(e.ZID))
		}
	}
	return out
}

// IsClosed reports whether Close has been called.
func (s *Session) IsClosed() bool { return s.closed.Load() }

// ZId returns the session's local ZenohID.
func (s *Session) ZId() Id { return s.zid }

// PeersZId returns the ZenohIDs of the peers the session has a link to. For
// those on a multicast group see MulticastPeers.
func (s *Session) PeersZId() []Id { return s.peerIDsByRole(wire.WhatAmIPeer) }

// RoutersZId returns the ZenohIDs of every currently-connected router.
// In client mode this is at most one.
func (s *Session) RoutersZId() []Id { return s.peerIDsByRole(wire.WhatAmIRouter) }

func (s *Session) peerIDsByRole(role wire.WhatAmI) []Id {
	var out []Id
	s.inner.ForEachRuntime(func(_ []byte, rt *session.Runtime) {
		if rt.Result == nil {
			return
		}
		if rt.Result.PeerWhatAmI == role {
			out = append(out, idFromWireID(rt.Result.PeerZID))
		}
	})
	return out
}

// snapshotRuntime returns the currently-live Runtime or nil if there is
// no active link (session closed, or the reconnect loop between Runtimes).
// In peer mode it is the most recently installed of possibly several.
func (s *Session) snapshotRuntime() *session.Runtime {
	return s.orch.CurrentRuntime()
}

// snapshotAllRuntimes returns every currently-live Runtime. Empty in
// client mode while the link is down; in peer mode includes every
// established remote peer.
func (s *Session) snapshotAllRuntimes() []*session.Runtime {
	return s.inner.SnapshotRuntimes()
}

// validateNamespace checks that ns is "" or a key without wildcards.
func validateNamespace(ns string) error {
	if ns == "" {
		return nil
	}
	if _, err := intkeyexpr.New(ns); err != nil {
		return fmt.Errorf("zenoh.Open: invalid namespace %q: %w", ns, err)
	}
	if strings.Contains(ns, "*") {
		return fmt.Errorf("zenoh.Open: namespace %q contains a wildcard", ns)
	}
	return nil
}

// resolveZID parses hex or falls back to a fresh random ID.
func resolveZID(hexStr string) (Id, error) {
	if hexStr == "" {
		return idFromWireID(wire.RandomZenohID()), nil
	}
	return NewIdFromHex(hexStr)
}

// internalKeyExpr returns the internal/keyexpr value for wire encoding / matching.
func (k KeyExpr) internalKeyExpr() intkeyexpr.KeyExpr { return k.inner }

// reconnectConfigFromUser overlays any non-zero user-supplied Config
// timing onto the Rust-compatible defaults.
func reconnectConfigFromUser(cfg Config) session.ReconnectConfig {
	c := session.DefaultReconnectConfig()
	if cfg.ReconnectInitial > 0 {
		c.InitialMs = uint64(cfg.ReconnectInitial / time.Millisecond)
	}
	if cfg.ReconnectMax > 0 {
		c.MaxMs = uint64(cfg.ReconnectMax / time.Millisecond)
	}
	if cfg.ReconnectFactor > 0 {
		c.IncreaseFactor = cfg.ReconnectFactor
	}
	return c
}
