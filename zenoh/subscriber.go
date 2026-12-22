package zenoh

import (
	"fmt"
	"sync/atomic"

	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// Subscriber is a receiver bound to a key expression. Construct via
// Session.DeclareSubscriber.
//
// Always call Drop when done. Forgetting to Drop leaks the dispatcher
// goroutine(s) owned by the Handler (Closure keeps one running per
// subscriber; Fifo/Ring leak the delivery channel). There is no finalizer
// fallback — Drop is mandatory.
type Subscriber struct {
	session *Session
	keyExpr KeyExpr
	id      uint32
	origin  Locality

	// handle is whatever the Handler.Attach returned — typically a
	// <-chan Sample for FifoChannel / RingChannel, nil for Closure.
	handle  any
	dropFn  func()
	dropped atomic.Bool
}

// SubscriberOptions controls DeclareSubscriber.
type SubscriberOptions struct {
	// AllowedOrigin restricts which sessions the samples may come from.
	AllowedOrigin Locality
}

// DeclareSubscriber registers a subscriber on keyExpr. Samples whose key
// intersects it are delivered to the given handler. At most one opts is
// used; without one, or with nil, the defaults apply.
func (s *Session) DeclareSubscriber(keyExpr KeyExpr, handler Handler[Sample], opts ...*SubscriberOptions) (*Subscriber, error) {
	if s.closed.Load() {
		return nil, ErrSessionClosed
	}
	if keyExpr.IsZero() {
		return nil, ErrInvalidKeyExpr
	}

	origin := LocalityAny
	if len(opts) > 0 && opts[0] != nil {
		origin = opts[0].AllowedOrigin
	}

	deliver, handlerDrop, handle := handler.Attach()
	id := s.inner.IDs().AllocSubsID()

	// Adapter: internal PushSample → public Sample → user deliver.
	internalDeliver := func(p session.PushSample) {
		deliver(buildSample(p))
	}
	s.inner.RegisterSubscriber(id, keyExpr.internalKeyExpr(), internalDeliver, session.Locality(origin))

	// Emit D_SUBSCRIBER to the peer so the router starts forwarding PUSH
	// messages matching this key.
	if origin != LocalitySessionLocal {
		if err := mapSendErr(s.inner.SendDeclareSubscriber(id, keyExpr.internalKeyExpr())); err != nil {
			s.inner.UnregisterSubscriber(id)
			handlerDrop()
			return nil, fmt.Errorf("send D_SUBSCRIBER: %w", err)
		}
	}

	return &Subscriber{
		session: s,
		keyExpr: keyExpr,
		id:      id,
		origin:  origin,
		handle:  handle,
		dropFn:  handlerDrop,
	}, nil
}

// KeyExpr returns the subscriber's bound key expression.
func (s *Subscriber) KeyExpr() KeyExpr { return s.keyExpr }

// Id returns the subscriber's network-wide id.
func (s *Subscriber) Id() EntityGlobalId { return NewEntityGlobalId(s.session.zid, s.id) }

// Handler returns the user-facing handle from the Handler.Attach call.
// For FifoChannel/RingChannel this is a <-chan Sample; for Closure it is nil.
func (s *Subscriber) Handler() any { return s.handle }

// Drop undeclares the subscriber and releases its dispatcher goroutine.
// Safe to call multiple times; subsequent calls are no-ops.
func (s *Subscriber) Drop() {
	if !s.dropped.CompareAndSwap(false, true) {
		return
	}
	s.session.inner.UnregisterSubscriber(s.id)
	// Best-effort U_SUBSCRIBER emission. If the link is already gone, the
	// router cleaned up when our session dropped.
	if s.origin != LocalitySessionLocal {
		_ = s.session.inner.SendUndeclareSubscriber(s.id, s.keyExpr.internalKeyExpr())
	}
	if s.dropFn != nil {
		s.dropFn()
	}
}

// buildSample converts an internal PushSample to a public Sample. The
// internal PushSample.Payload may alias the reader buffer, so we copy.
// ParsedKeyExpr is reused directly to avoid re-parsing a string the
// dispatcher already validated.
func buildSample(p session.PushSample) Sample {
	out := Sample{
		keyExpr: KeyExpr{inner: p.ParsedKeyExpr},
		payload: NewZBytes(p.Payload),
		qos:     p.QoS,
		stack:   p.TimestampStack,
	}
	if p.Kind == wire.IDDataDel {
		out.kind = SampleKindDelete
	} else {
		out.kind = SampleKindPut
	}
	if p.Encoding != nil {
		out.encoding = encodingFromWire(*p.Encoding)
		out.hasEnc = true
	}
	if p.Timestamp != nil {
		out.ts = NewTimeStamp(p.Timestamp.NTP64, IdFromWireID(p.Timestamp.ZID))
		out.hasTS = true
	}
	if p.HasAttachment {
		out.att, out.hasAtt = NewZBytes(p.Attachment), true
	}
	out.src, out.hasSrc = sourceInfoFromWire(p.SourceInfo)
	return out
}
