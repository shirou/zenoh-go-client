package session

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// QueryReceived is the internal representation of a query handed to a
// matching Queryable's callback. The zenoh package wraps it into a public
// Query. Its reference fields are owned copies: queries cross to the
// queryable's dispatcher goroutine after the reader buffer is reused.
type QueryReceived struct {
	RequestID     uint32
	KeyExpr       string
	ParsedKeyExpr keyexpr.KeyExpr
	Parameters    string
	Consolidation wire.ConsolidationMode
	Target        wire.QueryTarget
	// QoS is the query's; its replies use the same one.
	QoS           wire.QoS
	Attachment    []byte
	HasAttachment bool
	// Payload and Encoding are set when HasPayload is.
	Payload    []byte
	Encoding   wire.Encoding
	HasPayload bool
	SourceInfo *wire.SourceInfo // nil when absent
	// TimestampStack is nil when absent. Replies continue it.
	TimestampStack *wire.TimestampStack

	// Requester is the ZenohID of the node that sent the REQUEST, which is
	// where the replies go. It is empty for a query of this session.
	Requester string

	// remaining counts deliveries of this request still outstanding across
	// every matching queryable. Shared by all copies handed out for one
	// REQUEST; see queryDone.
	remaining *atomic.Int32
}

// IsLocal reports whether this session issued the query.
func (q *QueryReceived) IsLocal() bool { return q.Requester == "" }

// queryDone records that one delivered copy of the query has been fully
// handled and reports whether it was the last one. RESPONSE_FINAL must be
// sent exactly once per request — after the last matching queryable
// finishes — or the router closes the query early and discards the
// remaining queryables' replies (rust queryable.rs sends the final when the
// last Query clone drops). A QueryReceived that never went through
// dispatchQuery has no counter and counts as last.
func (q *QueryReceived) queryDone() bool {
	if q.remaining == nil {
		return true
	}
	return q.remaining.Add(-1) == 0
}

// QueryDeliverFn is the callback a queryable registers to handle inbound
// queries.
type QueryDeliverFn func(QueryReceived)

type queryableEntry struct {
	id       uint32
	keyExpr  keyexpr.KeyExpr
	deliver  QueryDeliverFn
	complete bool // QueryableInfo.Complete flag for D_QUERYABLE replay on reconnect
	origin   Locality
}

type queryables struct {
	mu   sync.RWMutex
	byID map[uint32]*queryableEntry
}

func (s *Session) regQueryables() *queryables {
	s.qblsOnce.Do(func() {
		s.qbls = &queryables{byID: map[uint32]*queryableEntry{}}
	})
	return s.qbls
}

// RegisterQueryable stores a callback to be invoked for every query that
// intersects ke and comes from where origin allows. complete mirrors the
// QueryableInfo.Complete flag so the reconnect orchestrator can replay the
// exact D_QUERYABLE extension chain.
func (s *Session) RegisterQueryable(id uint32, ke keyexpr.KeyExpr, deliver QueryDeliverFn, complete bool, origin Locality) {
	reg := s.regQueryables()
	reg.mu.Lock()
	reg.byID[id] = &queryableEntry{id: id, keyExpr: ke, deliver: deliver, complete: complete, origin: origin}
	reg.mu.Unlock()
}

// forEachQueryable invokes fn for every registered queryable that other
// nodes may query. See forEachSubscriber for lock-holding semantics.
func (s *Session) forEachQueryable(fn func(id uint32, ke keyexpr.KeyExpr, complete bool)) {
	reg := s.regQueryables()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	for id, qbl := range reg.byID {
		if qbl.origin.Accepts(false) {
			fn(id, qbl.keyExpr, qbl.complete)
		}
	}
}

func (s *Session) hasQueryable(id uint32) bool {
	reg := s.regQueryables()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	_, ok := reg.byID[id]
	return ok
}

// UnregisterQueryable removes a queryable from the registry.
func (s *Session) UnregisterQueryable(id uint32) {
	reg := s.regQueryables()
	reg.mu.Lock()
	delete(reg.byID, id)
	reg.mu.Unlock()
}

// DispatchQuery routes a query to every queryable that may answer it. A
// query that reaches none is finished at once, so the querier completes
// instead of waiting for its timeout (rust session.rs handle_query drops
// the Query right away, which sends the final).
func (s *Session) DispatchQuery(q QueryReceived) {
	q.TimestampStack = s.Stamp(q.TimestampStack, wire.InterceptionReceive)
	if s.dispatchQuery(q) == 0 {
		s.FinishQuery(&q)
	}
}

// dispatchQuery hands q to every matching queryable, arming the shared
// counter FinishQuery uses. It returns the number of queryables reached;
// the caller must finish the query itself when that is zero.
func (s *Session) dispatchQuery(q QueryReceived) int {
	reg := s.regQueryables()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	var matched []*queryableEntry
	for _, qbl := range reg.byID {
		if qbl.origin.Accepts(q.IsLocal()) &&
			(qbl.complete || q.Target != wire.QueryTargetAllComplete) &&
			qbl.keyExpr.Intersects(q.ParsedKeyExpr) {
			matched = append(matched, qbl)
		}
	}
	if len(matched) == 0 {
		return 0
	}
	q.remaining = &atomic.Int32{}
	q.remaining.Store(int32(len(matched)))
	for _, qbl := range matched {
		qbl.deliver(q)
	}
	return len(matched)
}

// SendReply sends one reply to whoever issued q. ke must be the parsed
// form of res.KeyExpr. The reply's QoS is q's; express can only add to it.
//
// It uses a background context: replies are sent from a queryable's
// handler, which has no caller context, and Session.Close ends the wait
// through LinkClosed.
func (s *Session) SendReply(q *QueryReceived, ke keyexpr.KeyExpr, res *wire.Response, express bool) error {
	qos := q.QoS
	qos.Express = qos.Express || express
	stack := s.Stamp(q.TimestampStack, wire.InterceptionSend)
	if q.IsLocal() {
		reply := InboundReply{KeyExpr: ke.String(), ParsedKeyExpr: ke, QoS: qos, TimestampStack: stack}
		if err := reply.setBody(res.Body); err != nil {
			return err
		}
		s.deliverReply(q.RequestID, reply)
		return nil
	}
	var err error
	if res.Extensions, err = stack.AppendExt(qos.AppendExt(res.Extensions)); err != nil {
		return err
	}
	return s.sendToPeer(context.Background(), q.Requester, res, SendQoS{QoS: qos})
}

// FinishQuery marks one delivery of the query as handled. The last one
// tells the querier that no more replies come.
//
// RESPONSE_FINAL shares the replies' priority: on another lane it would
// overtake them, and the querier would discard what comes after it. It is
// never dropped on congestion, or the querier would wait for its timeout.
func (s *Session) FinishQuery(q *QueryReceived) {
	if !q.queryDone() {
		return
	}
	if q.IsLocal() {
		s.responderDone(q.RequestID, localResponder)
		return
	}
	rf := &wire.ResponseFinal{RequestID: q.RequestID, Extensions: q.QoS.AppendExt(nil)}
	qos := q.QoS
	qos.DontDrop = true
	if err := s.sendToPeer(context.Background(), q.Requester, rf, SendQoS{QoS: qos}); err != nil {
		s.logger.Warn("RESPONSE_FINAL send failed", "err", err)
	}
}
