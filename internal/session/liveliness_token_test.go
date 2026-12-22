package session

import (
	"slices"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/wire"
)

// tokenHarness feeds D_TOKEN / U_TOKEN to a Session the way a link's
// dispatcher does, and records what each liveliness subscriber sees.
type tokenHarness struct {
	t    *testing.T
	s    *Session
	peer wire.ZenohID
	got  map[uint32][]string
}

func newTokenHarness(t *testing.T) *tokenHarness {
	return &tokenHarness{t: t, s: New(), peer: wire.ZenohID{Bytes: []byte{0xaa}}, got: map[uint32][]string{}}
}

// sub registers a subscriber and runs its history replay at once.
func (h *tokenHarness) sub(id uint32, key string, history bool) {
	h.t.Helper()
	h.subPending(id, key, history)()
}

// subPending registers a subscriber and returns its replay unrun, as
// DeclareSubscriber holds it until the INTEREST is sent.
func (h *tokenHarness) subPending(id uint32, key string, history bool) (replay func()) {
	h.t.Helper()
	return h.s.RegisterLivelinessSubscriber(id, mustKE(h.t, key), history, func(ev LivelinessEvent) {
		op := "-"
		if ev.IsAlive {
			op = "+"
		}
		h.got[id] = append(h.got[id], op+ev.KeyExpr)
	})
}

