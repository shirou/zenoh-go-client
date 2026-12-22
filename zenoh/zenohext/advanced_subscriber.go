package zenohext

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// sourceRetention is how long a subscriber remembers a silent publisher
// that is not known to be alive.
const sourceRetention = time.Hour

// AdvancedSubscriberHistoryOptions says which past samples an advanced
// subscriber fetches. Only publishers with a cache can provide them.
type AdvancedSubscriberHistoryOptions struct {
	// DetectLatePublishers also fetches the history of publishers that
	// appear later. They must have PublisherDetection enabled.
	DetectLatePublishers bool
	// MaxSamples limits the samples per publisher; 0 means no limit.
	MaxSamples int
	// MaxAge limits the age of the samples; 0 means no limit.
	MaxAge time.Duration
}

type lastMissKind uint8

const (
	lastMissNone lastMissKind = iota
	lastMissHeartbeat
	lastMissPeriodicQueries
)

// LastSampleMissDetectionMode says how an advanced subscriber notices that
// it missed the last sample of a publisher; any other loss shows with the
// next sample. The zero value is LastSampleMissDetectionModeNone.
type LastSampleMissDetectionMode struct {
	kind   lastMissKind
	period time.Duration
}

// LastSampleMissDetectionModeNone does not detect it.
func LastSampleMissDetectionModeNone() LastSampleMissDetectionMode {
	return LastSampleMissDetectionMode{}
}

// LastSampleMissDetectionModeHeartbeat relies on the heartbeats of
// publishers that have a HeartbeatMode.
func LastSampleMissDetectionModeHeartbeat() LastSampleMissDetectionMode {
	return LastSampleMissDetectionMode{kind: lastMissHeartbeat}
}

// LastSampleMissDetectionModePeriodicQueries asks every known publisher for
// new samples once per period. That suits publications rarer than period.
func LastSampleMissDetectionModePeriodicQueries(period time.Duration) LastSampleMissDetectionMode {
	return LastSampleMissDetectionMode{kind: lastMissPeriodicQueries, period: max(period, time.Millisecond)}
}

// AdvancedSubscriberRecoveryOptions configures the recovery of lost
// samples.
type AdvancedSubscriberRecoveryOptions struct {
	LastSampleMissDetection LastSampleMissDetectionMode
}

// AdvancedSubscriberOptions controls DeclareAdvancedSubscriber.
type AdvancedSubscriberOptions struct {
	// AllowedOrigin restricts which sessions the live samples may come
	// from.
	AllowedOrigin zenoh.Locality
	// History fetches past samples.
	History *AdvancedSubscriberHistoryOptions
	// Recovery fetches lost samples again. The publisher needs a Cache and
	// SampleMissDetection. Samples after a loss are held until it is
	// recovered or given up.
	Recovery *AdvancedSubscriberRecoveryOptions
	// QueryTimeout bounds each history and recovery query; 0 means the
	// default of zenoh.GetOptions.Timeout.
	QueryTimeout time.Duration
	// SubscriberDetection announces the subscriber with a liveliness token.
	SubscriberDetection bool
	// SubscriberDetectionMetadata, if set, becomes part of the token's key.
	SubscriberDetectionMetadata zenoh.KeyExpr
}

// AdvancedSubscriber is a subscriber that can fetch past and lost samples.
// It delivers the samples of each publisher in order and without
// duplicates. Always call Drop when done.
//
// A handler whose queue is full drops samples like that of any subscriber.
// This is neither recovered nor reported as a Miss; history can arrive in a
// burst, so give a FifoChannel room for it.
type AdvancedSubscriber struct {
	session *zenoh.Session
	keyExpr zenoh.KeyExpr
	opts    AdvancedSubscriberOptions

	handle      any
	handlerDrop func()

	sub       *zenoh.Subscriber
	liveSub   *zenoh.LivelinessSubscriber // nil without late publisher detection
	heartbeat *zenoh.Subscriber           // nil without heartbeat detection
	token     *zenoh.LivelinessToken      // nil without subscriber detection

	// ctx ends the queries and background goroutines, which wg tracks.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// mu guards the fields below. The handlers' deliver functions, called
	// with it held, do not block.
	mu        sync.Mutex
	closed    bool
	stream    *reorderer
	listeners map[*SampleMissListener]func(Miss)
}

