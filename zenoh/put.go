package zenoh

import (
	"context"
	"errors"
	"sync"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// PutOptions controls a Session.Put / Publisher.Put emission.
//
// Optional fields use a "Has" boolean because Go zero-value semantics
// would otherwise conflate "unset" with "value 0" (e.g. the zero Priority
// is PriorityControl, which is a legitimate value — not "default").
type PutOptions struct {
	Encoding          Encoding
	HasEncoding       bool
	Priority          Priority // must be valid (see Priority.IsValid), else ErrInvalidPriority
	HasPriority       bool
	CongestionControl CongestionControl
	HasCongestion     bool
	IsExpress         bool
	// Attachment is user metadata sent next to the payload (e.g. a
	// W3C traceparent). HasAttachment=false omits it; true with an empty
	// Attachment sends an empty one. In per-call Publisher options,
	// HasAttachment=false keeps the publisher's default instead.
	Attachment    ZBytes
	HasAttachment bool
	// Reliability defaults to ReliabilityReliable.
	Reliability    Reliability
	HasReliability bool
	// TimeStamp is sent with the sample; see Session.NewTimestamp. Without
	// it a router may add its own.
	TimeStamp    TimeStamp
	HasTimeStamp bool
	// AllowedDestination restricts which subscribers get the sample. In
	// per-call Publisher options, LocalityAny keeps the publisher's
	// default.
	AllowedDestination Locality
	SourceInfo         SourceInfo
	HasSourceInfo      bool
	// TimestampInstrumentation makes nodes timestamp the sample on its way;
	// subscribers read the times with Sample.TimestampStack. In per-call
	// Publisher options, the zero value keeps the publisher's default.
	TimestampInstrumentation TimestampInstrumentation

	// alias is the declaring Publisher's key alias; set only by
	// Publisher.mergeOptions, for that publisher's own key.
	alias *session.LocalAlias
}

// Put publishes a PUT sample to keyExpr with the given payload. opts may
// be nil to use defaults. Equivalent to PutWithContext(context.Background(), …).
func (s *Session) Put(keyExpr KeyExpr, payload ZBytes, opts *PutOptions) error {
	return s.PutWithContext(context.Background(), keyExpr, payload, opts)
}

// PutWithContext is Put with a caller-supplied context, which bounds the wait
// for a link that has no room for the sample.
func (s *Session) PutWithContext(ctx context.Context, keyExpr KeyExpr, payload ZBytes, opts *PutOptions) error {
	if err := s.checkUsable(keyExpr); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	msgs := pushMessagesPool.Get().(*pushMessages)
	defer msgs.release()
	body := &msgs.put
	body.Payload, body.Encoding = payload.unsafeBytes(), resolveEncoding(opts)
	if opts != nil {
		var err error
		if body.Extensions, err = sourceInfoExt(opts.SourceInfo, opts.HasSourceInfo); err != nil {
			return err
		}
		if opts.HasAttachment {
			body.SetAttachment(opts.Attachment.unsafeBytes())
		}
		body.Timestamp = timestampToWire(opts.TimeStamp, opts.HasTimeStamp)
	}
	return s.enqueuePush(ctx, keyExpr, body, opts, msgs)
}

// Delete emits a DEL sample on keyExpr. Equivalent to
// DeleteWithContext(context.Background(), …).
func (s *Session) Delete(keyExpr KeyExpr, opts *PutOptions) error {
	return s.DeleteWithContext(context.Background(), keyExpr, opts)
}

// DeleteWithContext is Delete with a caller-supplied context.
func (s *Session) DeleteWithContext(ctx context.Context, keyExpr KeyExpr, opts *PutOptions) error {
	if err := s.checkUsable(keyExpr); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	msgs := pushMessagesPool.Get().(*pushMessages)
	defer msgs.release()
	body := &wire.DelBody{}
	if opts != nil {
		var err error
		if body.Extensions, err = sourceInfoExt(opts.SourceInfo, opts.HasSourceInfo); err != nil {
			return err
		}
		if opts.HasAttachment {
			body.SetAttachment(opts.Attachment.unsafeBytes())
		}
		body.Timestamp = timestampToWire(opts.TimeStamp, opts.HasTimeStamp)
	}
	return s.enqueuePush(ctx, keyExpr, body, opts, msgs)
}

// pushMessages is the memory for what one Put or Delete encodes. Sending
// encodes it before it returns, and local subscribers get only what it
// points to, so it can be reused after that.
type pushMessages struct {
	put           wire.PutBody
	push, aliased wire.Push
	exts          [2]codec.Extension // QoS and timestamp stack
}

var pushMessagesPool = sync.Pool{New: func() any { return new(pushMessages) }}

// release clears m, so that the pool does not keep payloads alive.
func (m *pushMessages) release() {
	*m = pushMessages{}
	pushMessagesPool.Put(m)
}

// enqueuePush sends body, using the zero parts of msgs for the messages
// around it.
func (s *Session) enqueuePush(ctx context.Context, keyExpr KeyExpr, body wire.PushBody, opts *PutOptions, msgs *pushMessages) error {
	// The wire keeps only three bits of priority, so an out-of-range
	// value would be sent as a different priority, or refused by the
	// batcher after local subscribers already saw the sample.
	if opts != nil && opts.HasPriority && !opts.Priority.IsValid() {
		return ErrInvalidPriority
	}
	qos := pushQoS(opts)
	var alias *session.LocalAlias
	var stack *wire.TimestampStack
	dest := LocalityAny
	if opts != nil {
		alias, dest = opts.alias, opts.AllowedDestination
		stack = s.newTimestampStack(opts.TimestampInstrumentation)
	}
	// Receivers read the sample's QoS from this extension, not from the
	// FRAME's.
	exts, err := stack.AppendExt(qos.AppendExt(msgs.exts[:0]))
	if err != nil {
		return err
	}
	// The session dispatches to its own matching subscribers itself. The
	// sample does not come back to them: zenohd's egress_filter holds it
	// back, and the multicast runtime drops FRAMEs from our own address,
	// which it never enters in its peer table.
	if dest != LocalityRemote {
		dispatchLocalPush(s, keyExpr, body, qos.QoS, stack)
	}
	if dest == LocalitySessionLocal {
		return nil
	}
	if alias == nil {
		var done func()
		alias, done = s.useDeclaredAlias(keyExpr)
		defer done()
	}
	push := &msgs.push
	*push = wire.Push{KeyExpr: s.inner.WireExpr(keyExpr.inner), Body: body, Extensions: exts}
	if alias == nil {
		return mapSendErr(s.inner.Broadcast(ctx, push, nil, nil, qos))
	}
	aliased := &msgs.aliased
	*aliased = wire.Push{KeyExpr: aliasedWire(alias), Body: body, Extensions: exts}
	return mapSendErr(s.inner.Broadcast(ctx, push, aliased, alias, qos))
}

// dispatchLocalPush builds a PushSample from the same body bytes the
// wire side carries and feeds it to the inner session's local
// subscriber registry.
func dispatchLocalPush(s *Session, keyExpr KeyExpr, body wire.PushBody, qos wire.QoS, stack *wire.TimestampStack) {
	sample, ok := session.PushSampleFromBody(body)
	if !ok {
		return
	}
	sample.KeyExpr = keyExpr.String()
	sample.ParsedKeyExpr = keyExpr.internalKeyExpr()
	sample.QoS = qos
	sample.TimestampStack = stack
	s.inner.DispatchLocalPush(keyExpr.internalKeyExpr(), sample)
}

// sourceInfoExt returns the SourceInfo extension, or none when has is not
// set.
func sourceInfoExt(si SourceInfo, has bool) ([]codec.Extension, error) {
	if !has {
		return nil, nil
	}
	ext, err := si.toWire().Ext()
	if err != nil {
		return nil, err
	}
	return []codec.Extension{ext}, nil
}

func timestampToWire(ts TimeStamp, has bool) *wire.Timestamp {
	if !has {
		return nil
	}
	return &wire.Timestamp{NTP64: ts.Time(), ZID: ts.Id().toWireID()}
}

// mapSendErr converts the inner session's send errors into the public
// ZError values callers compare against.
func mapSendErr(err error) error {
	switch {
	case errors.Is(err, session.ErrNoTransport):
		return ErrSessionNotReady
	case errors.Is(err, session.ErrConnectionLost):
		return ErrConnectionLost
	}
	return err
}

// resolveEncoding produces a *wire.Encoding from opts, or nil when no
// encoding is set.
func resolveEncoding(opts *PutOptions) *wire.Encoding {
	if opts == nil || !opts.HasEncoding {
		return nil
	}
	w := opts.Encoding.toWire()
	return &w
}

// pushQoS derives how a sample is sent. The defaults are those of
// zenoh-rust: Data priority, dropped on congestion, reliable, not express.
func pushQoS(opts *PutOptions) session.SendQoS {
	if opts == nil {
		return session.SendQoS{QoS: messageQoS(0, false, CongestionControlDefault, false)}
	}
	cc := CongestionControlDefault
	if opts.HasCongestion {
		cc = opts.CongestionControl
	}
	return session.SendQoS{
		QoS:        messageQoS(opts.Priority, opts.HasPriority, cc, opts.IsExpress),
		BestEffort: opts.HasReliability && opts.Reliability == ReliabilityBestEffort,
	}
}

// messageQoS builds the QoS of a message; its priority is PriorityDefault
// unless hasPriority is set.
func messageQoS(prio Priority, hasPriority bool, cc CongestionControl, express bool) wire.QoS {
	if !hasPriority {
		prio = PriorityDefault
	}
	return wire.QoS{Priority: wire.QoSPriority(prio), DontDrop: cc == CongestionControlBlock, Express: express}
}