func (h *tokenHarness) declare(interestID *uint32, entityID uint32, key string) {
	h.t.Helper()
	d := &wire.Declare{Body: &wire.DeclareEntity{
		Kind: wire.IDDeclareToken, EntityID: entityID, KeyExpr: wire.WireExpr{Suffix: key},
	}}
	if interestID != nil {
		d.HasInterestID, d.InterestID = true, *interestID
	}
	if err := h.s.onDeclareFromPeer(d, h.peer, newRemoteAliases()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *tokenHarness) undeclare(interestID *uint32, entityID uint32, key string) {
	h.t.Helper()
	d := &wire.Declare{Body: &wire.UndeclareEntity{
		Kind: wire.IDUndeclareToken, EntityID: entityID, WireExpr: wire.WireExpr{Suffix: key},
	}}
	if interestID != nil {
		d.HasInterestID, d.InterestID = true, *interestID
	}
	if err := h.s.onDeclareFromPeer(d, h.peer, newRemoteAliases()); err != nil {
		h.t.Fatal(err)
	}
}

func (h *tokenHarness) want(id uint32, want ...string) {
	h.t.Helper()
	if !slices.Equal(h.got[id], want) {
		h.t.Errorf("subscriber %d got %q, want %q", id, h.got[id], want)
	}
}

// A reply to a liveliness Get goes to that Get only: no subscriber sees
// it, and it does not enter the token table (the router gives these
// replies entity id 0).
func TestLivelinessGetReplyNotFannedOut(t *testing.T) {
	h := newTokenHarness(t)
	h.sub(1, "g/**", false)
	h.sub(2, "g/**", true)
	replies := h.s.RegisterLivelinessQuery(50, 4)

	h.declare(new(uint32(50)), 0, "g/a")
	h.s.finaliseLivelinessQuery(50)
	var got []string
	for ev := range replies {
		got = append(got, ev.KeyExpr)
	}
	if !slices.Equal(got, []string{"g/a"}) {
		t.Errorf("Get replies = %q, want [g/a]", got)
	}
	h.want(1)
	h.want(2)

	// The router announces the undeclaration of a token it never declared
	// to us with entity id 0 and the key in the extension.
	h.undeclare(nil, 0, "g/b")
	h.want(1, "-g/b")
	h.want(2, "-g/b")

	// A late reply to the finished Get is dropped, not cached under id 0.
	h.declare(new(uint32(50)), 0, "g/c")
	h.undeclare(nil, 0, "g/d")
	h.want(1, "-g/b", "-g/d")
	h.want(2, "-g/b", "-g/d")
}

// Current tokens answering a subscriber's INTEREST reach only history
// subscribers, and a token already known is not delivered again.
func TestLivelinessHistoricalAndDedup(t *testing.T) {
	h := newTokenHarness(t)
	h.sub(1, "g/**", false)
	h.declare(nil, 7, "g/a") // future declaration
	h.want(1, "+g/a")

	// A history subscriber gets g/a from the session's table at
	// declaration; the router's reply to its INTEREST repeats id 7 and
	// is deduplicated, and the reply's new token g/b reaches history
	// subscribers only.
	h.sub(2, "g/**", true)
	h.want(2, "+g/a")
	h.declare(new(uint32(2)), 7, "g/a")
	h.declare(new(uint32(2)), 8, "g/b")
	h.want(1, "+g/a")
	h.want(2, "+g/a", "+g/b")

	h.undeclare(nil, 7, "")
	h.want(1, "+g/a", "-g/a")
	h.want(2, "+g/a", "+g/b", "-g/a")
}

// Entity ids are per peer: the same id from two peers names two tokens.
func TestLivelinessTokenIDsPerPeer(t *testing.T) {
	h := newTokenHarness(t)
	h.sub(1, "g/**", false)
	h.declare(nil, 3, "g/a")
	h.peer = wire.ZenohID{Bytes: []byte{0xbb}}
	h.declare(nil, 3, "g/b")
	h.undeclare(nil, 3, "")
	h.want(1, "+g/a", "+g/b", "-g/b")
}

// Without history a subscriber gets no replay of the tokens already
// known, and an undeclaration answering an INTEREST's Current part
// reaches only history subscribers.
func TestLivelinessHistoryFilters(t *testing.T) {
	h := newTokenHarness(t)
	h.declare(nil, 9, "g/a")
	h.sub(1, "g/**", false)
	h.sub(2, "g/**", true)
	h.want(1)
	h.want(2, "+g/a")

	h.undeclare(new(uint32(2)), 9, "")
	h.want(1)
	h.want(2, "+g/a", "-g/a")
}

// A reply carrying a real entity id, to a subscriber dropped before it
// arrived, is remembered: the router later undeclares that token by id
// alone, and other subscribers must still see the Delete.
func TestLivelinessReplyToDroppedSubscriber(t *testing.T) {
	h := newTokenHarness(t)
	h.sub(1, "g/**", false)
	h.declare(new(uint32(2)), 7, "g/a") // subscriber 2 was dropped already
	h.undeclare(nil, 7, "")
	h.want(1, "-g/a")
}

// The replay held for a history subscriber delivers nothing the
// subscriber must not see by the time it runs.
func TestLivelinessPendingReplay(t *testing.T) {
	h := newTokenHarness(t)
	h.declare(nil, 1, "g/a")

	// Dropped first: Drop closes the handler's channel right after
	// unregistering, so a send would panic in real use.
	replay := h.subPending(2, "g/**", true)
	h.s.UnregisterLivelinessSubscriber(2)
	replay()
	h.want(2)

	// Undeclared first: a Put after the Delete would revive the token.
	replay = h.subPending(3, "g/**", true)
	h.undeclare(nil, 1, "")
	replay()
	h.want(3, "-g/a")

	// Id reused for another key after a reset (client reconnect): the
	// snapshot's token is gone, the new one was delivered live already.
	h.declare(nil, 1, "g/b")
	replay = h.subPending(4, "g/**", true)
	h.s.ResetInboundTokens()
	h.declare(nil, 1, "g/c")
	replay()
	h.want(4, "+g/c")
}

// The undeclaration of a token may be repeated without its key.
func TestRepeatedTokenUndeclare(t *testing.T) {
	h := newTokenHarness(t)
	h.sub(1, "g/*", false)
	h.declare(nil, 7, "g/a")
	h.undeclare(nil, 7, "g/a")
	h.undeclare(nil, 7, "")
	h.want(1, "+g/a", "-g/a")
}
