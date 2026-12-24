package session

import (
	"fmt"
	"math"
	"sync"

	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// An INTEREST with the Aggregate option asks for one declaration on exactly
// its own key instead of the matching ones: it exists as long as there is at
// least one match. The publishers and queriers of a zenoh-pico client look
// at no other declaration, and send nothing without it.

// aggregate is the state of one such INTEREST that also covers the future.
type aggregate struct {
	target EntityReplayTarget
	kind   byte // wire.IDDeclareSubscriber or wire.IDDeclareQueryable
	id     uint32
	key    keyexpr.KeyExpr // as on the network, with the namespace

	// mu is held while the state is worked out and sent, so that the last
	// message sent tells the latest state.
	mu        sync.Mutex
	started   bool           // the Current part, if any, is answered
	state     aggregateState // as the other node knows it
	announced bool           // it holds a declaration with this id
	over      bool           // the interest ended
}

type aggregateState struct {
	declared bool
	complete bool // of a queryable: one covers the whole key
}

// maxAggregates bounds the INTERESTs of one link that are tracked here. A node
// has one for each publisher and querier.
const maxAggregates = 1 << 16

var errTooManyAggregates = fmt.Errorf("more than %d aggregated INTERESTs", maxAggregates)

// aggregates holds the aggregates of every link by the id of their INTEREST.
// One for both subscribers and queryables has two.
type aggregates struct {
	mu     sync.Mutex
	byLink map[EntityReplayTarget]map[uint32][]*aggregate
}

// aggregateKinds returns the declaration kinds that f asks to aggregate.
// Tokens are not aggregated; zenoh-rust reports each of them, too.
func aggregateKinds(f wire.InterestFilter) []byte {
	var kinds []byte
	if f.Aggregate && f.Subscribers {
		kinds = append(kinds, wire.IDDeclareSubscriber)
	}
	if f.Aggregate && f.Queryables {
		kinds = append(kinds, wire.IDDeclareQueryable)
	}
	return kinds
}

// newAggregates returns the aggregates that m, whose key is key, asks for.
// Those that cover the future are tracked until m's Final or the end of the
// link. An error means that there are too many.
func (s *Session) newAggregates(m *wire.Interest, key keyexpr.KeyExpr, target EntityReplayTarget) ([]*aggregate, error) {
	kinds := aggregateKinds(m.Filter)
	if len(kinds) == 0 {
		return nil, nil
	}
	if n := len(key.String()); n > math.MaxUint16 {
		// An alias made it longer than a declaration can name.
		s.logger.Warn("dispatch INTEREST: key too long to aggregate", "len", n)
		return nil, nil
	}
	var added []*aggregate
	future := m.Mode&wire.InterestModeFuture != 0
	for _, kind := range kinds {
		a := &aggregate{target: target, kind: kind, key: key}
		if future {
			// Not the id of any entity here, whose undeclaration would end
			// the aggregate as well.
			if kind == wire.IDDeclareSubscriber {
				a.id = s.ids.AllocSubsID()
			} else {
				a.id = s.ids.AllocQblsID()
			}
		}
		added = append(added, a)
	}
	if !future {
		return added, nil
	}
	s.aggregates.mu.Lock()
	defer s.aggregates.mu.Unlock()
	link := s.aggregates.byLink[target]
	if link == nil {
		link = map[uint32][]*aggregate{}
		s.aggregates.byLink[target] = link
	}
	if len(link) >= maxAggregates {
		return nil, errTooManyAggregates
	}
	if m.Mode&wire.InterestModeCurrent == 0 {
		// There is no answer. What exists now is taken as known, and only
		// what changes from here on is sent. This runs on the link's reader,
		// so it must be done before updateAggregates finds a and holds a.mu
		// during a send; a change it misses waits for aggregates.mu.
		for _, a := range added {
			a.started, a.state = true, s.aggregateState(a)
		}
	}
	link[m.InterestID] = added
	return added, nil
}

// takeAggregates stops tracking the aggregates of an INTEREST and returns
// them.
func (s *Session) takeAggregates(target EntityReplayTarget, interestID uint32) []*aggregate {
	s.aggregates.mu.Lock()
	defer s.aggregates.mu.Unlock()
	link := s.aggregates.byLink[target]
	old := link[interestID]
	delete(link, interestID)
	return old
}

// forgetAggregates drops the aggregates of a link that is down.
func (s *Session) forgetAggregates(target EntityReplayTarget) {
	s.aggregates.mu.Lock()
	defer s.aggregates.mu.Unlock()
	delete(s.aggregates.byLink, target)
}

// updateAggregates tells the other nodes what a change among the local
// subscribers or queryables, as kind says, did to their aggregates. Call it
// after the change to the registry.
func (s *Session) updateAggregates(kind byte) {
	var affected []*aggregate
	s.aggregates.mu.Lock()
	for _, link := range s.aggregates.byLink {
		for _, as := range link {
			for _, a := range as {
				if a.kind == kind {
					affected = append(affected, a)
				}
			}
		}
	}
	s.aggregates.mu.Unlock()
	for _, a := range affected {
		// An error means that the link is down, and the aggregate with it.
		_ = s.updateAggregate(a)
	}
}

func (s *Session) updateAggregate(a *aggregate) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.over || !a.started {
		return nil // the answer will tell the latest state
	}
	now := s.aggregateState(a)
	if now == a.state {
		return nil
	}
	a.state = now
	if !now.declared {
		return s.undeclareAggregate(a)
	}
	a.announced = true
	return s.SendControlTo(a.target, a.declaration())
}

