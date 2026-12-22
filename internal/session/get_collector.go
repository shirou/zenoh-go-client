package session

import (
	"context"
	"sync"

	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// InboundReply is the internal representation of one reply delivered to a
// Get call. Exactly one of Put / Del / Err is non-nil.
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

// getCollector tracks an in-flight Get: the channel where replies are
// pushed and the responders that have not finished yet.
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

type gets struct {
	mu    sync.RWMutex
	byReq map[uint32]*getCollector
}

func (s *Session) regGets() *gets {
	s.getsOnce.Do(func() {
		s.gets = &gets{byReq: map[uint32]*getCollector{}}
	})
	return s.gets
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
	reg := s.regGets()
	reg.mu.Lock()
	reg.byReq[requestID] = c
	reg.mu.Unlock()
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
		if responders, err = s.broadcast(ctx, req, aliasedMsg, alias, qos); err != nil {
			return err
		}
	}
	if dest != LocalityRemote {
		responders = append(responders, localResponder)
	}
	s.armGet(req.RequestID, responders)
	return nil
}

// armGet tells the Get which responders its query reached. A Get that
// nobody is left to answer completes here.
func (s *Session) armGet(requestID uint32, responders []*Runtime) {
	reg := s.regGets()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if c, ok := reg.byReq[requestID]; ok && c.responders.arm(responders) {
		reg.complete(requestID, c)
	}
}

// responderDone records that responder sends no more replies for the
// request, and completes the Get when it was the last one.
func (s *Session) responderDone(requestID uint32, responder *Runtime) {
	reg := s.regGets()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if c, ok := reg.byReq[requestID]; ok && c.responders.finish(responder) {
		reg.complete(requestID, c)
	}
}

// responderGone ends the wait for a link that is down in every in-flight Get,
// liveliness Get and matching snapshot: the answers cannot arrive on
// another one.
func (s *Session) responderGone(responder *Runtime) {
	reg := s.regGets()
	reg.mu.Lock()
	for id, c := range reg.byReq {
		if c.responders.finish(responder) {
			reg.complete(id, c)
		}
	}
	reg.mu.Unlock()
	s.livelinessResponderGone(responder)
	if s.multiRuntime {
		// A client's snapshot starts over on the next link instead.
		s.matchingResponderGone(responder)
	}
}

// complete ends a Get that every responder has answered. The caller holds
// the write lock.
func (g *gets) complete(requestID uint32, c *getCollector) {
	delete(g.byReq, requestID)
	c.close()
}

// deliverReply hands one reply to the Get that asked for it. The reply is
// dropped when that Get is over, when its key does not match, or when the
// Get's buffer is full.
//
// The read lock is held across the push so the Get cannot complete, which
// closes its channel under the write lock, at the same time. The push
// itself does not block.
func (s *Session) deliverReply(requestID uint32, reply InboundReply) {
	reply.TimestampStack = s.Stamp(reply.TimestampStack, wire.InterceptionReceive)
	reg := s.regGets()
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	c, ok := reg.byReq[requestID]
	if !ok {
		return
	}
	if reply.Err == nil && !c.anyKey && !c.keyExpr.IsZero() && !c.keyExpr.Intersects(reply.ParsedKeyExpr) {
		s.logger.Debug("dropping a reply on a key that does not match the query",
			"key", reply.KeyExpr, "query", c.keyExpr.String())
		return
	}
	if !c.push(reply) {
		s.logger.Debug("get reply buffer full, dropping reply", "key", reply.KeyExpr)
	}
}

// CancelGet ends a Get from the public-API side (e.g. context cancel).
// Safe to call for a Get that is already over.
func (s *Session) CancelGet(requestID uint32) {
	reg := s.regGets()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if c, ok := reg.byReq[requestID]; ok {
		delete(reg.byReq, requestID)
		c.close()
	}
}

// cancelAllGets finalises every outstanding in-flight Get. Called during
// session teardown so translator goroutines on the zenoh side stop
// blocking on never-to-be-closed collector channels.
func (s *Session) cancelAllGets() {
	reg := s.regGets()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for id, c := range reg.byReq {
		delete(reg.byReq, id)
		c.close()
	}
}

// CancelQueries ends every in-flight Get and liveliness Get.
func (s *Session) CancelQueries() {
	s.cancelAllGets()
	s.cancelAllLivelinessQueries()
}