// DeclareAdvancedSubscriber registers an advanced subscriber on keyExpr.
// Samples are delivered to handler.
func (e *SessionExt) DeclareAdvancedSubscriber(keyExpr zenoh.KeyExpr, handler zenoh.Handler[zenoh.Sample], opts *AdvancedSubscriberOptions) (*AdvancedSubscriber, error) {
	if keyExpr.IsZero() {
		return nil, zenoh.ErrInvalidKeyExpr
	}
	a := &AdvancedSubscriber{
		session:   e.session,
		keyExpr:   keyExpr,
		listeners: map[*SampleMissListener]func(Miss){},
	}
	if opts != nil {
		a.opts = *opts
	}
	maxHistory := 0
	if h := a.opts.History; h != nil {
		if h.MaxSamples < 0 || h.MaxAge < 0 {
			return nil, errors.New("zenohext: negative history limit")
		}
		maxHistory = h.MaxSamples
	}
	a.ctx, a.cancel = context.WithCancel(context.Background())
	deliver, handlerDrop, handle := handler.Attach()
	a.handle, a.handlerDrop = handle, handlerDrop
	a.stream = newReorderer(a.opts.Recovery != nil, maxHistory, deliver, a.reportMiss)

	if err := a.declare(); err != nil {
		a.Drop()
		return nil, err
	}
	return a, nil
}

// declare declares the subscriber's entities. On error the caller drops
// those declared so far.
func (a *AdvancedSubscriber) declare() error {
	if a.opts.History != nil {
		// Counted before the first live sample can arrive, which must wait
		// for the history.
		a.stream.globalQueries++
	}
	origin := &zenoh.SubscriberOptions{AllowedOrigin: a.opts.AllowedOrigin}
	var err error
	if a.sub, err = a.session.DeclareSubscriber(a.keyExpr, zenoh.Closure[zenoh.Sample]{Call: a.onSample}, origin); err != nil {
		return err
	}

	if h := a.opts.History; h != nil {
		all, err := a.keyExpr.Join(advPrefix + "/**")
		if err != nil {
			return err
		}
		a.query(all, a.historyParameters(), a.stream.globalQueryDone)
		if h.DetectLatePublishers {
			pubs, err := a.publishers()
			if err != nil {
				return err
			}
			if a.liveSub, err = a.session.Liveliness().DeclareSubscriber(pubs,
				zenoh.Closure[zenoh.Sample]{Call: a.onPublisher}, &zenoh.LivelinessSubscriberOptions{History: true}); err != nil {
				return err
			}
		}
	}
	if r := a.opts.Recovery; r != nil && r.LastSampleMissDetection.kind == lastMissHeartbeat {
		pubs, err := a.publishers()
		if err != nil {
			return err
		}
		if a.heartbeat, err = a.session.DeclareSubscriber(pubs, zenoh.Closure[zenoh.Sample]{Call: a.onHeartbeat}, origin); err != nil {
			return err
		}
	}
	if a.opts.SubscriberDetection {
		id := a.sub.Id()
		key, err := entityKey(a.keyExpr, entitySub, id.ZId(), strconv.FormatUint(uint64(id.EntityId()), 10), a.opts.SubscriberDetectionMetadata)
		if err != nil {
			return err
		}
		if a.token, err = a.session.Liveliness().DeclareToken(key, nil); err != nil {
			return err
		}
	}
	a.wg.Go(a.expireSources)
	return nil
}

// publishers returns the key expression of the keys that stand for
// matching publishers.
func (a *AdvancedSubscriber) publishers() (zenoh.KeyExpr, error) {
	return a.keyExpr.Join(advPrefix + "/" + entityPub + "/**")
}

func (a *AdvancedSubscriber) historyParameters() string {
	var params []string
	if n := a.opts.History.MaxSamples; n > 0 {
		params = append(params, paramMax+"="+strconv.Itoa(n))
	}
	if d := a.opts.History.MaxAge; d > 0 {
		params = append(params, paramTime+"="+sinceRange(d))
	}
	return strings.Join(params, ";")
}

