package session

import (
	"sync"

	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// remoteAliases is one remote face's ExprId → full-key mapping, filled by
// the D_KEYEXPR that face sends. A WireExpr whose M flag is set (the
// sender's mapping) resolves here. Each unicast link and each multicast
// peer has its own table: ExprIds are chosen by the sender, so two peers
// can use the same id for different keys.
//
// zenoh-rust's DeclareKeyExpr carries (ExprID, Scope, Suffix): ExprID is
// the alias being declared, Scope is an optional base alias to prefix,
// Suffix extends it.
type remoteAliases struct {
	mu   sync.RWMutex
	byID map[uint16]string
}

func newRemoteAliases() *remoteAliases {
	return &remoteAliases{byID: map[uint16]string{}}
}

// declare binds exprID to key, the full key the D_KEYEXPR names.
func (a *remoteAliases) declare(exprID uint16, key string) {
	a.mu.Lock()
	a.byID[exprID] = key
	a.mu.Unlock()
}

func (a *remoteAliases) undeclare(exprID uint16) {
	a.mu.Lock()
	delete(a.byID, exprID)
	a.mu.Unlock()
}

func (a *remoteAliases) lookup(exprID uint16) (string, bool) {
	a.mu.RLock()
	key, ok := a.byID[exprID]
	a.mu.RUnlock()
	return key, ok
}

// LocalAlias is an ExprId this session declared with D_KEYEXPR, so that
// messages on its key can name it by id instead of by string. It is
// shared by every Publisher and Querier on the same key and released
// when the last one is dropped.
type LocalAlias struct {
	ID  uint16
	Key string

	refs int // guarded by localAliases.mu
}

// localAliases is the session-wide table of LocalAlias. Ids are the same
// on every link; each Runtime records which aliases it has sent.
//
// An alias released by its last holder stays in byID, its id not reused,
// until FreeLocalAlias: its U_KEYEXPR must be queued on every link before
// a D_KEYEXPR can give the id another key. Once freed, its key stays in
// past, so that what zenohd sent by the id before it saw the U_KEYEXPR
// still resolves; reusing the id drops it.
type localAliases struct {
	mu    sync.RWMutex
	byKey map[string]*LocalAlias // held aliases
	byID  map[uint16]*LocalAlias // held and released, not yet freed
	past  map[uint16]string
	last  uint16 // last id handed out; 0 is the global scope
}

func (s *Session) regLocalAliases() *localAliases {
	s.localAliasesOnce.Do(func() {
		s.localAliases = &localAliases{
			byKey: map[string]*LocalAlias{},
			byID:  map[uint16]*LocalAlias{},
			past:  map[uint16]string{},
		}
	})
	return s.localAliases
}

// AcquireLocalAlias returns the alias for key, creating it when no other
// holder has one; created tells the caller to send its D_KEYEXPR. It
// returns nil when every id is in use, and the caller then sends the key
// in full.
func (s *Session) AcquireLocalAlias(key string) (a *LocalAlias, created bool) {
	reg := s.regLocalAliases()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if a := reg.byKey[key]; a != nil {
		a.refs++
		return a, false
	}
	id, ok := reg.nextID()
	if !ok {
		return nil, false
	}
	a = &LocalAlias{ID: id, Key: key, refs: 1}
	reg.byKey[key] = a
	reg.byID[id] = a
	delete(reg.past, id)
	return a, true
}

// nextID finds a free id after the last one handed out, wrapping past
// 0xFFFF and skipping 0. Must be called with mu held.
func (reg *localAliases) nextID() (uint16, bool) {
	for range 0xFFFF {
		reg.last++
		if reg.last == 0 {
			reg.last = 1
		}
		if reg.byID[reg.last] == nil {
			return reg.last, true
		}
	}
	return 0, false
}

// LocalAliasLive reports whether a is still held, not released by its
// last holder.
func (s *Session) LocalAliasLive(a *LocalAlias) bool {
	reg := s.regLocalAliases()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	return reg.byID[a.ID] == a && a.refs > 0
}

// ReleaseLocalAlias drops one hold on a. When it was the last, the
// caller sends U_KEYEXPR on the links that have a and then frees it.
func (s *Session) ReleaseLocalAlias(a *LocalAlias) (last bool) {
	reg := s.regLocalAliases()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.byID[a.ID] != a || a.refs == 0 {
		return false
	}
	a.refs--
	if a.refs > 0 {
		return false
	}
	delete(reg.byKey, a.Key)
	return true
}

// FreeLocalAlias lets a's id be reused, once a is released and its
// U_KEYEXPR queued on every link.
func (s *Session) FreeLocalAlias(a *LocalAlias) {
	reg := s.regLocalAliases()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if reg.byID[a.ID] == a && a.refs == 0 {
		delete(reg.byID, a.ID)
		reg.past[a.ID] = a.Key
	}
}

// forEachLocalAlias calls fn for every held alias, for replay on a new
// link. fn runs after the table lock is released.
func (s *Session) forEachLocalAlias(fn func(*LocalAlias)) {
	reg := s.regLocalAliases()
	reg.mu.RLock()
	live := make([]*LocalAlias, 0, len(reg.byKey))
	for _, a := range reg.byKey {
		live = append(live, a)
	}
	reg.mu.RUnlock()
	for _, a := range live {
		fn(a)
	}
}

func (s *Session) localAliasKey(id uint16) (string, bool) {
	reg := s.regLocalAliases()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	if a := reg.byID[id]; a != nil {
		return a.Key, true
	}
	key, ok := reg.past[id]
	return key, ok
}

// expandKey expands a WireExpr into its full string form, with the
// session's namespace if it has one. A set M flag
// names the sender's mapping, which remote holds; a clear one names ours:
// zenohd refers to a key we declared by our own id (zenoh-rust
// Resource::get_best_key prefers it). Returns ("", false) for an id the
// table does not hold, which a reconnect mid-stream can cause.
func (s *Session) expandKey(we wire.WireExpr, remote *remoteAliases) (string, bool) {
	if we.Scope == 0 {
		return we.Suffix, true
	}
	var base string
	var ok bool
	if we.Mapping {
		base, ok = remote.lookup(we.Scope)
	} else {
		if base, ok = s.localAliasKey(we.Scope); ok {
			base = s.networkKey(base)
		}
	}
	if !ok {
		return "", false
	}
	return base + we.Suffix, true
}

// keyResolution is the outcome of resolveKey.
type keyResolution uint8

const (
	keyResolved       keyResolution = iota
	keyUnknownAlias                 // the id is in neither table
	keyOutOfNamespace               // valid, but not for this session
)

// resolveKey expands a WireExpr and removes the session's namespace. An
// empty key, which undeclarations may carry, stays empty.
func (s *Session) resolveKey(we wire.WireExpr, remote *remoteAliases) (string, keyResolution) {
	full, ok := s.expandKey(we, remote)
	if !ok {
		return "", keyUnknownAlias
	}
	if s.namespace == "" || full == "" {
		return full, keyResolved
	}
	key, ok := keyexpr.StripPrefix(full, s.namespace)
	if !ok {
		s.logger.Debug("ignoring a key outside the namespace", "key", full, "namespace", s.namespace)
		return "", keyOutOfNamespace
	}
	return key, keyResolved
}

// networkKey returns key as other nodes see it, below the namespace.
func (s *Session) networkKey(key string) string {
	if s.namespace == "" {
		return key
	}
	return s.namespace + "/" + key
}
