package session

import (
	"errors"
	"fmt"
	"sync"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// This file builds and sends the control-plane messages that announce
// local entities (DECLARE and INTEREST), and replays them on a fresh link
// or to a newly joined multicast peer. Every entity it replays is tracked
// by a registry of this package: subscribers, queryables, tokens, the
// matching entries of publishers and queriers, and liveliness
// subscribers.

// WireExpr is the full-key WireExpr for ke, in the session's namespace.
func (s *Session) WireExpr(ke keyexpr.KeyExpr) wire.WireExpr {
	return wire.WireExpr{Scope: 0, Suffix: s.networkKey(ke.String())}
}

// tokens tracks the liveliness tokens declared by this session so they
// can be replayed. Unlike subscribers, tokens have no inbound dispatch,
// so this map is their only local state.
type tokens struct {
	mu   sync.Mutex
	byID map[uint32]keyexpr.KeyExpr
}

func (s *Session) regTokens() *tokens {
	s.tokensOnce.Do(func() {
		s.tokens = &tokens{byID: map[uint32]keyexpr.KeyExpr{}}
	})
	return s.tokens
}

// ----------------------------------------------------------------------------
// Message builders
// ----------------------------------------------------------------------------

func (s *Session) declareSubscriberMsg(id uint32, ke keyexpr.KeyExpr) *wire.Declare {
	return &wire.Declare{Body: wire.NewDeclareSubscriber(id, s.WireExpr(ke))}
}

func (s *Session) declareQueryableMsg(id uint32, ke keyexpr.KeyExpr, complete bool) *wire.Declare {
	body := wire.NewDeclareQueryable(id, s.WireExpr(ke))
	if complete {
		body.Extensions = append(body.Extensions, queryableInfoExt(true, 0))
	}
	return &wire.Declare{Body: body}
}

// queryableInfoExt builds the QueryableInfo extension (Z64, id=0x01,
// M=false). Z64 payload layout: flags in the low byte (bit 0 = Complete),
// distance in bits 8 and above (zenoh-codec declare.rs, QueryableInfoType).
func queryableInfoExt(complete bool, distance uint16) codec.Extension {
	v := uint64(distance) << 8
	if complete {
		v |= 1
	}
	return codec.NewZ64Ext(wire.QueryableInfoExtID, false, v)
}

func (s *Session) declareTokenMsg(id uint32, ke keyexpr.KeyExpr) *wire.Declare {
	return &wire.Declare{Body: wire.NewDeclareToken(id, s.WireExpr(ke))}
}

func (s *Session) undeclareMsg(kind byte, id uint32, ke keyexpr.KeyExpr) *wire.Declare {
	return &wire.Declare{Body: &wire.UndeclareEntity{
		Kind:     kind,
		EntityID: id,
		WireExpr: s.WireExpr(ke),
	}}
}

// publisherInterestMsg is INTEREST[Mode=CurrentFuture, K+S, restricted=ke].
// Filter.KeyExprs is set so the router is free to alias the keyExpr
// before sending matching D_SUBSCRIBER back.
func (s *Session) publisherInterestMsg(id uint32, ke keyexpr.KeyExpr) *wire.Interest {
	w := s.WireExpr(ke)
	return &wire.Interest{
		InterestID: id,
		Mode:       wire.InterestModeCurrentFuture,
		Filter:     wire.InterestFilter{KeyExprs: true, Subscribers: true},
		KeyExpr:    &w,
	}
}

// querierInterestMsg is INTEREST[Mode=CurrentFuture, Q, restricted=ke].
func (s *Session) querierInterestMsg(id uint32, ke keyexpr.KeyExpr) *wire.Interest {
	w := s.WireExpr(ke)
	return &wire.Interest{
		InterestID: id,
		Mode:       wire.InterestModeCurrentFuture,
		Filter:     wire.InterestFilter{Queryables: true},
		KeyExpr:    &w,
	}
}

// livelinessSubscriberInterestMsg is INTEREST[Mode=CurrentFuture|Future,
// Filter=KeyExprs+Tokens, restricted=ke].
func (s *Session) livelinessSubscriberInterestMsg(id uint32, ke keyexpr.KeyExpr, history bool) *wire.Interest {
	mode := wire.InterestModeFuture
	if history {
		mode = wire.InterestModeCurrentFuture
	}
	w := s.WireExpr(ke)
	return &wire.Interest{
		InterestID: id,
		Mode:       mode,
		Filter:     wire.InterestFilter{KeyExprs: true, Tokens: true},
		KeyExpr:    &w,
	}
}

// ----------------------------------------------------------------------------
// Sends to every transport
// ----------------------------------------------------------------------------

// The Send* methods only transmit: the caller registers the entity
// separately (RegisterSubscriber, RegisterMatching, ...). Tokens have no
// registry elsewhere, so DeclareToken and UndeclareToken keep both the
// registry and the send.

// SendDeclareSubscriber sends D_SUBSCRIBER for a subscriber already in
// the subscriber registry.
func (s *Session) SendDeclareSubscriber(id uint32, ke keyexpr.KeyExpr) error {
	return s.SendControl(s.declareSubscriberMsg(id, ke))
}

// SendUndeclareSubscriber sends U_SUBSCRIBER.
func (s *Session) SendUndeclareSubscriber(id uint32, ke keyexpr.KeyExpr) error {
	return s.SendControl(s.undeclareMsg(wire.IDUndeclareSubscriber, id, ke))
}

// SendDeclareQueryable sends D_QUERYABLE, with the QueryableInfo
// extension when complete is set.
func (s *Session) SendDeclareQueryable(id uint32, ke keyexpr.KeyExpr, complete bool) error {
	return s.SendControl(s.declareQueryableMsg(id, ke, complete))
}

// SendUndeclareQueryable sends U_QUERYABLE.
func (s *Session) SendUndeclareQueryable(id uint32, ke keyexpr.KeyExpr) error {
	return s.SendControl(s.undeclareMsg(wire.IDUndeclareQueryable, id, ke))
}

// DeclareToken records the liveliness token id for replay and sends its
// D_TOKEN. On a send error the token is forgotten again.
func (s *Session) DeclareToken(id uint32, ke keyexpr.KeyExpr) error {
	reg := s.regTokens()
	reg.mu.Lock()
	reg.byID[id] = ke
	reg.mu.Unlock()
	if err := s.SendControl(s.declareTokenMsg(id, ke)); err != nil {
		reg.mu.Lock()
		delete(reg.byID, id)
		reg.mu.Unlock()
		return err
	}
	return nil
}

// UndeclareToken forgets the token id and sends its U_TOKEN.
func (s *Session) UndeclareToken(id uint32, ke keyexpr.KeyExpr) error {
	reg := s.regTokens()
	reg.mu.Lock()
	delete(reg.byID, id)
	reg.mu.Unlock()
	return s.SendControl(s.undeclareMsg(wire.IDUndeclareToken, id, ke))
}

// SendPublisherInterest sends the INTEREST a publisher uses to learn
// about matching subscribers.
func (s *Session) SendPublisherInterest(id uint32, ke keyexpr.KeyExpr) error {
	return s.SendControl(s.publisherInterestMsg(id, ke))
}

// SendQuerierInterest sends the INTEREST a querier uses to learn about
// matching queryables.
func (s *Session) SendQuerierInterest(id uint32, ke keyexpr.KeyExpr) error {
	return s.SendControl(s.querierInterestMsg(id, ke))
}

// SendLivelinessSubscriberInterest sends the INTEREST of a liveliness
// subscriber; history asks for the currently alive tokens as well.
func (s *Session) SendLivelinessSubscriberInterest(id uint32, ke keyexpr.KeyExpr, history bool) error {
	return s.SendControl(s.livelinessSubscriberInterestMsg(id, ke, history))
}

// SendInterestFinal sends INTEREST[Mode=Final] for id, the tear-down of
// any INTEREST this session owns.
func (s *Session) SendInterestFinal(id uint32) error {
	return s.SendControl(&wire.Interest{InterestID: id, Mode: wire.InterestModeFinal})
}

// ----------------------------------------------------------------------------
// Key aliases
// ----------------------------------------------------------------------------

// DeclareAliasOn sends a's D_KEYEXPR on rt and then lets rt use a, unless
// a was released meanwhile, as when a replay races the last Drop, or rt
// already has it, as when a replay races the first acquire.
//
// The per-link lock orders this with UndeclareAliasOn: a release either
// comes first, and the alias is skipped here, or finds rt marked and
// sends the U_KEYEXPR after this D_KEYEXPR. And an id is freed only
// after its U_KEYEXPR is queued, so a reused id's D_KEYEXPR follows it.
func (s *Session) DeclareAliasOn(rt *Runtime, a *LocalAlias) error {
	rt.LockAliasSends()
	defer rt.UnlockAliasSends()
	if !s.LocalAliasLive(a) || rt.HasAlias(a) {
		return nil
	}
	if err := enqueueAliasDeclare(rt, &wire.DeclareKeyExpr{ExprID: a.ID, Suffix: s.networkKey(a.Key)}); err != nil {
		return err
	}
	rt.MarkAliasDeclared(a)
	return nil
}

// UndeclareAliasOn sends a's U_KEYEXPR on rt if rt was sent its
// D_KEYEXPR.
func (s *Session) UndeclareAliasOn(rt *Runtime, a *LocalAlias) {
	rt.LockAliasSends()
	defer rt.UnlockAliasSends()
	if rt.ForgetAlias(a) {
		_ = enqueueAliasDeclare(rt, &wire.UndeclareKeyExpr{ExprID: a.ID})
	}
}

// enqueueAliasDeclare queues a D_KEYEXPR or U_KEYEXPR on rt.
func enqueueAliasDeclare(rt *Runtime, body wire.DeclareBody) error {
	item, err := aliasDeclareItem(body)
	if err != nil {
		return err
	}
	if !rt.Enqueue(item) {
		return ErrConnectionLost
	}
	return nil
}

// aliasDeclareItem builds the outbound item for a D_KEYEXPR or U_KEYEXPR.
//
// Lanes are batched separately, and an express or fragmented message, or
// a full batch, flushes only its own lane. So a D_KEYEXPR goes out
// express: the writer writes it before it takes the next message from
// the queue, and no later PUSH using the id can reach the wire first. A
// U_KEYEXPR also flushes every lane first, so the messages queued before
// it that use the id are not left behind in a batch.
func aliasDeclareItem(body wire.DeclareBody) (transport.OutboundItem, error) {
	encoded, err := codec.EncodeToBytes(&wire.Declare{Body: body})
	if err != nil {
		return transport.OutboundItem{}, err
	}
	_, undeclare := body.(*wire.UndeclareKeyExpr)
	return transport.OutboundItem{NetworkMsg: &transport.OutboundMessage{
		Encoded:  encoded,
		Priority: wire.QoSPriorityControl,
		Reliable: true,
		Express:  true,
		FlushAll: undeclare,
	}}, nil
}

// ----------------------------------------------------------------------------
// Replay
// ----------------------------------------------------------------------------

// replayEntry is one item in the replay plan. The message is built while
// the registry is snapshotted; send happens after every lock is released.
type replayEntry struct {
	id    uint32
	label string
	send  func() error
}

// ReplayTo emits the catch-up declarations for every live local entity
// to target. Each registry is snapshotted with its own lock released
// before any send fires — holding a registry lock across a blocking
// enqueue would serialise declare / undeclare calls for the full
// duration of replay.
//
// The target is a unicast Runtime (after reconnect, or a newly installed
// peer link) or a mcast.Runtime (to catch a newly discovered multicast
// peer up). Key aliases go first, and only to unicast links: the link can
// use an alias once its D_KEYEXPR is queued. Multicast keeps full keys,
// since a peer that joins later never sees the declaration.
func (s *Session) ReplayTo(target EntityReplayTarget) error {
	if target == nil {
		return ErrNoTransport
	}
	var plan []replayEntry
	add := func(id uint32, label string, msg Message) {
		plan = append(plan, replayEntry{id, label, func() error {
			return s.SendControlTo(target, msg)
		}})
	}

	if rt, ok := target.(*Runtime); ok {
		s.forEachLocalAlias(func(a *LocalAlias) {
			plan = append(plan, replayEntry{uint32(a.ID), "D_KEYEXPR", func() error {
				return s.DeclareAliasOn(rt, a)
			}})
		})
	}
	s.forEachSubscriber(func(id uint32, ke keyexpr.KeyExpr) {
		add(id, "D_SUBSCRIBER", s.declareSubscriberMsg(id, ke))
	})
	s.forEachQueryable(func(id uint32, ke keyexpr.KeyExpr, complete bool) {
		add(id, "D_QUERYABLE", s.declareQueryableMsg(id, ke, complete))
	})
	toks := s.regTokens()
	toks.mu.Lock()
	for id, ke := range toks.byID {
		add(id, "D_TOKEN", s.declareTokenMsg(id, ke))
	}
	toks.mu.Unlock()
	s.forEachMatching(func(id uint32, ke keyexpr.KeyExpr, kind MatchingKind) {
		switch kind {
		case MatchingQueryables:
			add(id, "INTEREST", s.querierInterestMsg(id, ke))
		case MatchingSubscribers:
			add(id, "INTEREST[publisher]", s.publisherInterestMsg(id, ke))
		}
	})
	s.forEachLivelinessSubscriber(func(id uint32, ke keyexpr.KeyExpr, history bool) {
		add(id, "INTEREST[liveliness]", s.livelinessSubscriberInterestMsg(id, ke, history))
	})

	var errs []error
	for _, e := range plan {
		if err := e.send(); err != nil {
			errs = append(errs, fmt.Errorf("%s id=%d: %w", e.label, e.id, err))
		}
	}
	return errors.Join(errs...)
}
