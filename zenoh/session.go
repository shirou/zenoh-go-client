package zenoh

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	intkeyexpr "github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/scout"
	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/session/orchestrator"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// sessionModeToWire converts the public SessionMode to the wire-level
// WhatAmI used in INIT/OPEN/JOIN handshakes.
func sessionModeToWire(m SessionMode) wire.WhatAmI {
	switch m {
	case ModePeer:
		return wire.WhatAmIPeer
	case ModeRouter:
		return wire.WhatAmIRouter
	default:
		return wire.WhatAmIClient
	}
}

// Session is the client's connection to a zenoh router or peer. Session
// values are safe for concurrent use.
//
// A Session survives transient link failures: when the current link drops
// without Close having been called, an internal orchestrator re-dials the
// configured endpoints with exponential backoff and, on success, replays
// every live declaration (subscribers, queryables, liveliness tokens) on
// the fresh link. Outbound calls made during the gap return
// ErrSessionNotReady rather than blocking.
type Session struct {
	cfg    Config
	inner  *session.Session
	orch   *orchestrator.Orchestrator
	zid    Id
	closed atomic.Bool

	// lastTimestamp is the NTP64 time NewTimestamp returned last.
	lastTimestamp atomic.Uint64
}

// Open dials the first reachable endpoint in cfg.Endpoints, then
// cfg.OneOfEndpoints, completes the INIT/OPEN handshake, and starts the
// session's goroutines. The returned Session remains usable across
// subsequent link failures — the reconnect orchestrator restores declared
// entities automatically.
//
// ctx bounds both the dial and the handshake, so a router that accepts the
// TCP connection but never answers makes Open fail once ctx is done.
//
// In peer mode (cfg.Mode == ModePeer) Open additionally binds every
// listen endpoint and starts an outbound dial loop per connect endpoint
// and per group of cfg.OneOfEndpoints, returning once the listeners are
// bound. Outbound dials retry in the background.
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

	s := &Session{cfg: cfg, zid: zid}
	innerOpts := []session.Option{session.WithNamespace(cfg.Namespace), session.WithStampFunc(s.stamp)}
	if cfg.Mode == ModePeer {
		innerOpts = append(innerOpts, session.WithMultiRuntime())
	}
	inner := session.New(innerOpts...)
	s.inner = inner

	ocfg := orchestrator.Config{
		Peer:            cfg.Mode == ModePeer,
		ZID:             zid.ToWireID(),
		WhatAmI:         sessionModeToWire(cfg.Mode),
		ListenEndpoints: cfg.ListenEndpoints,
		Link:            linkCfg,
		UsrPwd:          usrpwd,
		Compression:     cfg.Compression,
		Reconnect:       reconnectConfigFromUser(cfg),
		MulticastTTL:    cfg.Scouting.MulticastTTL,
		MulticastQoS:    cfg.MulticastQoS,
	}
	if cfg.Mode == ModePeer {
		ocfg.Endpoints = cfg.Endpoints
		for _, group := range cfg.OneOfEndpoints {
			ocfg.OneOfEndpoints = append(ocfg.OneOfEndpoints, group)
		}
	} else {
		// A client has one link in any case, so groups make no difference.
		ocfg.Endpoints = cfg.connectLocators()
	}
	if cfg.Mode == ModePeer && cfg.Scouting.MulticastMode != MulticastOff {
		ocfg.Scout, ocfg.AutoconnectMask = peerScoutConfig(cfg, zid, inner.Logger())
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
// (router|peer) when unset. A scouting setup error is logged and turns
// scouting off.
func peerScoutConfig(cfg Config, zid Id, logger *slog.Logger) (*scout.Options, uint8) {
	mask := cfg.AutoconnectMask
	if mask == 0 {
		mask = WhatDefault
	}
	opts, err := buildScoutOptions(cfg, &ScoutOptions{What: mask})
	if err != nil {
		logger.Warn("scout setup failed", "err", err)
		return nil, 0
	}
	// Disable the implicit timeout — peer-mode scouting runs until Close.
	opts.Timeout = -1
	opts.ZID = zid.ToWireID()
	return &opts, uint8(mask)
}

// Close terminates the session, signalling the reconnect orchestrator to
// stop, sending a best-effort CLOSE to every peer, closing every listener,
// and waiting for all goroutines to finish.
//
// Each runtime is given a short grace period to flush pending outbound
// items (including the farewell CLOSE) before its link is torn down, so a
// fire-and-forget Put / Delete immediately followed by Close still
// reaches the peer.
func (s *Session) Close() error {
	if !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.orch.Close()
	s.inner.CloseConnections()
	return nil
}

// MulticastPeers returns the ZenohIDs of every peer currently visible
// on a multicast group this session participates in. Multicast peer
// mode is discovery-only at the moment; this lets callers inspect the
// peer table without exposing the lower-level mcast.PeerEntry type.
func (s *Session) MulticastPeers() []Id {
	var out []Id
	for _, rt := range s.inner.SnapshotMulticastRuntimes() {
		for _, e := range rt.Table().Snapshot() {
			out = append(out, IdFromWireID(e.ZID))
		}
	}
	return out
}

// IsClosed reports whether Close has been called.
func (s *Session) IsClosed() bool { return s.closed.Load() }

// ZId returns the session's local ZenohID.
func (s *Session) ZId() Id { return s.zid }

// PeersZId returns the ZenohIDs of every currently-connected peer
// session — i.e. remote peers whose handshake advertised Peer. Empty in
// client mode and whenever no live peer Runtime is registered.
func (s *Session) PeersZId() []Id { return s.peerIDsByRole(wire.WhatAmIPeer) }

// RoutersZId returns the ZenohIDs of every currently-connected router.
// In client mode this is at most one router; in peer mode it lists all
// routers a peer has dialled.
func (s *Session) RoutersZId() []Id { return s.peerIDsByRole(wire.WhatAmIRouter) }

func (s *Session) peerIDsByRole(role wire.WhatAmI) []Id {
	var out []Id
	s.inner.ForEachRuntime(func(_ []byte, rt *session.Runtime) {
		if rt.Result == nil {
			return
		}
		if rt.Result.PeerWhatAmI == role {
			out = append(out, IdFromWireID(rt.Result.PeerZID))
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
		return IdFromWireID(wire.RandomZenohID()), nil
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
