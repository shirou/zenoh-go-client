package session

import (
	"context"
	"sync"

	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// InboundReply is the internal representation of one reply delivered to a
// Get call. Exactly one of Put / Del / Err is non-nil, except that a token
// found by a liveliness Get has only its key.
//
// ParsedKeyExpr is the canonical-form KeyExpr the dispatcher parsed once;
// the zenoh layer reuses it to avoid re-parsing per reply. KeyExpr is the
// raw suffix text for logs/debug.
type InboundReply struct {
	KeyExpr       string
	ParsedKeyExpr keyexpr.KeyExpr
	Put           *wire.PutBody
	Del           *wire.DelBody
	Err           *wire.ErrBody
	QoS           wire.QoS
	// TimestampStack is nil when absent.
	TimestampStack *wire.TimestampStack
}

// getCollector tracks an in-flight Get or liveliness Get: the channel
// where replies are pushed and the responders that have not finished yet.
type getCollector struct {
	keyExpr keyexpr.KeyExpr
	anyKey  bool // accept replies whose key does not intersect keyExpr

	replies chan InboundReply
	// overflow holds the replies that wait for room in the channel. It is
	// nil for a Get that drops them instead.
	overflow *replyQueue

	responders responderSet
}

// push hands one reply to the Get. It never blocks; false means the reply
// was dropped. The caller holds the registry lock.
func (c *getCollector) push(r InboundReply) bool {
	if c.overflow != nil {
		c.overflow.push(r)
		return true
	}
	select {
	case c.replies <- r:
		return true
	default:
		return false
	}
}

// close ends the reply stream. The caller holds the registry write lock
// and has removed c from the registry, so it runs once and never beside a
// push.
func (c *getCollector) close() {
	if c.overflow != nil {
		c.overflow.close()
		return
	}
	close(c.replies)
}

// replyQueue is an unbounded queue in front of a Get's reply channel.
type replyQueue struct {
	mu     sync.Mutex
	items  []InboundReply
	closed bool
	wake   chan struct{} // capacity 1
}

func (q *replyQueue) push(r InboundReply) {
	q.mu.Lock()
	q.items = append(q.items, r)
	q.mu.Unlock()
	q.signal()
}

func (q *replyQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.signal()
}

func (q *replyQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// pump moves the queued replies to out until the queue is closed and
// empty, then closes out. The reader must drain out to its end.
func (q *replyQueue) pump(out chan<- InboundReply) {
	defer close(out)
	for range q.wake {
		q.mu.Lock()
		items, closed := q.items, q.closed
		q.items = nil
		q.mu.Unlock()
		for _, r := range items {
			out <- r
		}
		if closed {
			return
		}
	}
}

// gets holds the in-flight Gets by the id their answers carry. A session
// has one for Gets and one for liveliness Gets, whose ids are independent.
type gets struct {
	mu   sync.RWMutex
	byID map[uint32]*getCollector
}

func newGets() *gets { return &gets{byID: map[uint32]*getCollector{}} }

func (g *gets) add(id uint32, c *getCollector) {
	g.mu.Lock()
	g.byID[id] = c
	g.mu.Unlock()
}

// arm tells the Get which responders its query reached. A Get that nobody
// is left to answer completes here.
func (g *gets) arm(id uint32, responders []*Runtime) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c, ok := g.byID[id]; ok && c.responders.arm(responders) {
		g.end(id, c)
	}
}

// responderDone records that responder sends no more replies to the Get,
// and completes it when it was the last one.
func (g *gets) responderDone(id uint32, responder *Runtime) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c, ok := g.byID[id]; ok && c.responders.finish(responder) {
		g.end(id, c)
	}
}

// responderGone is responderDone for every Get.
func (g *gets) responderGone(responder *Runtime) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, c := range g.byID {
		if c.responders.finish(responder) {
			g.end(id, c)
		}
	}
}

// cancel ends the Get if it is not over yet.
func (g *gets) cancel(id uint32) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c, ok := g.byID[id]; ok {
		g.end(id, c)
	}
}

func (g *gets) cancelAll() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, c := range g.byID {
		g.end(id, c)
	}
}

