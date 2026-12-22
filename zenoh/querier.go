package zenoh

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/shirou/zenoh-go-client/internal/session"
)

// QuerierOptions is the per-declare configuration for a Querier. Each
// field has the same semantics as the matching field on GetOptions; a
// Querier applies them as defaults to every Querier.Get call.
type QuerierOptions struct {
	Target           QueryTarget
	HasTarget        bool
	Consolidation    ConsolidationMode
	HasConsolidation bool
	// Timeout is the default per-Get timeout; 0 = the 10 s session
	// default, negative = unbounded (see GetOptions.Timeout).
	Timeout time.Duration

	Priority           Priority
	HasPriority        bool
	CongestionControl  CongestionControl
	HasCongestion      bool
	IsExpress          bool
	AllowedDestination Locality
	AcceptReplies      ReplyKeyExpr

	TimestampInstrumentation TimestampInstrumentation
}

// QuerierGetOptions overrides a subset of the Querier's defaults for one
// Get call. Only the fields with an explicit presence bit (or non-empty
// Parameters) take effect — everything else inherits from the Querier.
type QuerierGetOptions struct {
	Parameters       string
	Consolidation    ConsolidationMode
	HasConsolidation bool
	Target           QueryTarget
	HasTarget        bool
	Timeout          time.Duration
	Budget           uint32
	Buffer           int
	Attachment       ZBytes
	HasAttachment    bool
	Payload          ZBytes
	HasPayload       bool
	Encoding         Encoding
	HasEncoding      bool
	SourceInfo       SourceInfo
	HasSourceInfo    bool

	// The zero value keeps the Querier's.
	TimestampInstrumentation TimestampInstrumentation
}

// Querier is a handle bound to a key expression that can issue repeated Gets
// with the same defaults. It also knows whether queryables match its key; see
// GetMatchingStatus and DeclareMatchingListener. Always call Drop when done.
type Querier struct {
	session    *Session
	keyExpr    KeyExpr
	opts       QuerierOptions
	interestID uint32
	alias      aliasUse
	dropped    atomic.Bool
}

// DeclareQuerier returns a Querier bound to keyExpr.
func (s *Session) DeclareQuerier(keyExpr KeyExpr, opts *QuerierOptions) (*Querier, error) {
	if s.closed.Load() {
		return nil, ErrSessionClosed
	}
	if keyExpr.IsZero() {
		return nil, ErrInvalidKeyExpr
	}
	id := s.inner.IDs().AllocInterestID()
	if opts == nil {
		opts = &QuerierOptions{}
	}

	s.inner.RegisterMatching(id, keyExpr.internalKeyExpr(), session.MatchingQueryables)

	if err := s.inner.SendQuerierInterest(id, keyExpr.internalKeyExpr()); err != nil {
		err = mapSendErr(err)
		s.inner.UnregisterMatching(id)
		return nil, fmt.Errorf("send INTEREST: %w", err)
	}
	q := &Querier{session: s, keyExpr: keyExpr, opts: *opts, interestID: id}
	q.alias.alias = s.acquireAlias(keyExpr)
	return q, nil
}

// KeyExpr returns the querier's bound key expression.
func (q *Querier) KeyExpr() KeyExpr { return q.keyExpr }

// Id returns the querier's network-wide id.
func (q *Querier) Id() EntityGlobalId { return NewEntityGlobalId(q.session.zid, q.interestID) }

// Get queries the Querier's key expression, as Session.Get does. Overrides
// in callOpts (if any) take precedence over the Querier's defaults.
func (q *Querier) Get(callOpts *QuerierGetOptions) (<-chan Reply, error) {
	return q.GetWithContext(context.Background(), callOpts)
}

// GetWithContext is Get with a caller-supplied context.
func (q *Querier) GetWithContext(ctx context.Context, callOpts *QuerierGetOptions) (<-chan Reply, error) {
	alias, ok := q.alias.begin()
	if !ok {
		return nil, ErrAlreadyDropped
	}
	defer q.alias.end(q.session)
	return q.session.GetWithContext(ctx, q.keyExpr, q.mergeGetOptions(callOpts, alias))
}

// Drop undeclares the querier and ends its matching listeners. Safe to call
// multiple times.
func (q *Querier) Drop() {
	if !q.dropped.CompareAndSwap(false, true) {
		return
	}
	q.session.inner.UnregisterMatching(q.interestID)
	// This fails while the link is down, when the other side has already
	// forgotten the interest.
	_ = q.session.inner.SendInterestFinal(q.interestID)
	q.alias.close(q.session)
}

// mergeGetOptions overlays a QuerierGetOptions on the Querier defaults.
func (q *Querier) mergeGetOptions(call *QuerierGetOptions, alias *session.LocalAlias) *GetOptions {
	out := &GetOptions{
		Consolidation:    q.opts.Consolidation,
		HasConsolidation: q.opts.HasConsolidation,
		Target:           q.opts.Target,
		HasTarget:        q.opts.HasTarget,
		Timeout:          q.opts.Timeout,

		Priority:           q.opts.Priority,
		HasPriority:        q.opts.HasPriority,
		CongestionControl:  q.opts.CongestionControl,
		HasCongestion:      q.opts.HasCongestion,
		IsExpress:          q.opts.IsExpress,
		AllowedDestination: q.opts.AllowedDestination,
		AcceptReplies:      q.opts.AcceptReplies,

		TimestampInstrumentation: q.opts.TimestampInstrumentation,

		alias: alias,
	}
	if call == nil {
		return out
	}
	out.Parameters = call.Parameters
	out.Attachment, out.HasAttachment = call.Attachment, call.HasAttachment
	out.Payload, out.HasPayload = call.Payload, call.HasPayload
	out.Encoding, out.HasEncoding = call.Encoding, call.HasEncoding
	out.SourceInfo, out.HasSourceInfo = call.SourceInfo, call.HasSourceInfo
	if call.HasConsolidation {
		out.Consolidation, out.HasConsolidation = call.Consolidation, true
	}
	if call.HasTarget {
		out.Target, out.HasTarget = call.Target, true
	}
	if call.Timeout != 0 {
		out.Timeout = call.Timeout
	}
	if call.Budget > 0 {
		out.Budget = call.Budget
	}
	if call.Buffer != 0 {
		out.Buffer = call.Buffer
	}
	if call.TimestampInstrumentation != (TimestampInstrumentation{}) {
		out.TimestampInstrumentation = call.TimestampInstrumentation
	}
	return out
}
