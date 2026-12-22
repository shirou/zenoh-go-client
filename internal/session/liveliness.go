package session

import (
	"maps"
	"slices"
	"sync"

	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// LivelinessEvent is one D_TOKEN / U_TOKEN delivery handed to a
// registered liveliness subscriber. IsAlive=true for D_TOKEN, false for
// U_TOKEN. Tokens have no payload so only the key is carried.
type LivelinessEvent struct {
	KeyExpr       string
	ParsedKeyExpr keyexpr.KeyExpr
	IsAlive       bool
}

// LivelinessDeliverFn is the callback a liveliness subscriber registers.
type LivelinessDeliverFn func(LivelinessEvent)

type livelinessSubEntry struct {
	id      uint32
	keyExpr keyexpr.KeyExpr
	history bool
	deliver LivelinessDeliverFn
}

type livelinessSubs struct {
	mu   sync.RWMutex
	byID map[uint32]*livelinessSubEntry
}

func (s *Session) regLivelinessSubs() *livelinessSubs {
	s.livelinessSubsOnce.Do(func() {
		s.livelinessSubs = &livelinessSubs{byID: map[uint32]*livelinessSubEntry{}}
	})
	return s.livelinessSubs
}

// RegisterLivelinessSubscriber adds a liveliness subscriber; the caller
// emits the INTEREST afterwards. With history the subscriber also
// receives every token already known to the session, as zenoh-rust's
// declare_liveliness_subscriber does: the router's replies to the new
// INTEREST repeat entity ids the session has seen, and those are
// deduplicated away, so without this replay the subscriber would miss
// them.
//
// The tokens are snapshotted here and delivered by the returned replay
// func, which the caller runs on its own goroutine once the INTEREST is
// out (and not at all if sending it failed), as rust spawns its replay.
// Like every delivery, the replay drops what overflows the handler's
// buffer; running it apart from the declaration at least lets the user
// start reading first.
func (s *Session) RegisterLivelinessSubscriber(id uint32, ke keyexpr.KeyExpr, history bool, deliver LivelinessDeliverFn) (replay func()) {
	tokens := s.regInboundTokens()
	reg := s.regLivelinessSubs()
	entry := &livelinessSubEntry{id: id, keyExpr: ke, history: history, deliver: deliver}
	// Lock order inboundTokens → livelinessSubs, as in onTokenDeclare, so
	// a token arriving concurrently is either in the replay snapshot or
	// dispatched to the new subscriber, never both or neither.
	tokens.mu.RLock()
	reg.mu.Lock()
	reg.byID[id] = entry
	reg.mu.Unlock()
	type knownToken struct {
		k   inboundTokenKey
		tok *inboundToken
	}
	var known []knownToken
	if history {
		for k, tok := range tokens.byKey {
			if ke.Intersects(tok.ke) {
				known = append(known, knownToken{k, tok})
			}
		}
	}
	tokens.mu.RUnlock()
	return func() {
		if len(known) == 0 {
			return
		}
		// Deliver under the registry's read lock, and only while the
		// subscriber is still registered: Drop unregisters before closing
		// the handler's channel, so this never sends on a closed channel.
		// The table's read lock, taken first as everywhere, skips tokens
		// undeclared (or whose id was reused) since the snapshot and holds
		// off a U_TOKEN until the Put is out, so the subscriber never sees
		// Put after Delete.
		tokens.mu.RLock()
		defer tokens.mu.RUnlock()
		reg.mu.RLock()
		defer reg.mu.RUnlock()
		if reg.byID[id] != entry {
			return
		}
		for _, kt := range known {
			if tokens.byKey[kt.k] == kt.tok {
				deliver(LivelinessEvent{KeyExpr: kt.tok.key, ParsedKeyExpr: kt.tok.ke, IsAlive: true})
			}
		}
	}
}

// UnregisterLivelinessSubscriber removes a liveliness subscriber.
func (s *Session) UnregisterLivelinessSubscriber(id uint32) {
	reg := s.regLivelinessSubs()
	reg.mu.Lock()
	delete(reg.byID, id)
	reg.mu.Unlock()
}

// hasLivelinessSubscriber reports whether id names a registered
// liveliness subscriber (whose INTEREST id is the subscriber id).
func (s *Session) hasLivelinessSubscriber(id uint32) bool {
	reg := s.regLivelinessSubs()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	_, ok := reg.byID[id]
	return ok
}

// forEachLivelinessSubscriber lets the replay re-emit each liveliness
// subscriber's INTEREST on a fresh link.
func (s *Session) forEachLivelinessSubscriber(fn func(id uint32, ke keyexpr.KeyExpr, history bool)) {
	reg := s.regLivelinessSubs()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	for id, sub := range reg.byID {
		fn(id, sub.keyExpr, sub.history)
	}
}

// dispatchLiveliness delivers a token event to every subscriber whose key
// expression intersects the token's. A historical event (one answering an
// INTEREST's Current part) skips subscribers declared without history,
// like zenoh-rust's subscriber_callbacks.
//
// The read lock is held across the deliveries so Drop, which unregisters
// before closing the handler's channel, never races a send onto it.
func (s *Session) dispatchLiveliness(tokenKE keyexpr.KeyExpr, ev LivelinessEvent, historical bool) {
	reg := s.regLivelinessSubs()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	for _, sub := range reg.byID {
		if historical && !sub.history {
			continue
		}
		if sub.keyExpr.Intersects(tokenKE) {
			sub.deliver(ev)
		}
	}
}

// ---- Inbound token tracking ----

// inboundTokenKey names a token by the peer that declared it and the
// entity id that peer gave it. Each link (a router, or each peer in peer
// mode) numbers its tokens independently; zenoh-rust keys by entity id
// alone because its session has a single upstream face.
type inboundTokenKey struct {
	peer     string
	entityID uint32
}

func newInboundTokenKey(peer wire.ZenohID, entityID uint32) inboundTokenKey {
	return inboundTokenKey{peer: string(peer.Bytes), entityID: entityID}
}

// inboundToken is a remote token's key, kept parsed for matching new
// history subscribers.
type inboundToken struct {
	key string
	ke  keyexpr.KeyExpr
}

// inboundTokens is the session's view of the remote tokens alive, the
// counterpart of zenoh-rust's SessionState::remote_tokens. It
// deduplicates D_TOKENs (a router repeats the tokens it already sent
// when it answers a new INTEREST), resolves a U_TOKEN that carries only
// the entity id, and seeds new history subscribers. Replies to a
// liveliness Get never enter it.
//
// Entries leave on U_TOKEN, when the peer goes away (forgetPeerTokens) and
// on ResetInboundTokens (client reconnect).
type inboundTokens struct {
	mu    sync.RWMutex
	byKey map[inboundTokenKey]*inboundToken
}

func (s *Session) regInboundTokens() *inboundTokens {
	s.inboundTokensOnce.Do(func() {
		s.inboundTokens = &inboundTokens{byKey: map[inboundTokenKey]*inboundToken{}}
	})
	return s.inboundTokens
}

// rememberInboundToken records a new remote token and delivers its Put.
// It returns false, delivering nothing, when the token was already
// known. Delivery happens under the table's lock so a concurrent history
// subscriber sees the token either in its replay or here, not both.
func (s *Session) rememberInboundToken(k inboundTokenKey, ev LivelinessEvent, historical bool) bool {
	reg := s.regInboundTokens()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if _, dup := reg.byKey[k]; dup {
		return false
	}
	reg.byKey[k] = &inboundToken{key: ev.KeyExpr, ke: ev.ParsedKeyExpr}
	s.dispatchLiveliness(ev.ParsedKeyExpr, ev, historical)
	return true
}

// forgetInboundToken looks up and removes a token; returns the stored
// key if one was tracked.
func (s *Session) forgetInboundToken(k inboundTokenKey) (string, bool) {
	reg := s.regInboundTokens()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	tok, ok := reg.byKey[k]
	if !ok {
		return "", false
	}
	delete(reg.byKey, k)
	return tok.key, true
}

// forgetPeerTokens removes every token of a peer that went away and
// delivers their Deletes.
func (s *Session) forgetPeerTokens(peer string) {
	reg := s.regInboundTokens()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for k, tok := range reg.byKey {
		if k.peer == peer {
			delete(reg.byKey, k)
			s.dispatchLiveliness(tok.ke, LivelinessEvent{KeyExpr: tok.key, ParsedKeyExpr: tok.ke}, false)
		}
	}
}

// ResetInboundTokens drops every inbound-token mapping. Called on
// reconnect: the router's new session reassigns entity_ids from scratch,
// so stale entries would either leak memory or (on collision) resolve a
// new U_TOKEN to the wrong key.
func (s *Session) ResetInboundTokens() {
	reg := s.regInboundTokens()
	reg.mu.Lock()
	reg.byKey = map[inboundTokenKey]*inboundToken{}
	reg.mu.Unlock()
}

// ---- Liveliness Get (INTEREST[Current, T=1]) registry ----

type livelinessQueryEntry struct {
	replies    chan LivelinessEvent
	closeOnce  sync.Once
	responders responderSet
}

type livelinessQueries struct {
	mu   sync.RWMutex
	byID map[uint32]*livelinessQueryEntry
}

func (s *Session) regLivelinessQueries() *livelinessQueries {
	s.livelinessQueriesOnce.Do(func() {
		s.livelinessQueries = &livelinessQueries{byID: map[uint32]*livelinessQueryEntry{}}
	})
	return s.livelinessQueries
}

// RegisterLivelinessQuery starts tracking an in-flight liveliness Get
// keyed on the INTEREST's id. The returned channel yields every matching
// live-token, then closes once SendLivelinessQuery was called and every
// node it reached has sent its D_FINAL, or on explicit cancel.
func (s *Session) RegisterLivelinessQuery(interestID uint32, bufferSize int) <-chan LivelinessEvent {
	if bufferSize <= 0 {
		bufferSize = 16
	}
	e := &livelinessQueryEntry{replies: make(chan LivelinessEvent, bufferSize)}
	reg := s.regLivelinessQueries()
	reg.mu.Lock()
	reg.byID[interestID] = e
	reg.mu.Unlock()
	return e.replies
}

// deliverLivelinessReply pushes one event onto the query's channel. It
// reports whether interestID names an in-flight liveliness Get.
//
// The read lock is held across the send so finaliseLivelinessQuery (which
// closes the channel under the write lock) can never run concurrently with
// it — otherwise the non-blocking send races with close(replies) and can
// panic with "send on closed channel" whenever a liveliness Get is
// cancelled while a token arrives. Same discipline as get_collector.go.
func (s *Session) deliverLivelinessReply(interestID uint32, ev LivelinessEvent) bool {
	reg := s.regLivelinessQueries()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	e, ok := reg.byID[interestID]
	if !ok {
		return false
	}
	select {
	case e.replies <- ev:
	default:
		// Full — drop silently (no Budget mechanism for liveliness get today).
	}
	return true
}

// armLivelinessQuery tells the Get which nodes its INTEREST reached.
func (s *Session) armLivelinessQuery(interestID uint32, responders []*Runtime) {
	s.updateLivelinessQuery(interestID, func(r *responderSet) bool { return r.arm(responders) })
}

// livelinessResponderDone records that a node has sent all its tokens.
func (s *Session) livelinessResponderDone(interestID uint32, responder *Runtime) {
	s.updateLivelinessQuery(interestID, func(r *responderSet) bool { return r.finish(responder) })
}

// livelinessResponderGone is livelinessResponderDone for every Get.
func (s *Session) livelinessResponderGone(responder *Runtime) {
	reg := s.regLivelinessQueries()
	reg.mu.RLock()
	ids := slices.Collect(maps.Keys(reg.byID))
	reg.mu.RUnlock()
	for _, id := range ids {
		s.livelinessResponderDone(id, responder)
	}
}

func (s *Session) updateLivelinessQuery(interestID uint32, update func(*responderSet) (done bool)) {
	reg := s.regLivelinessQueries()
	reg.mu.Lock()
	e, ok := reg.byID[interestID]
	done := ok && update(&e.responders)
	reg.mu.Unlock()
	if done {
		s.finaliseLivelinessQuery(interestID)
	}
}

// finaliseLivelinessQuery closes the query's channel and removes it.
// Called once every node has answered and on CancelLivelinessQuery.
//
// close(replies) runs while the write lock is held, mutually exclusive
// with any in-flight deliverLivelinessReply. closeOnce guards against
// double-close from racing finalise callers.
func (s *Session) finaliseLivelinessQuery(interestID uint32) {
	reg := s.regLivelinessQueries()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	e, ok := reg.byID[interestID]
	if ok {
		delete(reg.byID, interestID)
	}
	if e != nil {
		e.closeOnce.Do(func() { close(e.replies) })
	}
}

// CancelLivelinessQuery finalises a liveliness Get from the public side.
func (s *Session) CancelLivelinessQuery(interestID uint32) {
	s.finaliseLivelinessQuery(interestID)
}

// cancelAllLivelinessQueries finalises every in-flight liveliness Get.
// Called from the runtime orchestrator on teardown, alongside
// cancelAllGets, so translator goroutines wake up and exit.
func (s *Session) cancelAllLivelinessQueries() {
	reg := s.regLivelinessQueries()
	reg.mu.Lock()
	ids := make([]uint32, 0, len(reg.byID))
	for id := range reg.byID {
		ids = append(ids, id)
	}
	reg.mu.Unlock()
	for _, id := range ids {
		s.finaliseLivelinessQuery(id)
	}
}
