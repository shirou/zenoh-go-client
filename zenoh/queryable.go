package zenoh

import (
	"log/slog"
	"runtime/debug"
	"sync/atomic"

	"github.com/shirou/zenoh-go-client/internal/session"
)

// Queryable is a registered handler that answers inbound queries whose
// key expression intersects a bound key. Always call Drop when done.
type Queryable struct {
	session *Session
	keyExpr KeyExpr
	id      uint32
	origin  Locality
	dropFn  func()
	dropped atomic.Bool
}

// QueryableOptions controls queryable declaration.
type QueryableOptions struct {
	// Complete says the queryable knows every key its key expression
	// covers. QueryTargetAllComplete queries only reach such queryables.
	Complete bool
	// AllowedOrigin restricts which sessions the queries may come from.
	AllowedOrigin Locality
}

// QueryHandler is what DeclareQueryable takes: a callback invoked for every
// inbound query. The queryable's part in the query ends when it returns, so it
// MUST finish all its Reply/ReplyErr calls before that. A panic is logged and
// answered with an error reply.
//
// Queries are handled one at a time in a goroutine of their own, so the
// handler may block without holding up the session. While 32 queries wait,
// further ones are dropped.
type QueryHandler func(*Query)

// DeclareQueryable registers a queryable on keyExpr. Queries whose key
// expression intersects it are passed to handler.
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
	wait := goDispatcher(func() {
		defer func() {
			if r := recover(); r != nil {
				slog.Default().Error("zenoh: queryable dispatcher panicked",
					"panic", r, "stack", string(debug.Stack()))
			}
		}()
		for qr := range inQ {
			s.runQueryHandler(handler, qr)
		}
	})

	deliverFn := func(qr session.QueryReceived) {
		select {
		case inQ <- qr:
		default:
			slog.Default().Warn("zenoh: queryable dispatcher queue full, dropping query")
			// The dropped delivery still owes its share of the request's
			// completion, or the final is never sent and the remote
			// querier hangs for its full timeout.
			s.inner.FinishQuery(&qr)
		}
	}
	var o QueryableOptions
	if opts != nil {
		o = *opts
	}
	s.inner.RegisterQueryable(id, keyExpr.internalKeyExpr(), deliverFn, o.Complete, session.Locality(o.AllowedOrigin))

	if o.AllowedOrigin != LocalitySessionLocal {
		if err := mapSendErr(s.inner.SendDeclareQueryable(id, keyExpr.internalKeyExpr(), o.Complete)); err != nil {
			s.inner.UnregisterQueryable(id)
			close(inQ)
			wait()
			return nil, err
		}
	}

	return &Queryable{
		session: s,
		keyExpr: keyExpr,
		id:      id,
		origin:  o.AllowedOrigin,
		dropFn: func() {
			close(inQ)
			wait()
		},
	}, nil
}

// KeyExpr returns the queryable's bound key expression.
func (q *Queryable) KeyExpr() KeyExpr { return q.keyExpr }

// Id returns the queryable's network-wide id.
func (q *Queryable) Id() EntityGlobalId { return NewEntityGlobalId(q.session.zid, q.id) }

// Drop undeclares the queryable. It waits until the queries received so far
// are handled, unless the handler itself calls it. Further calls return at
// once.
func (q *Queryable) Drop() {
	if !q.dropped.CompareAndSwap(false, true) {
		return
	}
	q.session.inner.UnregisterQueryable(q.id)
	if q.origin != LocalitySessionLocal {
		_ = q.session.inner.SendUndeclareQueryable(q.id, q.keyExpr.internalKeyExpr())
	}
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
	query := &Query{session: s, raw: qr}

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
	safeCall(func() { s.inner.FinishQuery(&qr) })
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
