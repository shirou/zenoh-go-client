package session

import (
	"log/slog"
	"slices"
	"sync"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/session/mcast"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// Session is the internal state container for a zenoh client session. It
// owns session-scoped state (state machine, ID allocators, entity
// registries) and persists across reconnects. Per-link state — reader /
// writer / keepalive / watchdog goroutines, the outbound queue, sequence
// numbers — lives on Runtime (see run.go). A single Session can host
// multiple Runtimes over its lifetime via Run() + reconnect.
type Session struct {
	state stateAtom
	ids   idAllocators

	// userClose is closed by Session.Close and signals the reconnect
	// orchestrator (package orchestrator) that no further Runtime
	// should be started. Per-runtime goroutines select on Runtime.stop,
	// not on this channel.
	userClose chan struct{}
	closeOnce sync.Once

	// namespace, if not "", is prepended to every key that goes out and
	// removed from every key that comes in. Registries hold keys without it.
	namespace string

	// stampFunc is the clock of TimestampStack records, nil for none.
	stampFunc StampFunc

	// connections tells listeners which nodes the session is connected to.
	connections connections

	// logger is the session-scoped logger.
	logger *slog.Logger

	// stats counts traffic on every link of the session, unicast and
	// multicast, for the session's whole life.
	stats transport.TrafficStats

	// These registries survive reconnects so entity re-declaration can
	// iterate them.
	subs           *subscribers
	qbls           *queryables
	livelinessSubs *livelinessSubs
	localAliases   *localAliases
	inboundTokens  *inboundTokens
	tokens         *tokens
	matching       *matchingRegistry
	aggregates     *aggregates

	// The Gets that still wait for replies.
	gets           *gets
	livelinessGets *gets

	// runtimes tracks every live Runtime, keyed by the peer's ZenohID.
	// In client mode this holds at most one entry; peer mode holds one
	// entry per established remote peer. The hot path (Put/Declare)
	// takes a copy with SnapshotRuntimes, which read-locks once.
	runtimesMu sync.RWMutex
	runtimes   map[string]*Runtime

	// multicastRuntimes holds every mcast.Runtime opened for a UDP
	// endpoint. The outbound fan-out sends to them alongside the unicast
	// runtimes; CloseMulticastRuntimes tears them down.
	multicastMu       sync.Mutex
	multicastRuntimes []*mcast.Runtime

	// multiRuntime relaxes the single-runtime state machine so peer mode
	// can drive multiple parallel handshakes against different peers
	// without one runtime's Active state blocking the next handshake.
	multiRuntime bool

	// onLinkStates is set by HandleLinkStates.
	onLinkStates func(rt *Runtime, body []byte)
}

// Option configures a Session at construction time.
type Option func(*Session)

// WithMultiRuntime marks the session as hosting multiple parallel
// runtimes (peer mode). The single-runtime state-machine guards in
// BeginHandshake and Run are relaxed so concurrent handshakes against
// different peers do not race each other for the Handshaking→Active
// transition.
func WithMultiRuntime() Option {
	return func(s *Session) { s.multiRuntime = true }
}

// WithNamespace puts every key of the session under the given key, which
// has no wildcards.
func WithNamespace(ns string) Option {
	return func(s *Session) { s.namespace = ns }
}

// New constructs a Session in the Init state. It does not start any
// goroutines or perform any I/O; call BeginHandshake then Run to attach a
// live link.
func New(opts ...Option) *Session {
	s := &Session{
		userClose: make(chan struct{}),
		logger:    slog.Default(),
		runtimes:  make(map[string]*Runtime),

		subs:           &subscribers{byID: map[uint32]*subscriberEntry{}},
		qbls:           &queryables{byID: map[uint32]*queryableEntry{}},
		livelinessSubs: &livelinessSubs{byID: map[uint32]*livelinessSubEntry{}},
		localAliases: &localAliases{
			byKey: map[string]*LocalAlias{},
			byID:  map[uint16]*LocalAlias{},
			past:  map[uint16]string{},
		},
		inboundTokens: &inboundTokens{byKey: map[inboundTokenKey]*inboundToken{}},
		tokens:        &tokens{byID: map[uint32]localToken{}},
		matching:      &matchingRegistry{byID: map[uint32]*matchingEntry{}},
		aggregates:    &aggregates{byLink: map[EntityReplayTarget]map[uint32][]*aggregate{}},

		gets:           newGets(),
		livelinessGets: newGets(),
	}
	s.state.Store(StateInit)
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// HandleLinkStates makes fn get the body of every link-state OAM that arrives
// on a unicast link; without it they are ignored. fn runs on the reader of
// the link, must not block and must not keep body. Call it before the first
// Run.
func (s *Session) HandleLinkStates(fn func(rt *Runtime, body []byte)) {
	s.onLinkStates = fn
}

// SendLinkStates sends states to the node at the other end of rt.
func (s *Session) SendLinkStates(rt *Runtime, states []wire.LinkState) error {
	body, err := wire.EncodeLinkStates(states)
	if err != nil {
		return err
	}
	return s.SendControlTo(rt, &wire.OAM{
		ID:         wire.OAMIDLinkState,
		Encoding:   codec.ExtEncZBuf,
		ZBuf:       body,
		Extensions: []codec.Extension{controlQoS.Ext()},
	})
}

// RegisterRuntime stores rt under the given peer ZenohID. It overwrites
// any existing entry — callers that need to detect duplicates must use
// RuntimeFor first.
func (s *Session) RegisterRuntime(peerZID []byte, rt *Runtime) {
	if rt == nil {
		return
	}
	s.connections.mu.Lock()
	defer s.connections.mu.Unlock()
	s.runtimesMu.Lock()
	s.runtimes[string(peerZID)] = rt
	s.runtimesMu.Unlock()
	s.connections.up(connectionKey{zid: string(peerZID)}, runtimeConnection(rt))
}

// UnregisterRuntime removes the entry for peerZID if rt matches. The
// matched-rt check protects against unregistering a freshly-installed
// successor when an old Runtime's teardown observer fires after the
// replacement has already been registered. In peer mode, what a peer that
// is gone declared is forgotten. Gets stop waiting for rt in any case.
func (s *Session) UnregisterRuntime(peerZID []byte, rt *Runtime) {
	s.connections.mu.Lock()
	s.runtimesMu.Lock()
	cur, ok := s.runtimes[string(peerZID)]
	removed := ok && (rt == nil || cur == rt)
	if removed {
		delete(s.runtimes, string(peerZID))
	}
	s.runtimesMu.Unlock()
	if removed {
		s.connections.down(connectionKey{zid: string(peerZID)})
	}
	s.connections.mu.Unlock()
	if removed {
		s.forgetPeerIfGone(peerZID)
	}
	if rt == nil {
		rt = cur
	}
	s.responderGone(rt)
	s.forgetAggregates(rt)
}

// forgetPeerIfGone treats everything the node declared as undeclared, if no
// link and no multicast group connects it any more. A client keeps what the
// router declared until it has reconnected, and a session that closes does
// not report its peers' tokens as gone.
func (s *Session) forgetPeerIfGone(peerZID []byte) {
	if !s.multiRuntime || s.IsClosed() || s.RuntimeFor(peerZID) != nil {
		return
	}
	for _, mrt := range s.SnapshotMulticastRuntimes() {
		if mrt.Table().LookupByZID(wire.ZenohID{Bytes: peerZID}) != nil {
			return
		}
	}
	s.forgetPeerTokens(string(peerZID))
	s.forgetPeerMatching(string(peerZID))
}

// RuntimeFor returns the Runtime registered for the given peer ZenohID,
// or nil if none is live.
func (s *Session) RuntimeFor(peerZID []byte) *Runtime {
	s.runtimesMu.RLock()
	defer s.runtimesMu.RUnlock()
	return s.runtimes[string(peerZID)]
}

// ForEachRuntime invokes fn for every live Runtime. The read lock is held
// for the duration so fn must not block on any operation that registers or
// unregisters runtimes (e.g. Run/Shutdown). Snapshot first if the caller
// needs to do blocking I/O.
func (s *Session) ForEachRuntime(fn func(peerZID []byte, rt *Runtime)) {
	s.runtimesMu.RLock()
	defer s.runtimesMu.RUnlock()
	for k, rt := range s.runtimes {
		fn([]byte(k), rt)
	}
}

// SnapshotRuntimes returns a copy of the current runtime set. Use when
// the caller needs to perform blocking work per-runtime without holding
// the registry lock.
func (s *Session) SnapshotRuntimes() []*Runtime {
	return s.appendRuntimes(nil)
}

// appendRuntimes appends the current runtime set to dst.
func (s *Session) appendRuntimes(dst []*Runtime) []*Runtime {
	s.runtimesMu.RLock()
	defer s.runtimesMu.RUnlock()
	dst = slices.Grow(dst, len(s.runtimes))
	for _, rt := range s.runtimes {
		dst = append(dst, rt)
	}
	return dst
}

// IsClosed reports whether the session has completed shutdown.
func (s *Session) IsClosed() bool {
	return s.state.Load() == StateClosed
}

// Logger returns the session logger.
func (s *Session) Logger() *slog.Logger { return s.logger }

// IDs returns the session's entity ID allocators. Used by Publisher /
// Subscriber / Queryable / LivelinessToken declaration paths.
func (s *Session) IDs() *idAllocators { return &s.ids }

// Close signals end-of-life to any reconnect orchestrator watching this
// session. It does NOT drain per-runtime goroutines — that is the current
// Runtime's responsibility; the orchestrator waits for both.
// Idempotent.
func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		for {
			old := s.state.Load()
			if old == StateClosed || s.state.CAS(old, StateClosed) {
				break
			}
		}
		close(s.userClose)
	})
	return nil
}

// UserCloseCh returns the channel that is closed when Session.Close has
// been called. The reconnect orchestrator selects on it to distinguish
// "link failure, try again" from "user requested shutdown, give up".
func (s *Session) UserCloseCh() <-chan struct{} { return s.userClose }

// Stats returns the session's cumulative traffic counters.
func (s *Session) Stats() transport.TrafficSnapshot { return s.stats.Snapshot() }
