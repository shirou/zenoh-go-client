package zenoh

import (
	"log/slog"
	"runtime/debug"
	"sync/atomic"

	"github.com/shirou/zenoh-go-client/internal/session"
)

// Queryable is a registered handler that answers inbound queries whose
// key expression intersects a bound key. Always Drop when done to release
// the dispatcher goroutine and unregister from the router.
type Queryable struct {
	session *Session
	keyExpr KeyExpr
	id      uint32
	dropFn  func()
	dropped atomic.Bool
}

// QueryableOptions controls queryable declaration. Only Complete is
// implemented currently (via the QueryableInfo extension).
type QueryableOptions struct {
	Complete bool
}

// QueryHandler is what DeclareQueryable takes: a synchronous callback
// invoked for every inbound query. The framework automatically emits a
// RESPONSE_FINAL after the callback returns. The callback MUST finish all
// its Reply/ReplyErr calls before returning.
//
// A dedicated dispatcher goroutine calls this handler; user code may
// block without stalling the session reader.
type QueryHandler func(*Query)

// DeclareQueryable registers a queryable on keyExpr. Inbound REQUEST
// messages that intersect the key are dispatched to handler in a dedicated
// goroutine.
func (s *Session) DeclareQueryable(keyExpr KeyExpr, handler QueryHandler, opts *QueryableOptions) (*Queryable, error) {
	if s.closed.Load() {
		return nil, ErrSessionClosed
	}
	if keyExpr.IsZero() {
		return nil, ErrInvalidKeyExpr
	}
	if handler == nil {
		return nil, ErrInvalidKeyExpr // reuse; callers shouldn't pass nil
	}

	id := s.inner.IDs().AllocQblsID()

	// Dispatcher goroutine: deliver QueryReceived → handler, auto-final.
	inQ := make(chan session.QueryReceived, 32)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				slog.Default().Error("zenoh: queryable dispatcher panicked",
					"panic", r, "stack", string(debug.Stack()))
			}
		}()
		for qr := range inQ {
			s.runQueryHandler(handler, qr)
		}
	}()

	deliverFn := func(qr session.QueryReceived) {
		select {
		case inQ <- qr:
		default:
			slog.Default().Warn("zenoh: queryable dispatcher queue full, dropping query")
			// The dropped delivery still owes its share of the request's
			// completion, or the final is never sent and the remote
			// querier hangs for its full timeout.
			s.finishQuery(qr)
		}
	}
	complete := opts != nil && opts.Complete
	s.inner.RegisterQueryable(id, keyExpr.internalKeyExpr(), deliverFn, complete)

	if err := mapSendErr(s.inner.SendDeclareQueryable(id, keyExpr.internalKeyExpr(), opts != nil && opts.Complete)); err != nil {
		s.inner.UnregisterQueryable(id)
		close(inQ)
		<-done
		return nil, err
	}

	return &Queryable{
		session: s,
		keyExpr: keyExpr,
		id:      id,
		dropFn: func() {
			close(inQ)
			<-done
		},
	}, nil
}

// KeyExpr returns the queryable's bound key expression.
func (q *Queryable) KeyExpr() KeyExpr { return q.keyExpr }

// Drop undeclares the queryable and stops its dispatcher goroutine.
func (q *Queryable) Drop() {
	if !q.dropped.CompareAndSwap(false, true) {
		return
	}
	q.session.inner.UnregisterQueryable(q.id)
	_ = q.session.inner.SendUndeclareQueryable(q.id, q.keyExpr.internalKeyExpr())
	if q.dropFn != nil {
		q.dropFn()
	}
}

// runQueryHandler invokes the user handler for one query, then settles the
// query's share of the request completion (the RESPONSE_FINAL goes out when
// the last matching queryable finishes). Panics in the user handler,
// ReplyErr, or the final are all recovered independently so a single
// failure can't prevent the RESPONSE_FINAL from being attempted and can't
// kill the dispatcher goroutine for subsequent queries.
func (s *Session) runQueryHandler(handler QueryHandler, qr session.QueryReceived) {
	query := buildQuery(s, qr)

	// User handler — panics surface as ERR reply.
	func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Default().Error("zenoh: query handler panicked",
					"panic", r, "stack", string(debug.Stack()))
				safeCall(func() {
					_ = query.ReplyErr(NewZBytesFromString("queryable handler panicked"), nil)
				})
			}
		}()
		handler(query)
	}()

	// Completion accounting in its own recover boundary.
	safeCall(func() { s.finishQuery(qr) })
}

// finishQuery marks one delivery of the request as handled and emits
// RESPONSE_FINAL when it was the last outstanding one. A query dispatched
// to several overlapping queryables must produce exactly one final — the
// router closes the request on the first final it sees and would discard
// the remaining queryables' replies.
func (s *Session) finishQuery(qr session.QueryReceived) {
	if !qr.QueryDone() {
		return
	}
	if err := s.sendResponseFinal(qr.RequestID); err != nil {
		slog.Default().Warn("zenoh: RESPONSE_FINAL send failed", "err", err)
	}
}

// safeCall runs f with a recover() boundary that logs any panic. Used on
// cleanup paths so a panic in one cleanup step doesn't skip the next.
func safeCall(f func()) {
	defer func() {
		if r := recover(); r != nil {
			slog.Default().Error("zenoh: cleanup step panicked",
				"panic", r, "stack", string(debug.Stack()))
		}
	}()
	f()
}