// answerAggregate sends the answer to the Current part of the INTEREST m.
func (s *Session) answerAggregate(m *wire.Interest, a *aggregate) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.over {
		return nil
	}
	a.started, a.state = true, s.aggregateState(a)
	if !a.state.declared {
		return nil
	}
	a.announced = true
	msg := a.declaration()
	msg.InterestID, msg.HasInterestID = m.InterestID, true
	return s.SendControlTo(a.target, msg)
}

// endAggregate takes a's declaration back. The other node would remember it
// otherwise, although it is not told about changes any more.
func (s *Session) endAggregate(a *aggregate) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.over = true
	return s.undeclareAggregate(a)
}

func (s *Session) aggregateState(a *aggregate) aggregateState {
	var st aggregateState
	if a.kind == wire.IDDeclareSubscriber {
		s.forEachSubscriber(func(_ uint32, ke keyexpr.KeyExpr) {
			local, ok := s.networkKeyExpr(ke)
			st.declared = st.declared || ok && a.key.Intersects(local)
		})
		return st
	}
	s.forEachQueryable(func(_ uint32, ke keyexpr.KeyExpr, complete bool) {
		if local, ok := s.networkKeyExpr(ke); ok && a.key.Intersects(local) {
			st.declared = true
			st.complete = st.complete || complete && local.Includes(a.key)
		}
	})
	return st
}

// declaration is the message that declares a in the state a.state.
func (a *aggregate) declaration() *wire.Declare {
	w := wire.WireExpr{Suffix: a.key.String()}
	if a.kind == wire.IDDeclareSubscriber {
		return &wire.Declare{Body: wire.NewDeclareSubscriber(a.id, w)}
	}
	return declareQueryableMsg(a.id, w, a.state.complete)
}

// undeclareAggregate takes a's declaration back if there is one.
func (s *Session) undeclareAggregate(a *aggregate) error {
	if !a.announced {
		return nil
	}
	a.announced = false
	kind := wire.IDUndeclareSubscriber
	if a.kind == wire.IDDeclareQueryable {
		kind = wire.IDUndeclareQueryable
	}
	return s.SendControlTo(a.target, &wire.Declare{Body: &wire.UndeclareEntity{
		Kind: kind, EntityID: a.id, WireExpr: wire.WireExpr{Suffix: a.key.String()},
	}})
}

// networkKeyExpr is ke as it is on the network, with the namespace.
func (s *Session) networkKeyExpr(ke keyexpr.KeyExpr) (keyexpr.KeyExpr, bool) {
	if s.namespace == "" {
		return ke, true
	}
	ke, err := keyexpr.New(s.networkKey(ke.String()))
	return ke, err == nil
}
