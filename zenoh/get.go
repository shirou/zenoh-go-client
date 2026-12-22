package zenoh

import (
	"context"
	"time"

	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// getTimeoutWireGrace is added to opts.Timeout when emitting the wire
// Timeout extension on a REQUEST. The local cancel timer still fires at
// opts.Timeout exactly; the wire value is opts.Timeout + grace so the
// router's cleanup (which emits a synthetic "Timeout" ERR reply when its
// ext_timeout expires) typically fires after our local cancel, and the
// resulting late ERR is dropped by deliverReply's "no such request"
// path. This is best-effort ordering — a local cancel delayed past the
// grace by GC or scheduler jitter would let the ERR through — sized so
// the assumption holds for the wake delays we have measured.
//
// 100ms covers goroutine-wake jitter we have observed in CI under
// -race + CPU pressure (closes lagging the deadline by tens of ms);
// the cost is that a queryable honouring ext_timeout will keep working
// for an extra grace period past the user's deadline.
const getTimeoutWireGrace = 100 * time.Millisecond

// defaultQueryTimeout is applied when a Get's Timeout is left zero,
// mirroring the reference's queries_default_timeout
// (DEFAULT_CONFIG.json5: 10000 ms). Without it, a queryable that never
// sends RESPONSE_FINAL leaks the Get — the reply channel never closes
// and a ranging consumer deadlocks.
const defaultQueryTimeout = 10 * time.Second

// effectiveQueryTimeout resolves the Timeout convention shared by Get,
// Querier, and Liveliness Get: 0 → default, negative → no limit.
func effectiveQueryTimeout(t time.Duration) time.Duration {
	switch {
	case t > 0:
		return t
	case t < 0:
		return 0
	default:
		return defaultQueryTimeout
	}
}

// QueryTarget selects which matching queryables receive a Get. Wire values
// match the spec (query.adoc §QueryTarget Extension).
type QueryTarget uint8

const (
	QueryTargetBestMatching QueryTarget = 0x00 // default — nearest matching queryable
	QueryTargetAll          QueryTarget = 0x01 // all matching queryables
	QueryTargetAllComplete  QueryTarget = 0x02 // all matching queryables whose Complete flag is set

	// QueryTargetDefault mirrors zenoh-go; kept for API parity.
	QueryTargetDefault = QueryTargetBestMatching
)

// Reply is one response delivered to a Get caller. Either the Sample
// accessor returns a data sample, or Err returns an error payload.
type Reply struct {
	keyExpr   KeyExpr
	sample    Sample
	hasSample bool
	errBody   *wire.ErrBody
	stack     *wire.TimestampStack
}

// KeyExpr returns the key expression the replier used.
func (r Reply) KeyExpr() KeyExpr { return r.keyExpr }

// IsOk reports whether this is a data reply (Sample) rather than an error.
func (r Reply) IsOk() bool { return r.hasSample }

// Sample returns the sample and true if this is a data reply; zero Sample
// and false if this is an error reply.
func (r Reply) Sample() (Sample, bool) { return r.sample, r.hasSample }

// Err returns the error payload and true if this is an error reply.
func (r Reply) Err() (ZBytes, Encoding, bool) {
	if r.errBody == nil {
		return ZBytes{}, Encoding{}, false
	}
	enc := Encoding{}
	if r.errBody.Encoding != nil {
		enc = encodingFromWire(*r.errBody.Encoding)
	}
	return NewZBytes(r.errBody.Payload), enc, true
}

// TimestampStack returns the times the query and then this reply, be it data
// or an error, were timestamped on their way, and a bool indicating presence.
// See GetOptions.TimestampInstrumentation.
func (r Reply) TimestampStack() (TimestampStack, bool) { return timestampStackFromWire(r.stack) }

// GetOptions controls a Session.Get call.
type GetOptions struct {
	// Consolidation is the client-side reply consolidation mode.
	// HasConsolidation=false falls back to ConsolidationAuto (= Latest):
	// same-key replies are deduped and only the newest-timestamped one
	// per key is delivered. Set HasConsolidation=true +
	// ConsolidationNone to stream every reply in arrival order instead.
	//
	// Behaviour note: earlier pre-release builds of this library
	// defaulted to streaming. Callers relying on that behaviour must now
	// set HasConsolidation=true + ConsolidationNone explicitly.
	Consolidation    ConsolidationMode
	HasConsolidation bool
	Parameters       string // optional query parameters string

	// Target selects which matching queryables receive the query.
	// HasTarget=false omits the QueryTarget extension and lets the router
	// apply the spec default (BestMatching). Because the zero Target value
	// is also BestMatching, callers who want that explicit must set
	// HasTarget=true.
	Target    QueryTarget
	HasTarget bool

	// Budget caps the number of replies the querier will accept. The
	// value is advertised on the wire so cooperating routers SHOULD stop
	// forwarding further RESPONSE messages after the cap is reached; the
	// client additionally enforces the cap locally, so the reply channel
	// always closes after at most Budget items regardless of whether the
	// router honoured the hint. Zero = unlimited (extension omitted).
	// Spec calls for a non-zero u32.
	Budget uint32

	// Timeout bounds how long the querier waits for replies. Zero = the
	// 10 s default (mirroring the reference's queries_default_timeout) so
	// a queryable that never finalises cannot leak the Get forever; pass
	// a negative value for no querier-side limit. The router MAY still
	// impose its own timeout.
	//
	// The local reply channel always closes after Timeout. The wire-level
	// ext_timeout advertised on the REQUEST is set to Timeout + a small
	// grace margin so a cooperating router's own timeout enforcement
	// strictly follows our local cancel; see getTimeoutWireGrace.
	Timeout time.Duration

	// Buffer is the reply-channel capacity; 0 → default 16. Overflow drops
	// replies silently. A negative Buffer queues replies without limit, so
	// none is dropped; the caller must then read the channel until it
	// closes, or cancel the context.
	Buffer int

	// Attachment is user metadata sent with the query (e.g. a W3C
	// traceparent); the queryable reads it with Query.Attachment.
	Attachment    ZBytes
	HasAttachment bool

	// Payload is sent with the query, together with its Encoding; the
	// queryable reads them with Query.Payload and Query.Encoding. Setting
	// only the encoding sends an empty payload.
	Payload     ZBytes
	HasPayload  bool
	Encoding    Encoding
	HasEncoding bool

	// Priority, CongestionControl and IsExpress apply to the query and to
	// its replies. The defaults are PriorityData, CongestionControlBlock
	// and false.
	Priority          Priority
	HasPriority       bool
	CongestionControl CongestionControl
	HasCongestion     bool
	IsExpress         bool

	// AllowedDestination restricts which queryables get the query.
	AllowedDestination Locality
	// AcceptReplies says which keys replies may use. The default drops
	// those on a key that does not intersect the query's.
	AcceptReplies ReplyKeyExpr

	SourceInfo    SourceInfo
	HasSourceInfo bool

	// TimestampInstrumentation makes nodes timestamp the query and its
	// replies on their way. The queryable reads the times with
	// Query.TimestampStack, the querier with Reply.TimestampStack.
	TimestampInstrumentation TimestampInstrumentation

	// cancelCtx is an optional extra cancellation source merged into the
	// Get's context. Kept unexported so only code built with
	// zenoh_unstable can set it (via the CancellationToken helper in
	// cancellation_token_unstable.go).
	cancelCtx context.Context

	// alias is the declaring Querier's key alias; set only by
	// Querier.mergeGetOptions, for that querier's own key.
	alias *session.LocalAlias
}

// ReplyKeyExpr says which keys a query accepts replies on.
type ReplyKeyExpr uint8

const (
	ReplyKeyExprMatchingQuery ReplyKeyExpr = iota // keys that intersect the query's
	ReplyKeyExprAny                               // any key

	ReplyKeyExprDefault = ReplyKeyExprMatchingQuery
)

// anyKeyParameter is the query parameter that tells queryables about
// ReplyKeyExprAny.
const anyKeyParameter = "_anyke"

// ConsolidationMode mirrors the zenoh-spec ConsolidationMode values.
type ConsolidationMode uint8

const (
	ConsolidationAuto      ConsolidationMode = 0x00
	ConsolidationNone      ConsolidationMode = 0x01
	ConsolidationMonotonic ConsolidationMode = 0x02
	ConsolidationLatest    ConsolidationMode = 0x03
)

// Get sends a REQUEST addressed to keyExpr and returns a channel that
// yields each Reply until RESPONSE_FINAL (at which point the channel
// closes). Equivalent to GetWithContext(context.Background(), …).
//
// The query reaches matching queryables of this session too, unless
// opts.AllowedDestination says otherwise. In peer mode the channel closes
// when every connected peer has answered.
//
// Client-side consolidation is applied in the translator according to
// opts.Consolidation:
//
//	None           — stream every reply in arrival order.
//	Monotonic      — per key, drop replies whose timestamp is ≤ the
//	                 newest one already emitted for that key.
//	Latest / Auto  — buffer every reply and, on RESPONSE_FINAL, emit at
//	                 most one per key (the one with the largest timestamp;
//	                 ties broken by arrival order). Error replies are
//	                 flushed first in arrival order, then data replies in
//	                 first-arrival order.
//
// The consolidation mode is ALSO advertised on the REQUEST so the router
// can short-circuit where possible; the client-side pass is a safety net
// for multi-source deployments and for modes the router elides.
func (s *Session) Get(keyExpr KeyExpr, opts *GetOptions) (<-chan Reply, error) {
	return s.GetWithContext(context.Background(), keyExpr, opts)
}

// GetWithContext is Get with a caller-supplied context. Cancelling ctx
// closes the reply channel on the next reply boundary. opts.Timeout is
// additionally enforced locally as a deadline — a laggy router cannot leak
// the Get forever.
func (s *Session) GetWithContext(ctx context.Context, keyExpr KeyExpr, opts *GetOptions) (<-chan Reply, error) {
	if s.closed.Load() {
		return nil, ErrSessionClosed
	}
	if keyExpr.IsZero() {
		return nil, ErrInvalidKeyExpr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var o GetOptions
	if opts != nil {
		o = *opts
	}
	if o.HasPriority && !o.Priority.IsValid() {
		return nil, ErrInvalidPriority
	}
	req, timeout, err := s.buildRequest(keyExpr, &o)
	if err != nil {
		return nil, err
	}
	stack := s.newTimestampStack(o.TimestampInstrumentation)
	if req.Extensions, err = stack.AppendExt(req.Extensions); err != nil {
		return nil, err
	}
	reqID := s.inner.IDs().AllocRequestID()
	req.RequestID = reqID

	// Merge any unstable CancellationToken context so either source
	// unblocks the Get. stop must be called when the Get finishes so the
	// context.AfterFunc registration on the token doesn't leak.
	stopCancelMerge := func() {}
	if o.cancelCtx != nil {
		ctx, stopCancelMerge = mergeCancelContexts(ctx, o.cancelCtx)
	}

	rawCh := s.inner.RegisterGet(reqID, keyExpr.internalKeyExpr(), o.AcceptReplies == ReplyKeyExprAny, o.Buffer)
	bufSize := 16
	if o.Buffer > 0 {
		bufSize = o.Buffer
	}
	inboundCh := rawCh
	if o.Budget > 0 {
		inboundCh = budgetLimit(ctx, rawCh, o.Budget, bufSize)
	}

	cc := CongestionControlBlock
	if o.HasCongestion {
		cc = o.CongestionControl
	}
	qos := session.SendQoS{QoS: messageQoS(o.Priority, o.HasPriority, cc, o.IsExpress)}
	req.Extensions = append(req.Extensions, qos.Ext())
	var aliased *wire.Request
	if o.alias != nil {
		a := *req
		a.KeyExpr = aliasedWire(o.alias)
		aliased = &a
	}
	if err := s.inner.SendRequest(ctx, req, aliased, o.alias, qos, session.Locality(o.AllowedDestination)); err != nil {
		stopCancelMerge()
		s.inner.CancelGet(reqID)
		return nil, mapSendErr(err)
	}
	if o.AllowedDestination != LocalityRemote {
		local := session.QueryReceived{
			RequestID:      reqID,
			KeyExpr:        keyExpr.String(),
			ParsedKeyExpr:  keyExpr.internalKeyExpr(),
			Target:         req.Target(),
			QoS:            qos.QoS,
			TimestampStack: stack,
		}
		local.SetBody(req.Body)
		s.inner.DispatchQuery(local)
	}

	// Spawn a translator goroutine: internal InboundReply → public Reply.
	// A finaliser goroutine races ctx.Done and the Timeout deadline against
	// RESPONSE_FINAL, cancelling the Get when either fires first. The
	// translator always exits cleanly because CancelGet closes inboundCh.
	out := make(chan Reply, bufSize)
	translatorExited := make(chan struct{})
	if ctx.Done() != nil || timeout > 0 {
		go s.runGetCancel(ctx, timeout, reqID, translatorExited)
	}
	mode := ConsolidationAuto
	if o.HasConsolidation {
		mode = o.Consolidation
	}
	go func() {
		defer stopCancelMerge()
		runReplyTranslator(ctx, inboundCh, out, translatorExited, mode)
		if o.Buffer < 0 {
			// The translator may stop early (context, Budget), but an
			// unlimited queue is only released once it is read to its end.
			s.inner.CancelGet(reqID)
			for range rawCh {
			}
		}
	}()
	return out, nil
}

// buildRequest returns the REQUEST for o, without its id and QoS, and the
// Get's effective timeout (0 for none).
func (s *Session) buildRequest(keyExpr KeyExpr, o *GetOptions) (*wire.Request, time.Duration, error) {
	body := &wire.QueryBody{Parameters: o.Parameters}
	if o.HasConsolidation {
		cm := wire.ConsolidationMode(o.Consolidation)
		body.Consolidation = &cm
	}
	if o.AcceptReplies == ReplyKeyExprAny {
		if body.Parameters != "" {
			body.Parameters += ";"
		}
		body.Parameters += anyKeyParameter
	}
	var err error
	if body.Extensions, err = sourceInfoExt(o.SourceInfo, o.HasSourceInfo); err != nil {
		return nil, 0, err
	}
	if o.HasPayload || o.HasEncoding {
		if err := body.SetValue(o.Encoding.toWire(), o.Payload.unsafeBytes()); err != nil {
			return nil, 0, err
		}
	}
	if o.HasAttachment {
		body.SetAttachment(o.Attachment.unsafeBytes())
	}

	req := &wire.Request{KeyExpr: s.inner.WireExpr(keyExpr.inner), Body: body}
	if o.HasTarget {
		req.Extensions = append(req.Extensions, wire.QueryTargetExt(wire.QueryTarget(o.Target)))
	}
	if o.Budget > 0 {
		req.Extensions = append(req.Extensions, wire.BudgetExt(o.Budget))
	}
	timeout := effectiveQueryTimeout(o.Timeout)
	// Sub-millisecond durations would round to 0 and be confused with
	// "unset", so only emit the Timeout extension when we have at least
	// 1 ms to carry. The local cancel timer still fires for them.
	//
	// The wire value is the user-requested timeout plus a grace margin so
	// the router's own cleanup (zenohd emits a synthetic "Timeout" ERR
	// reply when its ext_timeout fires) typically lands after our local
	// timer. Without the margin both sides race at the same nominal
	// deadline and goroutine-wake jitter on busy hosts can let the
	// router's ERR slip into the reply stream before our local cancel
	// closes it.
	if ms := timeout.Milliseconds(); ms > 0 {
		req.Extensions = append(req.Extensions, wire.TimeoutExt(uint64(ms)+uint64(getTimeoutWireGrace.Milliseconds())))
	}
	return req, timeout, nil
}

// budgetLimit forwards at most n replies from src to a new channel and
// exits once the cap is reached. src is left open; it will close via the
// usual RESPONSE_FINAL / CancelGet / session-close paths, at which point
// any late replies are dropped by the non-blocking send in deliverReply.
// ctx is watched on both receive and send so the goroutine cannot leak
// if the downstream translator stops reading. This keeps the Budget
// contract honest even when the router does not honour the advisory
// SHOULD.
func budgetLimit(ctx context.Context, src <-chan session.InboundReply, n uint32, bufSize int) <-chan session.InboundReply {
	dst := make(chan session.InboundReply, bufSize)
	go func() {
		defer close(dst)
		var count uint32
		for count < n {
			select {
			case r, ok := <-src:
				if !ok {
					return
				}
				select {
				case dst <- r:
					count++
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	return dst
}

// runReplyTranslator reads raw internal replies from inboundCh, applies
// the consolidation mode, and forwards the resulting Replies to out.
// Closes out (and translatorExited) on inboundCh close or ctx cancel.
func runReplyTranslator(ctx context.Context, inboundCh <-chan session.InboundReply,
	out chan<- Reply, translatorExited chan<- struct{}, mode ConsolidationMode) {
	defer close(out)
	defer close(translatorExited)

	switch mode {
	case ConsolidationNone:
		runStreamTranslator(ctx, inboundCh, out)
	case ConsolidationMonotonic:
		runMonotonicTranslator(ctx, inboundCh, out)
	default: // Auto / Latest
		runLatestTranslator(ctx, inboundCh, out)
	}
}

func runStreamTranslator(ctx context.Context, inboundCh <-chan session.InboundReply, out chan<- Reply) {
	streamRepliesGeneric(ctx, inboundCh, out, func(raw session.InboundReply) (Reply, bool) {
		return buildPublicReply(raw), true
	})
}

// runMonotonicTranslator emits a reply only when its timestamp is
// strictly greater than the largest seen so far for that key. Replies
// without a timestamp are always forwarded and never update the per-key
// high-water mark — the "unknown" timestamp is not allowed to poison the
// comparison. A source that never stamps therefore behaves like
// ConsolidationNone, which matches zenoh-rust.
func runMonotonicTranslator(ctx context.Context, inboundCh <-chan session.InboundReply, out chan<- Reply) {
	latest := make(map[string]uint64)
	streamRepliesGeneric(ctx, inboundCh, out, func(raw session.InboundReply) (Reply, bool) {
		reply := buildPublicReply(raw)
		if reply.hasSample {
			if t, hasTS := reply.sample.TimeStamp(); hasTS {
				ts := t.Time()
				key := reply.keyExpr.inner.String()
				if prev, seen := latest[key]; seen && ts <= prev {
					return reply, false
				}
				latest[key] = ts
			}
		}
		return reply, true
	})
}

// streamRepliesGeneric reads inbound events of any type, runs each
// through decide to get the public Reply and a keep flag, and forwards
// accepted ones to out. Exits cleanly on inboundCh close or ctx cancel.
// Shared by the Get / Liveliness-Get translators — only the decide
// closure differs.
func streamRepliesGeneric[In any](ctx context.Context, inboundCh <-chan In,
	out chan<- Reply, decide func(In) (Reply, bool)) {
	for raw := range inboundCh {
		reply, keep := decide(raw)
		if !keep {
			continue
		}
		select {
		case out <- reply:
		case <-ctx.Done():
			return
		}
	}
}

// runLatestTranslator buffers every reply and, once inboundCh closes,
// emits one reply per key — the one whose timestamp is greatest (or the
// last-arriving among those without a timestamp). Error replies are held
// in a separate slice so they always surface intact; keying them on the
// key-expression map would risk collisions with pathological keys.
func runLatestTranslator(ctx context.Context, inboundCh <-chan session.InboundReply, out chan<- Reply) {
	type entry struct {
		reply Reply
		ts    uint64
		hasTS bool
	}
	buf := make(map[string]entry)
	order := make([]string, 0, 8) // preserve first-insertion order for stable flush
	var errReplies []Reply

	take := func(raw session.InboundReply) {
		reply := buildPublicReply(raw)
		if !reply.hasSample {
			errReplies = append(errReplies, reply)
			return
		}
		key := reply.keyExpr.inner.String()
		var ts uint64
		var hasTS bool
		if t, ok := reply.sample.TimeStamp(); ok {
			ts, hasTS = t.Time(), true
		}
		if prev, seen := buf[key]; seen {
			if hasTS && prev.hasTS && ts <= prev.ts {
				return
			}
			// New entry wins (newer timestamp, or prev had no ts).
			buf[key] = entry{reply: reply, ts: ts, hasTS: hasTS}
			return
		}
		buf[key] = entry{reply: reply, ts: ts, hasTS: hasTS}
		order = append(order, key)
	}

	for {
		select {
		case raw, ok := <-inboundCh:
			if !ok {
				// Final — flush errors first (arrival order), then
				// data replies in first-insertion order.
				for _, r := range errReplies {
					select {
					case out <- r:
					case <-ctx.Done():
						return
					}
				}
				for _, k := range order {
					select {
					case out <- buf[k].reply:
					case <-ctx.Done():
						return
					}
				}
				return
			}
			take(raw)
		case <-ctx.Done():
			return
		}
	}
}

// mergeCancelContexts returns a context cancelled when EITHER parent is
// cancelled. The returned stop func releases the AfterFunc watcher and
// cancels the merged context; both are idempotent, so it is safe to call
// even after b has already fired (in which case cancel is a no-op).
func mergeCancelContexts(a, b context.Context) (context.Context, func()) {
	merged, cancel := context.WithCancel(a)
	stopAfterFunc := context.AfterFunc(b, cancel)
	return merged, func() {
		stopAfterFunc()
		cancel()
	}
}

// runGetCancel waits for ctx cancellation, a timeout expiry, or the Get to
// terminate naturally (translatorExited closed). When ctx/timeout fires
// first, it calls CancelGet so the translator exits and the public reply
// channel closes.
func (s *Session) runGetCancel(ctx context.Context, timeout time.Duration, reqID uint32, translatorExited <-chan struct{}) {
	runCancelWatcher(ctx, timeout, translatorExited, func() { s.inner.CancelGet(reqID) })
}

// runCancelWatcher is the shared "race ctx / timer / exited-naturally"
// loop used by Get and Liveliness Get cancel paths. On the first of
// ctx.Done / timeout / translator exit, it invokes onCancel (a no-op
// when the translator finished first).
func runCancelWatcher(ctx context.Context, timeout time.Duration, translatorExited <-chan struct{}, onCancel func()) {
	var timer *time.Timer
	var timerC <-chan time.Time
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		timerC = timer.C
	}
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	select {
	case <-ctx.Done():
		onCancel()
	case <-timerC:
		onCancel()
	case <-translatorExited:
		// Translator already exited; nothing to cancel.
	}
}

func buildPublicReply(raw session.InboundReply) Reply {
	r := Reply{keyExpr: KeyExpr{inner: raw.ParsedKeyExpr}, stack: raw.TimestampStack}
	var body wire.PushBody
	switch {
	case raw.Put != nil:
		body = raw.Put
	case raw.Del != nil:
		body = raw.Del
	default:
		r.errBody = raw.Err
		return r
	}
	ps, _ := session.PushSampleFromBody(body)
	ps.ParsedKeyExpr, ps.QoS, ps.TimestampStack = raw.ParsedKeyExpr, raw.QoS, raw.TimestampStack
	r.sample, r.hasSample = buildSample(ps), true
	return r
}
