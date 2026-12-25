package zenoh

import (
	"errors"
	"log/slog"
	"runtime/debug"
	"sync/atomic"

	"github.com/shirou/zenoh-go-client/internal/limits"
	"github.com/shirou/zenoh-go-client/internal/session"
)

// Queryable is a registered handler that answers inbound queries whose
// key expression intersects a bound key. Always call Drop when done.
type Queryable struct {
	session *Session
	keyExpr KeyExpr
	id      uint32
	origin  Locality
	handle  any // from Handler.Attach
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
// inbound query. The query is dropped when it returns, so it MUST finish all
// its Reply/ReplyErr calls before that; to answer later, declare the queryable
// with DeclareQueryableWithHandler. A panic is logged and answered with an
// error reply.
//
// Queries are handled one at a time in a goroutine of their own, so the
// handler may block without holding up the session. While 32 queries wait,
// further ones are answered with an error reply.
type QueryHandler func(*Query)

const queryHandlerQueue = 32

// DeclareQueryable registers a queryable on keyExpr. Queries whose key
// expression intersects it are passed to handler.
func (s *Session) DeclareQueryable(keyExpr KeyExpr, handler QueryHandler, opts *QueryableOptions) (*Queryable, error) {
	if err := s.checkUsable(keyExpr); err != nil {
		return nil, err
	}
	if handler == nil {
		return nil, errors.New("zenoh: DeclareQueryable: nil handler")
	}
	closure := Closure[*Query]{Call: handler.run}
	deliver, drop := closure.attach(queryHandlerQueue, (*Query).reject)
	return s.declareQueryable(keyExpr, deliver, drop, nil, opts)
}

// DeclareQueryableWithHandler is DeclareQueryable for queries that are
// answered later or several at a time. handler receives every query and may
// pass it on to other goroutines. Whoever answers it MUST call Query.Drop
// afterwards, or the querier waits until its timeout.
//
// A query that a Closure, FifoChannel or RingChannel drops for lack of room is
// answered with an error reply. Another Handler must call Query.Drop on those
// it drops.
func (s *Session) DeclareQueryableWithHandler(keyExpr KeyExpr, handler Handler[*Query], opts *QueryableOptions) (*Queryable, error) {
	if err := s.checkUsable(keyExpr); err != nil {
		return nil, err
	}
	var (
		deliver func(*Query)
		drop    func()
		handle  any
	)
	// A pointer to a handler is one too.
	switch h := handler.(type) {
	case *Closure[*Query]:
		handler = *h
	case *FifoChannel[*Query]:
		handler = *h
	case *RingChannel[*Query]:
		handler = *h
	}
	switch h := handler.(type) {
	case nil:
		return nil, errors.New("zenoh: DeclareQueryableWithHandler: nil handler")
	case Closure[*Query]:
		deliver, drop = h.attach(limits.ClosureQueue, (*Query).reject)
	case FifoChannel[*Query]:
		deliver, drop, handle = h.attach((*Query).reject)
	case RingChannel[*Query]:
		deliver, drop, handle = h.attach((*Query).reject)
	default:
		deliver, drop, handle = h.Attach()
	}
	return s.declareQueryable(keyExpr, deliver, drop, handle, opts)
}

func (s *Session) declareQueryable(keyExpr KeyExpr, deliver func(*Query), drop func(), handle any, opts *QueryableOptions) (*Queryable, error) {
	var o QueryableOptions
	if opts != nil {
		o = *opts
	}
	id := s.inner.IDs().AllocQblsID()
	s.inner.RegisterQueryable(id, keyExpr.internalKeyExpr(), func(qr session.QueryReceived) {
		deliver(&Query{session: s, raw: qr})
	}, o.Complete, session.Locality(o.AllowedOrigin))

	if o.AllowedOrigin != LocalitySessionLocal {
		if err := mapSendErr(s.inner.SendDeclareQueryable(id, keyExpr.internalKeyExpr(), o.Complete)); err != nil {
			s.inner.UnregisterQueryable(id)
			drop()
			return nil, err
		}
	}

	return &Queryable{
		session: s,
		keyExpr: keyExpr,
		id:      id,
		origin:  o.AllowedOrigin,
		handle:  handle,
		dropFn:  drop,
	}, nil
}

// KeyExpr returns the queryable's bound key expression.
func (q *Queryable) KeyExpr() KeyExpr { return q.keyExpr }

// Id returns the queryable's network-wide id.
func (q *Queryable) Id() EntityGlobalId { return NewEntityGlobalId(q.session.zid, q.id) }

// Handler returns the channel of a FifoChannel or RingChannel passed to
// DeclareQueryableWithHandler, and nil for a callback.
func (q *Queryable) Handler() <-chan *Query {
	ch, _ := q.handle.(<-chan *Query)
	return ch
}

// Drop undeclares the queryable. With a callback it waits until that has
// handled the queries received so far, unless the callback itself calls Drop.
// The channel of a FifoChannel or RingChannel is closed at once. Queries that
// are not dropped yet, including those still in the channel, can be answered
// and must be dropped. Further calls return at once.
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

// run calls the handler for one query and then drops it. A panic becomes an
// error reply; one while answering is left to the caller to recover, after
// the query was dropped.
func (h QueryHandler) run(q *Query) {
	defer q.Drop()
	defer func() {
		if r := recover(); r != nil {
			slog.Default().Error("zenoh: query handler panicked",
				"panic", r, "stack", string(debug.Stack()))
			_ = q.ReplyErr(NewZBytesFromString("queryable handler panicked"), nil)
		}
	}()
	h(q)
}