// query fetches samples from publishers' caches in the background. done
// runs, with mu held, after the last reply was processed; the caller has
// counted the query already.
func (a *AdvancedSubscriber) query(ke zenoh.KeyExpr, params string, done func()) {
	a.wg.Go(func() {
		defer func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			if !a.closed {
				done()
			}
		}()
		replies, err := a.session.GetWithContext(a.ctx, ke, &zenoh.GetOptions{
			Parameters:    params,
			Target:        zenoh.QueryTargetAll,
			HasTarget:     true,
			Consolidation: zenoh.ConsolidationNone, HasConsolidation: true,
			AcceptReplies: zenoh.ReplyKeyExprAny,
			Timeout:       a.opts.QueryTimeout,
			Buffer:        -1,
		})
		if err != nil {
			if a.ctx.Err() == nil {
				slog.Default().Warn("zenohext: query for past samples failed", "key", ke.String(), "err", err)
			}
			return
		}
		for r := range replies {
			if s, ok := r.Sample(); ok && a.keyExpr.Intersects(s.KeyExpr()) {
				a.mu.Lock()
				if !a.closed {
					a.stream.add(s, time.Now())
				}
				a.mu.Unlock()
			}
		}
	})
}

// querySource asks one publisher for the samples in sns. The caller holds
// mu.
func (a *AdvancedSubscriber) querySource(s *sourceState, ke zenoh.KeyExpr, params string) {
	id := timestampedSource(s.id.ZId())
	if s.numbered {
		id = numberedSource(s.id)
	}
	s.queries++
	a.query(ke, params, func() { a.stream.sourceQueryDone(id) })
}

// queryMissing asks a publisher for everything after the last sample
// delivered. The caller holds mu.
func (a *AdvancedSubscriber) queryMissing(s *sourceState) {
	ke, err := sourceKey(a.keyExpr, s.id)
	if err != nil {
		slog.Default().Error("zenohext: no key for publisher", "publisher", s.id.String(), "err", err)
		return
	}
	a.querySource(s, ke, paramRange+"="+s.missing(nil).String())
}

// missing returns the range from the first sample not delivered to last.
func (s *sourceState) missing(last *uint32) snRange {
	r := snRange{last: last}
	if s.delivered {
		next := s.last.sn + 1
		r.first = &next
	}
	return r
}

// onSample handles a live sample.
func (a *AdvancedSubscriber) onSample(sample zenoh.Sample) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}
	s, isNew := a.stream.add(sample, time.Now())
	if s == nil {
		return
	}
	if isNew {
		a.pollSource(s)
	}
	// Samples held before the first delivery wait for the history, not for
	// a lost sample.
	if a.opts.Recovery != nil && s.delivered && s.queries == 0 && len(s.held) > 0 {
		a.queryMissing(s)
	}
}

// onPublisher handles a publisher's liveliness token.
func (a *AdvancedSubscriber) onPublisher(token zenoh.Sample) {
	key, ok := parsePublisherKey(token.KeyExpr())
	if !ok {
		slog.Default().Debug("zenohext: ignoring liveliness token", "key", token.KeyExpr().String())
		return
	}
	id := numberedSource(key.id)
	if !key.numbered {
		id = timestampedSource(key.id.ZId())
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}
	if token.Kind() == zenoh.SampleKindDelete {
		if s, ok := a.stream.sources[id]; ok {
			s.alive = false
		}
		return
	}
	s, isNew := a.stream.source(id, key.id, time.Now())
	s.alive = true
	if isNew && key.numbered {
		a.pollSource(s)
	}
	a.querySource(s, token.KeyExpr(), a.historyParameters())
}

// onHeartbeat handles the number of a publisher's last sample.
func (a *AdvancedSubscriber) onHeartbeat(hb zenoh.Sample) {
	if hb.Kind() != zenoh.SampleKindPut {
		return
	}
	key, ok := parsePublisherKey(hb.KeyExpr())
	if !ok || !key.numbered {
		return
	}
	last, err := ZDeserialize[uint32](hb.Payload())
	if err != nil {
		slog.Default().Debug("zenohext: ignoring malformed heartbeat", "key", hb.KeyExpr().String(), "err", err)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}
	s, isNew := a.stream.source(numberedSource(key.id), key.id, time.Now())
	if isNew && a.stream.globalQueries > 0 {
		return // the history query is about to return its samples
	}
	if s.queries == 0 && (!s.delivered || snCompare(last, s.last.sn) > 0) {
		a.querySource(s, hb.KeyExpr(), paramRange+"="+s.missing(&last).String())
	}
}

