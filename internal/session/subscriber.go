package session

import (
	"sync"

	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// PushSample is the internal representation of an inbound PUSH delivery,
// handed to each matching subscriber's DeliverFn. The zenoh package wraps
// it into the public Sample type before reaching user code.
//
// ParsedKeyExpr is the canonical KeyExpr the dispatcher parsed once; the
// zenoh layer reuses it to avoid re-parsing per delivery. KeyExpr is the
// raw suffix text.
//
// Payload aliases the reader buffer unless the subscriber callback copies.
type PushSample struct {
	KeyExpr       string
	ParsedKeyExpr keyexpr.KeyExpr
	Kind          byte // IDDataPut or IDDataDel
	Payload       []byte
	Encoding      *wire.Encoding
	Timestamp     *wire.Timestamp
	// Attachment aliases the reader buffer like Payload.
	Attachment    []byte
	HasAttachment bool
	QoS           wire.QoS
	// SourceInfo is nil when absent. Its ZID aliases the reader buffer.
	SourceInfo *wire.SourceInfo
	// TimestampStack is nil when absent. It is an owned copy.
	TimestampStack *wire.TimestampStack
}

// PushSampleFromBody fills the body-derived fields of a PushSample (Kind,
// Payload, Encoding, Timestamp, Attachment, SourceInfo). ok is false for an unknown
// body type.
func PushSampleFromBody(body wire.PushBody) (sample PushSample, ok bool) {
	switch b := body.(type) {
	case *wire.PutBody:
		sample.Kind = wire.IDDataPut
		sample.Payload = b.Payload
		sample.Encoding = b.Encoding
		sample.Timestamp = b.Timestamp
		sample.Attachment, sample.HasAttachment = b.Attachment()
		sample.SourceInfo = wire.FindSourceInfo(b.Extensions)
	case *wire.DelBody:
		sample.Kind = wire.IDDataDel
		sample.Timestamp = b.Timestamp
		sample.Attachment, sample.HasAttachment = b.Attachment()
		sample.SourceInfo = wire.FindSourceInfo(b.Extensions)
	default:
		return PushSample{}, false
	}
	return sample, true
}

// DeliverFn is what Session.RegisterSubscriber stores for inbound delivery.
type DeliverFn func(PushSample)

// subscriberEntry tracks one registered subscriber.
type subscriberEntry struct {
	keyExpr keyexpr.KeyExpr
	deliver DeliverFn
	origin  Locality
}

func (e *subscriberEntry) matches(pushKE keyexpr.KeyExpr, local bool) bool {
	return e.origin.Accepts(local) && e.keyExpr.Intersects(pushKE)
}

// subscribers is the per-session subscriber registry. Access is serialised
// by mu because inbound dispatch, DeclareSubscriber, and Undeclare touch
// this map concurrently.
type subscribers struct {
	mu   sync.RWMutex
	byID map[uint32]*subscriberEntry
	// gen changes with byID, which outdates the matches in every route.
	gen uint64
}

// RegisterSubscriber adds a subscriber to the session's registry. It gets
// the samples whose key intersects ke and that come from where origin
// allows. RegisterSubscriber does
// NOT send a D_SUBSCRIBER message — the public zenoh.DeclareSubscriber
// layer orchestrates the wire side before/after calling this.
func (s *Session) RegisterSubscriber(id uint32, ke keyexpr.KeyExpr, deliver DeliverFn, origin Locality) {
	reg := s.subs
	reg.mu.Lock()
	reg.byID[id] = &subscriberEntry{keyExpr: ke, deliver: deliver, origin: origin}
	reg.gen++
	reg.mu.Unlock()
}

// UnregisterSubscriber removes a subscriber from the registry and takes back
// the aggregates it was the last match of. That includes one whose own
// declaration could not be sent: an INTEREST may have been answered meanwhile.
func (s *Session) UnregisterSubscriber(id uint32) {
	reg := s.subs
	reg.mu.Lock()
	delete(reg.byID, id)
	reg.gen++
	reg.mu.Unlock()
	s.updateAggregates(wire.IDDeclareSubscriber)
}

// forEachSubscriber invokes fn for every registered subscriber that takes
// samples from other nodes. fn MUST NOT call RegisterSubscriber / UnregisterSubscriber on this session — the
// registry RLock is held. Used by the replay to re-emit D_SUBSCRIBER on a
// fresh link.
func (s *Session) forEachSubscriber(fn func(id uint32, ke keyexpr.KeyExpr)) {
	reg := s.subs
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	for id, sub := range reg.byID {
		if sub.origin.Accepts(false) {
			fn(id, sub.keyExpr)
		}
	}
}

func (s *Session) hasSubscriber(id uint32) bool {
	reg := s.subs
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	_, ok := reg.byID[id]
	return ok
}

// hasLocalMatch reports whether a subscriber gets the samples that this
// session publishes on pushKE.
func (s *Session) hasLocalMatch(pushKE keyexpr.KeyExpr) bool {
	reg := s.subs
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	for _, sub := range reg.byID {
		if sub.matches(pushKE, true) {
			return true
		}
	}
	return false
}

// DispatchLocalPush is the public entry the zenoh-layer Put / Delete
// path calls so a session's own published samples reach its own
// matching subscribers without a wire round-trip. As in zenoh-rust, the
// source session dispatches locally before sending to the wire, and
// zenohd's egress_filter prevents the wire echo from producing a second
// delivery.
func (s *Session) DispatchLocalPush(pushKE keyexpr.KeyExpr, sample PushSample) {
	// Stamping can run the application's callback, so it happens outside the
	// lock, and only for a sample somebody receives.
	if sample.TimestampStack != nil && s.hasLocalMatch(pushKE) {
		sample.TimestampStack = s.Stamp(sample.TimestampStack, wire.InterceptionReceive)
	}
	reg := s.subs
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	for _, sub := range reg.byID {
		if sub.matches(pushKE, true) {
			sub.deliver(sample)
		}
	}
}

// dispatchRoute delivers a sample from another node to every subscriber
// whose key expression intersects the key of rt.
func (s *Session) dispatchRoute(rt *route, sample PushSample) {
	reg := s.subs
	// As in DispatchLocalPush, stamping happens outside the lock.
	if sample.TimestampStack != nil && reg.hasMatches(rt) {
		sample.TimestampStack = s.Stamp(sample.TimestampStack, wire.InterceptionReceive)
	}
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	reg.updateMatches(rt)
	for _, id := range rt.subIDs {
		reg.byID[id].deliver(sample)
	}
}

func (reg *subscribers) hasMatches(rt *route) bool {
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	reg.updateMatches(rt)
	return len(rt.subIDs) > 0
}

// updateMatches walks the registry for the matches of rt if it changed since
// the last time. Must be called with mu held.
func (reg *subscribers) updateMatches(rt *route) {
	if rt.gen == reg.gen {
		return
	}
	rt.subIDs = rt.subIDs[:0]
	for id, sub := range reg.byID {
		if sub.matches(rt.ke, false) {
			rt.subIDs = append(rt.subIDs, id)
		}
	}
	rt.gen = reg.gen
}