// end removes the Get and closes its channel. The caller holds the write
// lock.
func (g *gets) end(id uint32, c *getCollector) {
	delete(g.byID, id)
	c.close()
}

// RegisterGet starts tracking a new in-flight Get on ke. The caller ranges
// over the returned channel, which closes once SendRequest was called and
// every responder it reached has finished, or CancelGet is called.
//
// Replies on a key that does not intersect ke are dropped unless anyKey is
// set. A reply that finds bufferSize replies unread is dropped too; a
// negative bufferSize queues without limit instead, and then the caller
// must read the channel to its end.
func (s *Session) RegisterGet(requestID uint32, ke keyexpr.KeyExpr, anyKey bool, bufferSize int) <-chan InboundReply {
	c := &getCollector{keyExpr: ke, anyKey: anyKey}
	if bufferSize < 0 {
		c.overflow = &replyQueue{wake: make(chan struct{}, 1)}
	}
	if bufferSize <= 0 {
		bufferSize = 16
	}
	c.replies = make(chan InboundReply, bufferSize)
	if c.overflow != nil {
		go c.overflow.pump(c.replies)
	}
	s.gets.add(requestID, c)
	return c.replies
}

// SendRequest hands the query to every queryable dest covers: req goes to
// the transports as Broadcast describes, and local, when non-nil, to this
// session's own queryables. The Get registered under req.RequestID then
// completes when everyone reached has finished. On error nothing was
// reached and the caller must cancel the Get.
func (s *Session) SendRequest(ctx context.Context, req, aliased *wire.Request, alias *LocalAlias, qos SendQoS, dest Locality) error {
	var responders []*Runtime
	if dest != LocalitySessionLocal {
		var aliasedMsg Message
		if aliased != nil {
			aliasedMsg = aliased
		}
		var err error
		if responders, err = s.broadcast(ctx, s.SnapshotRuntimes(), req, aliasedMsg, alias, qos); err != nil {
			return err
		}
	}
	if dest != LocalityRemote {
		responders = append(responders, localResponder)
	}
	s.gets.arm(req.RequestID, responders)
	return nil
}

// responderGone ends the wait for a link that is down in every in-flight Get,
// liveliness Get and matching snapshot: the answers cannot arrive on
// another one.
func (s *Session) responderGone(responder *Runtime) {
	s.gets.responderGone(responder)
	s.livelinessGets.responderGone(responder)
	if s.multiRuntime {
		// A client's snapshot starts over on the next link instead.
		s.matchingResponderGone(responder)
	}
}

// deliverReply hands one reply to the Get that asked for it.
func (s *Session) deliverReply(requestID uint32, reply InboundReply) {
	reply.TimestampStack = s.Stamp(reply.TimestampStack, wire.InterceptionReceive)
	s.deliverTo(s.gets, requestID, reply)
}

// deliverTo hands one reply to the Get id of reg, and reports whether that
// Get is still in flight. The reply is dropped when it is not, when its key
// does not match, or when the Get's buffer is full.
//
// The read lock is held across the push so the Get cannot end, which
// closes its channel under the write lock, at the same time. The push
// itself does not block.
func (s *Session) deliverTo(reg *gets, id uint32, reply InboundReply) (inFlight bool) {
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	c, ok := reg.byID[id]
	if !ok {
		return false
	}
	if reply.Err == nil && !c.anyKey && !c.keyExpr.IsZero() && !c.keyExpr.Intersects(reply.ParsedKeyExpr) {
		s.logger.Debug("dropping a reply on a key that does not match the query",
			"key", reply.KeyExpr, "query", c.keyExpr.String())
		return true
	}
	if !c.push(reply) {
		s.logger.Debug("get reply buffer full, dropping reply", "key", reply.KeyExpr)
	}
	return true
}

// CancelGet ends a Get from the public-API side (e.g. context cancel).
// Safe to call for a Get that is already over.
func (s *Session) CancelGet(requestID uint32) { s.gets.cancel(requestID) }

// CancelQueries ends every in-flight Get and liveliness Get, so that the
// goroutines reading their channels exit.
func (s *Session) CancelQueries() {
	s.gets.cancelAll()
	s.livelinessGets.cancelAll()
}