// pollSource starts the periodic queries for a publisher, if configured.
// The caller holds mu.
func (a *AdvancedSubscriber) pollSource(s *sourceState) {
	r := a.opts.Recovery
	if r == nil || r.LastSampleMissDetection.kind != lastMissPeriodicQueries || s.stopPoll != nil {
		return
	}
	ctx, cancel := context.WithCancel(a.ctx)
	s.stopPoll = cancel
	a.wg.Go(func() {
		ticker := time.NewTicker(r.LastSampleMissDetection.period)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			a.mu.Lock()
			// A query still in flight covers the new samples too, or shows
			// that the publisher does not answer.
			if !a.closed && ctx.Err() == nil && s.queries == 0 {
				a.queryMissing(s)
			}
			a.mu.Unlock()
		}
	})
}

func (a *AdvancedSubscriber) expireSources() {
	ticker := time.NewTicker(sourceRetention)
	defer ticker.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case now := <-ticker.C:
			a.mu.Lock()
			a.stream.expire(now.Add(-sourceRetention))
			a.mu.Unlock()
		}
	}
}

// KeyExpr returns the subscriber's bound key expression.
func (a *AdvancedSubscriber) KeyExpr() zenoh.KeyExpr { return a.keyExpr }

// Id returns the subscriber's network-wide id.
func (a *AdvancedSubscriber) Id() zenoh.EntityGlobalId { return a.sub.Id() }

// Handler returns the user-facing handle from the Handler.Attach call. For
// FifoChannel/RingChannel this is a <-chan zenoh.Sample; for Closure it is
// nil.
func (a *AdvancedSubscriber) Handler() any { return a.handle }

// DetectPublishers declares a liveliness subscriber for the matching
// advanced publishers that have PublisherDetection enabled. The caller
// drops it.
func (a *AdvancedSubscriber) DetectPublishers(handler zenoh.Handler[zenoh.Sample], opts *zenoh.LivelinessSubscriberOptions) (*zenoh.LivelinessSubscriber, error) {
	ke, err := a.publishers()
	if err != nil {
		return nil, err
	}
	return a.session.Liveliness().DeclareSubscriber(ke, handler, opts)
}

// Drop undeclares the subscriber, its background queries and its miss
// listeners. Safe to call multiple times; only the first call waits until
// all have ended.
func (a *AdvancedSubscriber) Drop() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	listeners := a.listeners
	a.listeners = nil
	a.mu.Unlock()

	a.cancel()
	if a.token != nil {
		a.token.Drop()
	}
	if a.heartbeat != nil {
		a.heartbeat.Drop()
	}
	if a.liveSub != nil {
		a.liveSub.Drop()
	}
	if a.sub != nil {
		a.sub.Drop()
	}
	a.wg.Wait()
	for l := range listeners {
		l.handlerDrop()
	}
	a.handlerDrop()
}

// SampleMissListener is told about samples an advanced subscriber missed.
type SampleMissListener struct {
	sub         *AdvancedSubscriber
	handle      any
	handlerDrop func()
}

// DeclareSampleMissListener notifies handler of every loss. With Recovery
// that is a loss that could not be recovered. Only publishers with
// SampleMissDetection are covered.
func (a *AdvancedSubscriber) DeclareSampleMissListener(handler zenoh.Handler[Miss]) (*SampleMissListener, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return nil, zenoh.ErrAlreadyDropped
	}
	deliver, handlerDrop, handle := handler.Attach()
	l := &SampleMissListener{sub: a, handle: handle, handlerDrop: handlerDrop}
	a.listeners[l] = deliver
	return l, nil
}

// reportMiss runs with mu held.
func (a *AdvancedSubscriber) reportMiss(m Miss) {
	for _, deliver := range a.listeners {
		deliver(m)
	}
}

// Handler returns the user-facing handle from the Handler.Attach call.
func (l *SampleMissListener) Handler() any { return l.handle }

// Drop stops the notifications. Dropping the subscriber does so too. Safe
// to call multiple times.
func (l *SampleMissListener) Drop() {
	l.sub.mu.Lock()
	_, active := l.sub.listeners[l]
	delete(l.sub.listeners, l)
	l.sub.mu.Unlock()
	if active {
		l.handlerDrop()
	}
}
