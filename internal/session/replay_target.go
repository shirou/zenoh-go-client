package session

import "github.com/shirou/zenoh-go-client/internal/transport"

// EntityReplayTarget is the subset of a runtime that the entity-replay
// path needs: a way to enqueue a single transport.OutboundItem. Both
// *Runtime and *mcast.Runtime implement it.
//
// The replay loop only needs to know whether each individual send made
// it onto the runtime's queue. A returned `false` means the runtime has
// torn down (unicast Link drop) or refused the item (multicast OutQ
// full); the loop records it as a per-entity error and keeps going.
//
// This is deliberately narrow. It does not expose LinkClosed channels
// or per-runtime hot-path details — those belong to the unicast Put /
// Get hot path through deliverEncoded. Replay does not need them
// because the unicast Runtime.Enqueue waits on its own LinkClosed
// internally.
type EntityReplayTarget interface {
	Enqueue(item transport.OutboundItem) bool
}

// Enqueue blocks until the transport.OutboundItem is accepted onto the
// runtime's outbound queue, or the link tears down. Returns true on accept,
// false on link drop. Used by entity-replay code paths so unicast and
// multicast runtimes share one replay engine.
//
// The hot Put / Get paths still use deliverEncoded directly because
// they need caller-context cancellation as well.
func (rt *Runtime) Enqueue(item transport.OutboundItem) bool {
	rt.sendMu.RLock()
	defer rt.sendMu.RUnlock()
	if rt.sendsAreOver() {
		return false // the select may prefer room in the queue
	}
	select {
	case rt.OutQ <- item:
		return true
	case <-rt.LinkClosed:
		return false
	case <-rt.writerDone:
		return false
	case <-rt.retired:
		return false
	}
}

// sendsAreOver reports whether nothing queued from now on will be sent:
// the reader exited, or the writer did, or the link is being retired. On a
// shutdown the writer goes first, and the reader finishes the message it is
// dispatching.
func (rt *Runtime) sendsAreOver() bool {
	// This runs on every send. A single select over the three channels would
	// lock each of them.
	return hasFired(rt.LinkClosed) || hasFired(rt.writerDone) || hasFired(rt.retired)
}

func hasFired(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
