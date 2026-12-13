package zenoh

import (
	"context"
	"errors"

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

	// alias is the declaring Publisher's key alias; set only by
	// Publisher.mergeOptions, for that publisher's own key.
	alias *session.LocalAlias
}

// Put publishes a PUT sample to keyExpr with the given payload. opts may
// be nil to use defaults. Equivalent to PutWithContext(context.Background(), …).
func (s *Session) Put(keyExpr KeyExpr, payload ZBytes, opts *PutOptions) error {
	return s.PutWithContext(context.Background(), keyExpr, payload, opts)
}

// PutWithContext is Put with a caller-supplied context. The context is
// checked before enqueue and, when the outbound queue is momentarily
// full, while waiting for a slot — so a slow consumer cannot pin the
// caller forever.
func (s *Session) PutWithContext(ctx context.Context, keyExpr KeyExpr, payload ZBytes, opts *PutOptions) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	if keyExpr.IsZero() {
		return ErrInvalidKeyExpr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	body := &wire.PutBody{
		Payload:  payload.unsafeBytes(),
		Encoding: resolveEncoding(opts),
	}
	if opts != nil && opts.HasAttachment {
		body.SetAttachment(opts.Attachment.unsafeBytes())
	}
	return s.enqueuePush(ctx, keyExpr, body, opts)
}

// Delete emits a DEL sample on keyExpr. Equivalent to
// DeleteWithContext(context.Background(), …).
func (s *Session) Delete(keyExpr KeyExpr, opts *PutOptions) error {
	return s.DeleteWithContext(context.Background(), keyExpr, opts)
}

// DeleteWithContext is Delete with a caller-supplied context.
func (s *Session) DeleteWithContext(ctx context.Context, keyExpr KeyExpr, opts *PutOptions) error {
	if s.closed.Load() {
		return ErrSessionClosed
	}
	if keyExpr.IsZero() {
		return ErrInvalidKeyExpr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	body := &wire.DelBody{}
	if opts != nil && opts.HasAttachment {
		body.SetAttachment(opts.Attachment.unsafeBytes())
	}
	return s.enqueuePush(ctx, keyExpr, body, opts)
}

func (s *Session) enqueuePush(ctx context.Context, keyExpr KeyExpr, body wire.PushBody, opts *PutOptions) error {
	// The wire keeps only three bits of priority, so an out-of-range
	// value would be sent as a different priority, or refused by the
	// batcher after local subscribers already saw the sample.
	if opts != nil && opts.HasPriority && !opts.Priority.IsValid() {
		return ErrInvalidPriority
	}
	push := &wire.Push{KeyExpr: keyExpr.toWire(), Body: body}
	var alias *session.LocalAlias
	if opts != nil {
		alias = opts.alias
	}
	prio, reliable, express := pushQoS(opts)
	// Receiver-visible Sample.priority / congestion_control / express is
	// read from the Push-level QoS ext, not the Frame-level one. Omitted
	// on default values to match zenoh-rust's wire.
	if prio != wire.QoSPriorityDefault || reliable || express {
		q := wire.QoS{Priority: prio, DontDrop: reliable, Express: express}
		push.Extensions = []codec.Extension{codec.NewZ64Ext(wire.ExtIDQoS, false, q.EncodeZ64())}
	}
	// Local self-delivery, matching rust's default Locality::Any: the
	// source session dispatches to its own matching subscribers before
	// (or instead of) any wire echo. zenohd's egress_filter prevents
	// the wire roundtrip from re-firing them; in peer-multicast our
	// LoopbackDisabled+self-ZID guards do the same. The source is our
	// own ZID — used by the matching dedup if a remote subscriber path
	// later observes a same-(srcZID,id) U_SUBSCRIBER from us.
	dispatchLocalPush(s, keyExpr, body)
	if alias == nil {
		return s.enqueueNetwork(ctx, push, prio, reliable, express)
	}
	aliased := *push
	aliased.KeyExpr = aliasedWire(alias)
	return s.enqueueNetworkAliased(ctx, push, &aliased, alias, prio, reliable, express)
}

// dispatchLocalPush builds a PushSample from the same body bytes the
// wire side carries and feeds it to the inner session's local
// subscriber registry.
func dispatchLocalPush(s *Session, keyExpr KeyExpr, body wire.PushBody) {
	sample, ok := session.PushSampleFromBody(body)
	if !ok {
		return
	}
	sample.KeyExpr = keyExpr.String()
	sample.ParsedKeyExpr = keyExpr.internalKeyExpr()
	sample.SourceZID = s.zid.ToWireID()
	s.inner.DispatchLocalPush(keyExpr.internalKeyExpr(), sample)
}

// The enqueue helpers below hand messages to the inner session's
// outbound fan-out and translate its errors into the public ones.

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

// enqueueControl emits a control-plane message to every transport.
func (s *Session) enqueueControl(msg codec.Encoder) error {
	return mapSendErr(s.inner.SendControl(msg))
}

// enqueueControlOn emits a control-plane message to one replay target.
func (s *Session) enqueueControlOn(target session.EntityReplayTarget, msg codec.Encoder) error {
	return mapSendErr(s.inner.SendControlTo(target, msg))
}

// enqueueNetwork sends msg to every transport.
func (s *Session) enqueueNetwork(ctx context.Context, msg codec.Encoder, prio wire.QoSPriority, reliable, express bool) error {
	return mapSendErr(s.inner.Broadcast(ctx, msg, nil, nil, prio, reliable, express))
}

// enqueueNetworkAliased is enqueueNetwork for a message that can also
// name its key by alias: aliasedMsg goes to the unicast links that have
// alias, msg everywhere else.
func (s *Session) enqueueNetworkAliased(ctx context.Context, msg, aliasedMsg codec.Encoder, alias *session.LocalAlias, prio wire.QoSPriority, reliable, express bool) error {
	return mapSendErr(s.inner.Broadcast(ctx, msg, aliasedMsg, alias, prio, reliable, express))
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

// pushQoS derives (priority, reliable, express) from PutOptions.
//
// Defaults (no opts or all unset): Data priority, best-effort, not express.
// HasCongestion + Block flips reliable=true (maps to D=1 on the wire QoS
// extension). Express bypasses batching.
func pushQoS(opts *PutOptions) (wire.QoSPriority, bool, bool) {
	prio := wire.QoSPriorityData
	reliable := false
	express := false
	if opts == nil {
		return prio, reliable, express
	}
	if opts.HasPriority {
		prio = wire.QoSPriority(opts.Priority)
	}
	if opts.HasCongestion && opts.CongestionControl == CongestionControlBlock {
		reliable = true
	}
	if opts.IsExpress {
		express = true
	}
	return prio, reliable, express
}
