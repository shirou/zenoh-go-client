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
//
// SourceZID is populated when the PUSH was received over a multicast
// transport (so the originating peer's ZID is meaningful and recoverable
// from the datagram source). For unicast PUSHes it is the zero value —
// the unicast Runtime is already keyed by peer ZID, so there is no
// useful additional source information at this level. The field is not
// yet surfaced through the public Sample API; it exists as a hook for
// future per-peer matching-registry accounting and for tests.
type PushSample struct {
	KeyExpr       string
	ParsedKeyExpr keyexpr.KeyExpr
	Kind          byte // IDDataPut or IDDataDel
	Payload       []byte
	Encoding      *wire.Encoding
	Timestamp     *wire.Timestamp
	SourceZID     wire.ZenohID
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
	id      uint32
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
}

func (s *Session) regSubscribers() *subscribers {
	s.subsOnce.Do(func() {
		s.subs = &subscribers{byID: map[uint32]*subscriberEntry{}}
	})
	return s.subs
}

// RegisterSubscriber adds a subscriber to the session's registry. It gets
// the samples whose key intersects ke and that come from where origin
// allows. RegisterSubscriber does
// NOT send a D_SUBSCRIBER message — the public zenoh.DeclareSubscriber
// layer orchestrates the wire side before/after calling this.
func (s *Session) RegisterSubscriber(id uint32, ke keyexpr.KeyExpr, deliver DeliverFn, origin Locality) {
	reg := s.regSubscribers()
	reg.mu.Lock()
	reg.byID[id] = &subscriberEntry{id: id, keyExpr: ke, deliver: deliver, origin: origin}
	reg.mu.Unlock()
}

// UnregisterSubscriber removes a subscriber from the registry. Returns
// the previously stored entry (nil if none).
func (s *Session) UnregisterSubscriber(id uint32) {
	reg := s.regSubscribers()
	reg.mu.Lock()
	delete(reg.byID, id)
	reg.mu.Unlock()
}

// forEachSubscriber invokes fn for every registered subscriber that takes
// samples from other nodes. fn MUST NOT call RegisterSubscriber / UnregisterSubscriber on this session — the
// registry RLock is held. Used by the replay to re-emit D_SUBSCRIBER on a
// fresh link.
func (s *Session) forEachSubscriber(fn func(id uint32, ke keyexpr.KeyExpr)) {
	reg := s.regSubscribers()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	for id, sub := range reg.byID {
		if sub.origin.Accepts(false) {
			fn(id, sub.keyExpr)
		}
	}
}

func (s *Session) hasSubscriber(id uint32) bool {
	reg := s.regSubscribers()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	_, ok := reg.byID[id]
	return ok
}

func (s *Session) hasMatchingSubscriber(pushKE keyexpr.KeyExpr, local bool) bool {
	reg := s.regSubscribers()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	for _, sub := range reg.byID {
		if sub.matches(pushKE, local) {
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
//
// SourceZID identifies the publishing session as the source for any
// downstream per-peer accounting; callers pass their own ZID.
func (s *Session) DispatchLocalPush(pushKE keyexpr.KeyExpr, sample PushSample) {
	s.dispatchPush(pushKE, sample, true)
}

// dispatchPush routes a PUSH to every subscriber whose key expression
// intersects the push's key. local says this session published it. The registry is walked linearly;
// a trie can replace it once the subscriber count justifies the cost.
func (s *Session) dispatchPush(pushKE keyexpr.KeyExpr, sample PushSample, local bool) {
	// Stamping can run the application's callback, so it happens outside the
	// lock, and only for a sample somebody receives.
	if sample.TimestampStack != nil && s.hasMatchingSubscriber(pushKE, local) {
		sample.TimestampStack = s.Stamp(sample.TimestampStack, wire.InterceptionReceive)
	}
	reg := s.regSubscribers()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	for _, sub := range reg.byID {
		if sub.matches(pushKE, local) {
			sub.deliver(sample)
		}
	}
}
