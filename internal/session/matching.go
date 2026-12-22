package session

import (
	"maps"
	"sync"

	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// MatchingKind distinguishes which kind of remote declaration a matching
// listener observes.
type MatchingKind uint8

const (
	// MatchingSubscribers counts remote D_SUBSCRIBER / U_SUBSCRIBER whose
	// key expression intersects a Publisher's key. Used for
	// Publisher.MatchingListener.
	MatchingSubscribers MatchingKind = iota

	// MatchingQueryables counts remote D_QUERYABLE / U_QUERYABLE whose key
	// expression intersects a Querier's key. Used for
	// Querier.MatchingListener.
	MatchingQueryables
)

// MatchingStatus is the per-delivery payload fed to listener callbacks.
// Matching is true when at least one matching remote entity exists.
type MatchingStatus struct {
	Matching bool
}

// MatchingDeliverFn is the listener callback.
//
// Contract: MUST NOT block and MUST NOT call back into Session.
// The registry invokes deliver under its own mutex so downstream work
// has to be handed off to a channel or goroutine (the zenoh-layer
// handlers Closure/Fifo/Ring all perform non-blocking sends).
type MatchingDeliverFn func(MatchingStatus)

// MatchingListenerID identifies one attached listener within a matching
// entry; used to support listener removal without tearing down the
// underlying INTEREST.
type MatchingListenerID uint32

// matchingEntry is the per-INTEREST tracking state. One entry per
// outstanding Publisher / Querier INTEREST.
type matchingEntry struct {
	keyExpr keyexpr.KeyExpr
	kind    MatchingKind

	// initialDone flips to true when every node the INTEREST reached has
	// sent its DeclareFinal. Until then we update matchCount but do not
	// deliver, so the first notification reflects the post-snapshot count.
	initialDone bool
	responders  responderSet

	// matchCount == len(declarations); kept as a field so listeners can
	// observe transitions without re-counting the map. Why a set and
	// not just an int: multicast OnPeerJoin re-floods D_SUBSCRIBER on
	// every JOIN, which would inflate a plain counter monotonically.
	// Mirrors zenoh-rust's per-face (face_id, sub_id) dedup at
	// io/zenoh/src/net/routing/hat/broker/pubsub.rs:283-346.
	declarations map[matchingDeclKey]struct{}
	matchCount   int

	// nextListenerID is the allocator for attached listeners. Never reused.
	nextListenerID MatchingListenerID
	listeners      map[MatchingListenerID]matchingListener
}

// matchingDeclKey identifies one remote D_SUBSCRIBER / D_QUERYABLE
// emission for dedup purposes. The peer is the remote face's ZID
// (string-form of the bytes for map keying); the entityID is the per-
// peer-allocated declaration ID, which is unique within a peer.
//
// Different peers can re-use the same entityID — that's why the peer
// field is part of the key.
type matchingDeclKey struct {
	peer     string
	entityID uint32
}

// matchingListener pairs a delivery callback with an optional teardown
// hook. onEntryRemoved runs when UnregisterMatching drops the parent
// entry, giving the zenoh-layer listener a chance to close its handler
// channel so callers ranging over it don't block forever.
type matchingListener struct {
	deliver        MatchingDeliverFn
	onEntryRemoved func()
}

// matchingRegistry is the session-wide matching state. Keyed by
// interest_id. A single mutex serialises inbound declare events and
// listener attach/detach so deliveries observe a consistent snapshot.
//
// The per-(peer, entityID) declarations set on each entry replaces an
// earlier aggregate counter that inflated on multicast JOIN re-floods.
// The entries of a peer that goes away without U_* are removed by
// forgetPeerMatching, or by ResetMatching when a client reconnects.
type matchingRegistry struct {
	mu   sync.Mutex
	byID map[uint32]*matchingEntry
}

func (s *Session) regMatching() *matchingRegistry {
	s.matchingOnce.Do(func() {
		s.matching = &matchingRegistry{byID: map[uint32]*matchingEntry{}}
	})
	return s.matching
}

// RegisterMatching creates a tracking entry for an INTEREST that the
// caller has already (or will shortly) send. The entry starts empty
// (matchCount=0, initialDone=false) so the first delivery — at
// DeclareFinal time — reflects the snapshot the router returns.
//
// ReplayTo also reads these entries to re-emit each publisher and
// querier INTEREST on a fresh link, so every outstanding INTEREST needs
// an entry here, whether or not a matching listener is attached.
func (s *Session) RegisterMatching(interestID uint32, ke keyexpr.KeyExpr, kind MatchingKind) {
	reg := s.regMatching()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	reg.byID[interestID] = &matchingEntry{
		keyExpr:      ke,
		kind:         kind,
		declarations: map[matchingDeclKey]struct{}{},
		listeners:    map[MatchingListenerID]matchingListener{},
	}
}

// UnregisterMatching drops the entry for interestID and invokes every
// attached listener's onEntryRemoved hook so the zenoh layer can tear
// down any handler-side resources (channels, dispatcher goroutines).
func (s *Session) UnregisterMatching(interestID uint32) {
	reg := s.regMatching()
	reg.mu.Lock()
	entry, ok := reg.byID[interestID]
	if ok {
		delete(reg.byID, interestID)
	}
	reg.mu.Unlock()
	if !ok {
		return
	}
	// Invoke cleanup hooks outside the lock — they may call back into the
	// session (e.g. DetachMatchingListener during idempotent listener Drop).
	for _, l := range entry.listeners {
		if l.onEntryRemoved != nil {
			l.onEntryRemoved()
		}
	}
}

// AttachMatchingListener adds a listener to the entry keyed by interestID.
// Returns a per-entry handle (for later Detach) and whether attachment
// succeeded (false if interestID is unknown).
//
// If the snapshot has already completed, deliver is invoked synchronously
// with the current state before the method returns so callers never miss
// the initial state. The zenoh-layer Closure installs a dedicated
// dispatcher goroutine so that sync call doesn't block the caller beyond
// the queue send.
//
// onEntryRemoved, if non-nil, runs when UnregisterMatching drops the
// parent entry. Use it to close handler channels so consumers don't
// block on a dead subscription.
func (s *Session) AttachMatchingListener(interestID uint32, deliver MatchingDeliverFn, onEntryRemoved func()) (MatchingListenerID, bool) {
	reg := s.regMatching()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	entry, ok := reg.byID[interestID]
	if !ok {
		return 0, false
	}
	entry.nextListenerID++
	id := entry.nextListenerID
	entry.listeners[id] = matchingListener{deliver: deliver, onEntryRemoved: onEntryRemoved}
	if entry.initialDone {
		deliver(MatchingStatus{Matching: entry.matchCount > 0})
	}
	return id, true
}

// DetachMatchingListener removes one listener without affecting the
// underlying INTEREST. Safe to call on an already-torn-down entry.
func (s *Session) DetachMatchingListener(interestID uint32, listenerID MatchingListenerID) {
	reg := s.regMatching()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	entry, ok := reg.byID[interestID]
	if !ok {
		return
	}
	delete(entry.listeners, listenerID)
}

// GetMatchingStatus returns the current snapshot for interestID.
//
// Before the initial snapshot has completed, or when no matching entity
// has yet been observed, the raw Matching=false flag is reported rather
// than an explicit "not ready" signal — matching zenoh-go's C binding.
func (s *Session) GetMatchingStatus(interestID uint32) (MatchingStatus, bool) {
	reg := s.regMatching()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	entry, ok := reg.byID[interestID]
	if !ok {
		return MatchingStatus{}, false
	}
	return MatchingStatus{Matching: entry.matchCount > 0}, true
}

// onMatchingDeclare is called by the dispatch layer for every incoming
// D_SUBSCRIBER / D_QUERYABLE. It records the (srcZID, entityID) pair
// against every matching local entry of the given kind and delivers on
// 0→1 (only after the initial snapshot).
//
// Re-declarations of the same (srcZID, entityID) are noops — required
// for multicast where OnPeerJoin re-floods on every JOIN.
func (s *Session) onMatchingDeclare(kind MatchingKind, srcZID wire.ZenohID, entityID uint32, remoteKE keyexpr.KeyExpr) {
	reg := s.regMatching()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for _, entry := range reg.byID {
		if entry.kind == kind && entry.keyExpr.Intersects(remoteKE) {
			entry.declarations[matchingDeclKey{peer: string(srcZID.Bytes), entityID: entityID}] = struct{}{}
			entry.recount()
		}
	}
}

// onMatchingUndeclare is called for every incoming U_SUBSCRIBER /
// U_QUERYABLE. Only the id counts: zenohd commonly sends these without a
// key. Removing a (srcZID, entityID) we never saw is a noop.
func (s *Session) onMatchingUndeclare(kind MatchingKind, srcZID wire.ZenohID, entityID uint32) {
	reg := s.regMatching()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for _, entry := range reg.byID {
		if entry.kind == kind {
			delete(entry.declarations, matchingDeclKey{peer: string(srcZID.Bytes), entityID: entityID})
			entry.recount()
		}
	}
}

// forgetPeerMatching removes every declaration of a peer that went away.
func (s *Session) forgetPeerMatching(peer string) {
	reg := s.regMatching()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for _, entry := range reg.byID {
		maps.DeleteFunc(entry.declarations, func(k matchingDeclKey, _ struct{}) bool { return k.peer == peer })
		entry.recount()
	}
}

// recount updates matchCount after a change of declarations and tells the
// listeners about a transition. The caller holds the registry lock.
func (e *matchingEntry) recount() {
	before := e.matchCount
	e.matchCount = len(e.declarations)
	if e.initialDone && (before == 0) != (e.matchCount == 0) {
		e.notify()
	}
}

func (e *matchingEntry) notify() {
	status := MatchingStatus{Matching: e.matchCount > 0}
	for _, l := range e.listeners {
		l.deliver(status)
	}
}

// snapshotDone emits the first delivery to every attached listener. Later
// calls do nothing: a peer that connects afterwards answers the replayed
// INTEREST too.
func (e *matchingEntry) snapshotDone() {
	if !e.initialDone {
		e.initialDone = true
		e.notify()
	}
}

// armMatching tells the entry which nodes its INTEREST reached.
func (s *Session) armMatching(interestID uint32, responders []*Runtime) {
	reg := s.regMatching()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if e, ok := reg.byID[interestID]; ok && e.responders.arm(responders) {
		e.snapshotDone()
	}
}

// matchingResponderDone records that a node has sent all its matching
// declarations.
func (s *Session) matchingResponderDone(interestID uint32, responder *Runtime) {
	reg := s.regMatching()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if e, ok := reg.byID[interestID]; ok && e.responders.finish(responder) {
		e.snapshotDone()
	}
}

// matchingResponderGone is matchingResponderDone for every entry.
func (s *Session) matchingResponderGone(responder *Runtime) {
	reg := s.regMatching()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for _, e := range reg.byID {
		if e.responders.finish(responder) {
			e.snapshotDone()
		}
	}
}

// forEachMatching lets the replay re-emit the INTEREST of every
// publisher and querier on a fresh link.
func (s *Session) forEachMatching(fn func(id uint32, ke keyexpr.KeyExpr, kind MatchingKind)) {
	reg := s.regMatching()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for id, e := range reg.byID {
		fn(id, e.keyExpr, e.kind)
	}
}

// ResetMatching clears all counts, dedup sets, and snapshot flags.
// Called on reconnect before INTEREST replay so the new session's
// snapshot starts from a clean count. Listeners are preserved and will
// be re-notified once the fresh DeclareFinal of router arrives.
func (s *Session) ResetMatching(router *Runtime) {
	reg := s.regMatching()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for _, entry := range reg.byID {
		entry.matchCount = 0
		entry.initialDone = false
		entry.declarations = map[matchingDeclKey]struct{}{}
		entry.responders = responderSet{}
		entry.responders.arm([]*Runtime{router})
	}
}
