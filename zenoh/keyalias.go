package zenoh

import (
	"sync"

	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// A Publisher or Querier declares its key with D_KEYEXPR, as zenoh-rust
// does, so each PUSH or REQUEST names the key by a short id instead of
// the full string. The id is used only on unicast links that have been
// sent the D_KEYEXPR; multicast and links still being caught up get the
// full key.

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

// aliasUse is a Publisher's or Querier's hold on its key alias. Each send
// takes it with begin and returns it with end; close gives the hold back
// once no send is under way, so U_KEYEXPR follows every message that used
// the id. Nothing waits: a handler that runs inside a send and drops its
// publisher does not block, and the send's end releases the alias.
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

func (u *aliasUse) close(s *Session) {
	u.mu.Lock()
	u.closed = true
	a := u.takeIfDone()
	u.mu.Unlock()
	s.releaseAlias(a)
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

// aliasedWire is the WireExpr naming a's key by its id in our mapping.
func aliasedWire(a *session.LocalAlias) wire.WireExpr {
	return wire.WireExpr{Scope: a.ID, Mapping: true}
}
