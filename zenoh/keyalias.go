package zenoh

import (
	"fmt"
	"sync"

	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// A Publisher or Querier declares its key with D_KEYEXPR, as zenoh-rust
// does, and so does Session.DeclareKeyExpr, so each PUSH or REQUEST names the
// key by a short id instead of the full string. The id is used only on
// unicast links that have been sent the D_KEYEXPR; multicast and links still
// being caught up get the full key.

// acquireAlias holds the alias for ke, declaring it on every live link
// when it is new. nil means aliases are disabled or no id was free;
// callers then send the key in full.
func (s *Session) acquireAlias(ke KeyExpr) *session.LocalAlias {
	if s.cfg.DisableKeyAliases {
		return nil
	}
	a, created := s.inner.AcquireLocalAlias(ke.String())
	if a == nil {
		s.inner.Logger().Warn("no free key alias id; sending the full key", "key", ke.String())
		return nil
	}
	if created {
		for _, rt := range s.snapshotAllRuntimes() {
			_ = s.inner.DeclareAliasOn(rt, a)
		}
	}
	return a
}

// releaseAlias drops a hold on a and, when it was the last, sends
// U_KEYEXPR on each link that was sent the D_KEYEXPR, then lets the id
// be reused.
func (s *Session) releaseAlias(a *session.LocalAlias) {
	if a == nil || !s.inner.ReleaseLocalAlias(a) {
		return
	}
	for _, rt := range s.snapshotAllRuntimes() {
		s.inner.UndeclareAliasOn(rt, a)
	}
	s.inner.FreeLocalAlias(a)
}

// aliasUse is the hold of a Publisher, Querier or keyDeclaration on its key
// alias. Each send takes it with begin and returns it with end; close gives
// the hold back once no send is under way, so U_KEYEXPR follows every message
// that used the id. Nothing waits: a handler that runs inside a send and
// drops its publisher does not block, and the send's end releases the alias.
type aliasUse struct {
	mu       sync.Mutex
	alias    *session.LocalAlias
	inflight int
	closed   bool
}

// begin returns the alias for one send, which may be nil, or ok=false
// once closed.
func (u *aliasUse) begin() (a *session.LocalAlias, ok bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return nil, false
	}
	u.inflight++
	return u.alias, true
}

func (u *aliasUse) end(s *Session) {
	u.mu.Lock()
	u.inflight--
	a := u.takeIfDone()
	u.mu.Unlock()
	s.releaseAlias(a)
}

// close reports whether it was the first call.
func (u *aliasUse) close(s *Session) bool {
	u.mu.Lock()
	first := !u.closed
	u.closed = true
	a := u.takeIfDone()
	u.mu.Unlock()
	s.releaseAlias(a)
	return first
}

// takeIfDone hands out the alias for release once closed and idle, and
// only once. Must be called with mu held.
func (u *aliasUse) takeIfDone() *session.LocalAlias {
	if !u.closed || u.inflight > 0 {
		return nil
	}
	a := u.alias
	u.alias = nil
	return a
}

// keyDeclaration is what the copies of a KeyExpr returned by DeclareKeyExpr
// share.
type keyDeclaration struct {
	owner *sessionMark
	alias aliasUse
}

// sessionMark identifies a Session by its address. A KeyExpr can outlive the
// session that declared it and must not keep all of it in memory.
type sessionMark struct{ _ byte }

// DeclareKeyExpr returns keyExpr in a form that Put, Delete and Get of this
// session send as a short id instead of the full key, which makes frequent
// messages on a long key smaller. Every other use of it, also with another
// session, is that of a plain KeyExpr. A Publisher or Querier does the same
// for its own key by itself.
//
// Call UndeclareKeyExpr when done, unless the session ends anyway.
func (s *Session) DeclareKeyExpr(keyExpr KeyExpr) (KeyExpr, error) {
	if err := s.checkUsable(keyExpr); err != nil {
		return KeyExpr{}, err
	}
	d := &keyDeclaration{owner: s.mark}
	d.alias.alias = s.acquireAlias(keyExpr)
	return KeyExpr{inner: keyExpr.inner, decl: d}, nil
}

// UndeclareKeyExpr ends the declaration of a KeyExpr that DeclareKeyExpr of
// this session returned. The value and its copies stay valid as plain ones. A
// second call returns ErrAlreadyDropped.
func (s *Session) UndeclareKeyExpr(keyExpr KeyExpr) error {
	if keyExpr.decl == nil || keyExpr.decl.owner != s.mark {
		return fmt.Errorf("zenoh: key expression %q was not declared by this session", keyExpr)
	}
	if !keyExpr.decl.alias.close(s) {
		return ErrAlreadyDropped
	}
	return nil
}

// useDeclaredAlias returns the alias of a declared keyExpr for one send, or
// nil if there is none to use. done must be called after the send.
func (s *Session) useDeclaredAlias(keyExpr KeyExpr) (a *session.LocalAlias, done func()) {
	if d := keyExpr.decl; d != nil && d.owner == s.mark {
		if a, ok := d.alias.begin(); ok {
			return a, func() { d.alias.end(s) }
		}
	}
	return nil, func() {}
}

// aliasedWire is the WireExpr naming a's key by its id in our mapping.
func aliasedWire(a *session.LocalAlias) wire.WireExpr {
	return wire.WireExpr{Scope: a.ID, Mapping: true}
}
