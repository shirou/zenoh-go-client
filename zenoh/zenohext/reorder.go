package zenohext

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// Miss reports samples that an advanced subscriber did not get and could
// not recover.
type Miss struct {
	Source zenoh.EntityGlobalId // the publisher
	Nb     uint32               // how many samples are missing
}

// position orders the samples of one source: by sequence number, or by
// timestamp for a source that does not number them.
type position struct {
	sn   uint32
	time uint64
}

func comparePositions(a, b position) int {
	return cmp.Or(snCompare(a.sn, b.sn), cmp.Compare(a.time, b.time))
}

type heldSample struct {
	pos    position
	sample zenoh.Sample
}

// sourceID identifies a source: a numbering publisher, or for samples
// with only a timestamp the node that stamped them.
type sourceID struct {
	zid      string
	eid      uint32
	numbered bool
}

func numberedSource(id zenoh.EntityGlobalId) sourceID {
	return sourceID{zid: id.ZId().String(), eid: id.EntityId(), numbered: true}
}

func timestampedSource(zid zenoh.Id) sourceID { return sourceID{zid: zid.String()} }

// sourceState is what the subscriber knows about one source.
type sourceState struct {
	id        zenoh.EntityGlobalId
	numbered  bool
	delivered bool     // whether last is set
	last      position // of the last sample delivered

	queries int          // queries in flight that may return samples of this source
	held    []heldSample // samples waiting for earlier ones, in order

	lastUsed time.Time
	alive    bool   // its liveliness token exists
	stopPoll func() // stops the periodic queries; nil when there are none
}

// hold keeps a sample until flush. The first of two with the same position
// stays.
func (s *sourceState) hold(pos position, sample zenoh.Sample) {
	i, dup := slices.BinarySearchFunc(s.held, pos, func(h heldSample, p position) int {
		return comparePositions(h.pos, p)
	})
	if !dup {
		s.held = slices.Insert(s.held, i, heldSample{pos, sample})
	}
}

// reorderer turns the samples that arrive live and as query replies into
// one stream: in order per source, without duplicates, and with the gaps
// reported. It ports the state machine of zenoh-ext's AdvancedSubscriber.
//
// It is not safe for concurrent use.
type reorderer struct {
	deliver func(zenoh.Sample)
	miss    func(Miss)

	recover    bool // hold samples after a gap until a query filled it
	maxHistory int  // bounds the samples held for history

	// globalQueries counts the queries in flight that may return samples
	// of any source.
	globalQueries int
	sources       map[sourceID]*sourceState
}

func newReorderer(recover bool, maxHistory int, deliver func(zenoh.Sample), miss func(Miss)) *reorderer {
	if maxHistory <= 0 {
		maxHistory = math.MaxInt
	}
	return &reorderer{
		deliver: deliver, miss: miss, recover: recover, maxHistory: maxHistory,
		sources: map[sourceID]*sourceState{},
	}
}

// source returns the state of a source, creating it if needed.
func (r *reorderer) source(id sourceID, entity zenoh.EntityGlobalId, now time.Time) (s *sourceState, isNew bool) {
	s, ok := r.sources[id]
	if !ok {
		s = &sourceState{id: entity, numbered: id.numbered}
		r.sources[id] = s
	}
	s.lastUsed = now
	return s, !ok
}

// awaitingHistory reports whether a query may still return samples older
// than the first one seen.
func (r *reorderer) awaitingHistory(s *sourceState) bool {
	return r.globalQueries > 0 || s.queries > 0
}

// add processes one sample, live or from a query. It returns the source's
// state when the source numbers its samples, and whether that is new.
func (r *reorderer) add(sample zenoh.Sample, now time.Time) (s *sourceState, isNew bool) {
	if si, ok := sample.SourceInfo(); ok {
		s, isNew = r.source(numberedSource(si.Id()), si.Id(), now)
		r.addNumbered(s, position{sn: si.Sn()}, sample)
		return s, isNew
	}
	if ts, ok := sample.TimeStamp(); ok {
		s, _ := r.source(timestampedSource(ts.Id()), zenoh.NewEntityGlobalId(ts.Id(), 0), now)
		r.addTimestamped(s, position{time: ts.Time()}, sample)
		return nil, false
	}
	r.deliver(sample)
	return nil, false
}

