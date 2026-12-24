package session

import (
	"errors"
	"fmt"
	"sync"

	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// This file answers the INTERESTs of other nodes. Every declaration goes
// to every peer anyway, so an INTEREST changes nothing about later ones,
// except when it asks for an aggregate (see aggregate.go).
// Only its Current part needs an answer: the matching declarations, marked
// with the interest's id, and a DeclareFinal. Without the DeclareFinal the
// other node waits until its timeout.

// initialInterestID is the interest every peer is taken to have sent when
// a link between two peers comes up (zenoh-rust hat/peer). Until its
// DeclareFinal arrives, a zenoh-rust peer does not consider the pushed
// declarations complete and asks for them again.
const initialInterestID = 0

func declareFinalMsg(interestID uint32) *wire.Declare {
	return &wire.Declare{InterestID: interestID, HasInterestID: true, Body: &wire.DeclareFinal{}}
}

// maxPendingInterests bounds what a peer that asks but does not read the
// answers can make this node hold. A new link brings one INTEREST for each
// publisher, querier and liveliness subscriber of the peer at once.
const maxPendingInterests = 1 << 16

var errTooManyInterests = fmt.Errorf("more than %d unanswered INTERESTs", maxPendingInterests)

// interestQueue runs the answers to one link's INTERESTs one after another,
// on a goroutine that exists only while there are any. The link's reader
// must not send them itself: two nodes whose readers both wait for room in
// the send queue would block each other.
type interestQueue struct {
	mu      sync.Mutex
	pending []func() error // the first one is running
	failed  bool
}

// add queues answer, unless an earlier one failed. An answer fails when the
// link is down.
func (q *interestQueue) add(answer func() error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failed {
		return nil
	}
	if len(q.pending) >= maxPendingInterests {
		return errTooManyInterests
	}
	q.pending = append(q.pending, answer)
	if len(q.pending) == 1 {
		go q.run(answer)
	}
	return nil
}

func (q *interestQueue) run(answer func() error) {
	for answer != nil {
		answer = q.next(answer())
	}
}

// next removes the answer that ended with err and returns the one to run
// now, or nil.
func (q *interestQueue) next(err error) func() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err != nil {
		q.failed, q.pending = true, nil
		return nil
	}
	q.pending[0] = nil // release what it refers to
	q.pending = q.pending[1:]
	if len(q.pending) == 0 {
		return nil
	}
	return q.pending[0]
}

// onInterest queues the answer to m, which goes to target. An error means
// that the link must be closed: without an answer the peer would wait for
// one as long as the link is up.
func (s *Session) onInterest(m *wire.Interest, target EntityReplayTarget, aliases *remoteAliases, queue *interestQueue) error {
	if target == nil {
		return nil
	}
	// A repeated interest replaces the earlier one with its id, like a Final.
	if old := s.takeAggregates(target, m.InterestID); len(old) > 0 {
		if err := queue.add(func() error {
			for _, a := range old {
				if err := s.endAggregate(a); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if m.Mode&wire.InterestModeCurrentFuture == 0 {
		return nil
	}
	var aggregated []*aggregate
	matches := func(keyexpr.KeyExpr) bool { return true }
	if m.KeyExpr != nil {
		matches = func(keyexpr.KeyExpr) bool { return false }
		full, ok := s.expandKey(*m.KeyExpr, aliases)
		if !ok {
			s.logger.Warn("dispatch INTEREST: unknown alias", "scope", m.KeyExpr.Scope)
		} else if ke, err := keyexpr.New(full); err != nil {
			s.logger.Warn("dispatch INTEREST: unsupported key", "key", full, "err", err)
		} else {
			if aggregated, err = s.newAggregates(m, ke, target); err != nil {
				return err
			}
			matches = func(local keyexpr.KeyExpr) bool {
				local, ok := s.networkKeyExpr(local)
				return ok && ke.Intersects(local)
			}
		}
	}
	if m.Mode&wire.InterestModeCurrent == 0 {
		return nil
	}
	return queue.add(func() error {
		err := s.answerInterest(m, target, aggregated, matches)
		if err != nil {
			s.logger.Debug("answering an INTEREST failed", "err", err)
		}
		if errors.Is(err, ErrConnectionLost) {
			return err
		}
		return nil
	})
}

func (s *Session) answerInterest(m *wire.Interest, target EntityReplayTarget, aggregated []*aggregate, matches func(keyexpr.KeyExpr) bool) error {
	for _, a := range aggregated {
		if err := s.answerAggregate(m, a); err != nil {
			return err
		}
	}
	future := m.Mode&wire.InterestModeFuture != 0
	var answers []localDeclaration
	single := len(aggregated) == 0
	if m.Filter.Subscribers && single {
		s.forEachSubscriber(func(id uint32, ke keyexpr.KeyExpr) {
			if matches(ke) {
				answers = append(answers, s.subscriberDeclaration(id, ke))
			}
		})
	}
	if m.Filter.Queryables && single {
		s.forEachQueryable(func(id uint32, ke keyexpr.KeyExpr, complete bool) {
			if matches(ke) {
				answers = append(answers, s.queryableDeclaration(id, ke, complete))
			}
		})
	}
	if m.Filter.Tokens {
		s.forEachToken(func(id uint32, tok localToken) {
			// A token whose D_TOKEN is still being sent to every peer is
			// left to that one. Reported here first, it would count as an
			// old token, and subscribers without history would miss it.
			if matches(tok.ke) && (tok.announced || !future) {
				answers = append(answers, s.tokenDeclaration(id, tok.ke))
			}
		})
	}
	for _, a := range answers {
		a.msg.InterestID, a.msg.HasInterestID = m.InterestID, true
		if !future {
			// The answer is used once and not remembered, so it needs no
			// undeclaration. Like zenoh-rust's, it has entity id 0.
			a.msg.Body.(*wire.DeclareEntity).EntityID = 0
			a.declared = func() bool { return true }
		}
		if err := s.sendDeclaration(target, a); err != nil {
			return err
		}
	}
	return s.SendControlTo(target, declareFinalMsg(m.InterestID))
}
