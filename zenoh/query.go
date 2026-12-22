package zenoh

import (
	"strings"

	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// Query is one inbound query delivered to a Queryable's handler.
// Reply / ReplyDel / ReplyErr emit response messages addressed to the
// querier. RESPONSE_FINAL is sent automatically when the handler returns;
// the handler MUST NOT call it itself.
type Query struct {
	session *Session
	raw     session.QueryReceived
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

// Reply sends a successful RESPONSE carrying a PUT sub-message.
//
// A single query may receive multiple Reply / ReplyDel calls; the
// terminating RESPONSE_FINAL is emitted when the handler returns.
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

// ReplyDel sends a successful RESPONSE carrying a DEL sub-message.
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
	if keyExpr.IsZero() {
		return ErrInvalidKeyExpr
	}
	if !keyExpr.Intersects(q.KeyExpr()) && q.AcceptsReplies() != ReplyKeyExprAny {
		return ErrReplyKeyMismatch
	}
	return nil
}

// ReplyErr sends an error RESPONSE with the given payload.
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
