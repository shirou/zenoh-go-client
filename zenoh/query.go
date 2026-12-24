package zenoh

import (
	"strings"
	"sync/atomic"

	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// Query is one inbound query delivered to a Queryable. Reply, ReplyDel and
// ReplyErr answer the querier until Drop ends the query; after that they
// return ErrAlreadyDropped. Its methods may be called from any goroutine.
//
// Replies go out on the link the query came on. Once that is lost they fail
// with ErrConnectionLost, even after a reconnect: the querier has given up on
// them by then.
type Query struct {
	session *Session
	raw     session.QueryReceived
	dropped atomic.Bool
}

// Drop ends the query: it tells the querier that no more replies come from
// this queryable. Without it the querier waits until its timeout. Call it
// after the last Reply has returned; further calls do nothing.
//
// A query passed to a QueryHandler is dropped when the handler returns.
func (q *Query) Drop() {
	if q.dropped.CompareAndSwap(false, true) {
		q.session.inner.FinishQuery(&q.raw)
	}
}

// reject ends a query that no handler has room for with an error reply, so
// that the querier can tell it from one that found nothing. The error is not
// dropped on congestion, for the same reason.
func (q *Query) reject() {
	q.raw.QoS.DontDrop = true
	_ = q.ReplyErr(NewZBytesFromString("queryable is overloaded"), nil)
	q.Drop()
}

// KeyExpr returns the query's target key expression.
func (q *Query) KeyExpr() KeyExpr { return KeyExpr{inner: q.raw.ParsedKeyExpr} }

// Parameters returns the query's parameters string (may be empty).
func (q *Query) Parameters() string { return q.raw.Parameters }

// Attachment returns the attachment the querier sent and a bool
// indicating presence.
func (q *Query) Attachment() (ZBytes, bool) {
	return NewZBytes(q.raw.Attachment), q.raw.HasAttachment
}

// Payload returns the payload the querier sent and a bool indicating
// presence.
func (q *Query) Payload() (ZBytes, bool) { return NewZBytes(q.raw.Payload), q.raw.HasPayload }

// Encoding returns the encoding of the query's payload. The bool is false
// when the query carries no payload.
func (q *Query) Encoding() (Encoding, bool) {
	return encodingFromWire(q.raw.Encoding), q.raw.HasPayload
}

// SourceInfo returns the source information the querier attached and a
// bool indicating presence.
func (q *Query) SourceInfo() (SourceInfo, bool) { return sourceInfoFromWire(q.raw.SourceInfo) }

// TimestampStack returns the times the query was timestamped on its way and
// a bool indicating presence; see GetOptions.TimestampInstrumentation. The
// query's replies continue it.
func (q *Query) TimestampStack() (TimestampStack, bool) {
	return timestampStackFromWire(q.raw.TimestampStack)
}

// Priority returns the query's priority. Its replies use the same one.
func (q *Query) Priority() Priority { return Priority(q.raw.QoS.Priority) }

// CongestionControl returns the query's congestion control. Its replies
// use the same one.
func (q *Query) CongestionControl() CongestionControl {
	if q.raw.QoS.DontDrop {
		return CongestionControlBlock
	}
	return CongestionControlDrop
}

// IsExpress reports whether the query, and so its replies, are sent
// without batching.
func (q *Query) IsExpress() bool { return q.raw.QoS.Express }

// AcceptsReplies says which keys the querier accepts replies on.
func (q *Query) AcceptsReplies() ReplyKeyExpr {
	for p := range strings.SplitSeq(q.raw.Parameters, ";") {
		if name, _, _ := strings.Cut(p, "="); name == anyKeyParameter {
			return ReplyKeyExprAny
		}
	}
	return ReplyKeyExprMatchingQuery
}

// QueryReplyOptions sets per-reply fields. A nil *QueryReplyOptions is
// treated as "all defaults".
type QueryReplyOptions struct {
	Encoding     Encoding
	HasEncoding  bool
	TimeStamp    TimeStamp
	HasTimeStamp bool
	// The querier reads Attachment with Sample.Attachment on the Reply.
	Attachment    ZBytes
	HasAttachment bool
	// IsExpress sends the reply without batching. The rest of its QoS is
	// the query's.
	IsExpress     bool
	SourceInfo    SourceInfo
	HasSourceInfo bool
}

// Reply answers the query with a sample of kind Put.
//
// A single query may receive multiple Reply / ReplyDel calls.
//
// keyExpr must intersect the query's key expression, or Reply returns
// ErrReplyKeyMismatch, unless the querier accepts any key (see
// AcceptsReplies). The same goes for ReplyDel.
func (q *Query) Reply(keyExpr KeyExpr, payload ZBytes, opts *QueryReplyOptions) error {
	if err := q.checkReplyKey(keyExpr); err != nil {
		return err
	}
	put := &wire.PutBody{
		Payload:  payload.unsafeBytes(),
		Encoding: encodingFromOpts(opts),
	}
	if opts == nil {
		return q.sendResponse(keyExpr, &wire.ReplyBody{Inner: put}, false)
	}
	var err error
	if put.Extensions, err = sourceInfoExt(opts.SourceInfo, opts.HasSourceInfo); err != nil {
		return err
	}
	if opts.HasAttachment {
		put.SetAttachment(opts.Attachment.unsafeBytes())
	}
	put.Timestamp = timestampToWire(opts.TimeStamp, opts.HasTimeStamp)
	return q.sendResponse(keyExpr, &wire.ReplyBody{Inner: put}, opts.IsExpress)
}

// ReplyDel answers the query with a sample of kind Delete.
func (q *Query) ReplyDel(keyExpr KeyExpr, opts *QueryReplyOptions) error {
	if err := q.checkReplyKey(keyExpr); err != nil {
		return err
	}
	del := &wire.DelBody{}
	if opts == nil {
		return q.sendResponse(keyExpr, &wire.ReplyBody{Inner: del}, false)
	}
	var err error
	if del.Extensions, err = sourceInfoExt(opts.SourceInfo, opts.HasSourceInfo); err != nil {
		return err
	}
	if opts.HasAttachment {
		del.SetAttachment(opts.Attachment.unsafeBytes())
	}
	del.Timestamp = timestampToWire(opts.TimeStamp, opts.HasTimeStamp)
	return q.sendResponse(keyExpr, &wire.ReplyBody{Inner: del}, opts.IsExpress)
}

func (q *Query) checkReplyKey(keyExpr KeyExpr) error {
	if q.dropped.Load() {
		return ErrAlreadyDropped
	}
	if keyExpr.IsZero() {
		return ErrInvalidKeyExpr
	}
	if !keyExpr.Intersects(q.KeyExpr()) && q.AcceptsReplies() != ReplyKeyExprAny {
		return ErrReplyKeyMismatch
	}
	return nil
}

// ReplyErr answers the query with an error that carries payload.
func (q *Query) ReplyErr(payload ZBytes, encoding *Encoding) error {
	var enc *wire.Encoding
	if encoding != nil {
		w := encoding.toWire()
		enc = &w
	}
	body := &wire.ErrBody{Encoding: enc, Payload: payload.unsafeBytes()}
	return q.sendResponse(q.KeyExpr(), body, false)
}

func (q *Query) sendResponse(keyExpr KeyExpr, body wire.ResponseBody, express bool) error {
	if q.dropped.Load() {
		return ErrAlreadyDropped
	}
	res := &wire.Response{
		RequestID: q.raw.RequestID,
		KeyExpr:   q.session.inner.WireExpr(keyExpr.inner),
		Body:      body,
	}
	return mapSendErr(q.session.inner.SendReply(&q.raw, keyExpr.internalKeyExpr(), res, express))
}

func encodingFromOpts(opts *QueryReplyOptions) *wire.Encoding {
	if opts == nil || !opts.HasEncoding {
		return nil
	}
	e := opts.Encoding.toWire()
	return &e
}