func (r *reorderer) addNumbered(s *sourceState, pos position, sample zenoh.Sample) {
	switch {
	case !s.delivered && r.awaitingHistory(s):
		// zenoh-ext only waits for the queries that cover every source, and
		// so loses the history of a late publisher when a live sample
		// overtakes it.
		if r.maxHistory == 1 {
			r.deliverAt(s, heldSample{pos, sample})
			return
		}
		s.hold(pos, sample)
		if len(s.held) >= r.maxHistory {
			r.deliverRun(s)
		}
	case !s.delivered || pos.sn == s.last.sn+1:
		r.deliverAt(s, heldSample{pos, sample})
		r.deliverRunAfterLast(s)
	case snCompare(pos.sn, s.last.sn) <= 0:
		// Already delivered, or given up.
	case r.recover:
		s.hold(pos, sample)
	default:
		r.deliverAfterGap(s, heldSample{pos, sample})
	}
}

func (r *reorderer) addTimestamped(s *sourceState, pos position, sample zenoh.Sample) {
	if s.delivered && comparePositions(pos, s.last) <= 0 {
		return
	}
	if !r.awaitingHistory(s) || r.maxHistory == 1 {
		r.deliverAt(s, heldSample{pos, sample})
		return
	}
	s.hold(pos, sample)
	if len(s.held) > r.maxHistory {
		oldest := s.held[0]
		s.held = slices.Delete(s.held, 0, 1)
		r.deliverAt(s, oldest)
	}
}

func (r *reorderer) deliverAt(s *sourceState, h heldSample) {
	s.last, s.delivered = h.pos, true
	r.deliver(h.sample)
}

// deliverAfterGap delivers a sample and reports those between it and the
// last one.
func (r *reorderer) deliverAfterGap(s *sourceState, h heldSample) {
	if s.delivered {
		if missing := h.pos.sn - s.last.sn - 1; missing > 0 {
			r.miss(Miss{Source: s.id, Nb: missing})
		}
	}
	r.deliverAt(s, h)
}

// deliverRun delivers the oldest held sample and those that directly
// follow it.
func (r *reorderer) deliverRun(s *sourceState) {
	oldest := s.held[0]
	s.held = slices.Delete(s.held, 0, 1)
	r.deliverAt(s, oldest)
	r.deliverRunAfterLast(s)
}

// deliverRunAfterLast delivers the held samples that directly follow the
// last delivered one.
func (r *reorderer) deliverRunAfterLast(s *sourceState) {
	n := 0
	for n < len(s.held) && s.held[n].pos.sn == s.last.sn+1 {
		r.deliverAt(s, s.held[n])
		n++
	}
	s.held = slices.Delete(s.held, 0, n)
}

// flush delivers what is held for s, once no query that could fill its
// gaps is left.
func (r *reorderer) flush(s *sourceState) {
	if r.awaitingHistory(s) {
		return
	}
	held := s.held
	s.held = nil
	for _, h := range held {
		if s.delivered && comparePositions(h.pos, s.last) <= 0 {
			continue
		}
		if s.numbered {
			r.deliverAfterGap(s, h)
		} else {
			r.deliverAt(s, h) // timestamps do not show gaps
		}
	}
}

// globalQueryDone ends a query counted in globalQueries.
func (r *reorderer) globalQueryDone() {
	r.globalQueries--
	for _, s := range r.sources {
		r.flush(s)
	}
}

// sourceQueryDone ends a query counted in the source's queries.
func (r *reorderer) sourceQueryDone(id sourceID) {
	if s, ok := r.sources[id]; ok && s.queries > 0 {
		s.queries--
		r.flush(s)
	}
}

// expire forgets the sources without a sample since the given time, unless
// they are alive or have queries in flight.
func (r *reorderer) expire(before time.Time) {
	for id, s := range r.sources {
		if s.lastUsed.Before(before) && !s.alive && s.queries == 0 {
			if s.stopPoll != nil {
				s.stopPoll()
			}
			delete(r.sources, id)
		}
	}
}
