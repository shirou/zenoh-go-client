package zenohext

import (
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// AdvancedPublisherCacheOptions configures an advanced publisher's cache.
type AdvancedPublisherCacheOptions struct {
	// MaxSamples is the number of samples to keep; 0 means 1.
	MaxSamples int
	// IsExpress sends replies without batching. The rest of a reply's QoS
	// is that of the query it answers.
	IsExpress bool
}

type heartbeatKind uint8

const (
	heartbeatNone heartbeatKind = iota
	heartbeatPeriodic
	heartbeatSporadic
)

// HeartbeatMode says how an advanced publisher tells subscribers the number
// of its last sample, which lets them notice that they missed the last one.
// A later sample shows any other loss. The zero value is HeartbeatModeNone.
type HeartbeatMode struct {
	kind   heartbeatKind
	period time.Duration
}

// HeartbeatModeNone sends no heartbeats.
func HeartbeatModeNone() HeartbeatMode { return HeartbeatMode{} }

// HeartbeatModePeriodic sends a heartbeat every period.
func HeartbeatModePeriodic(period time.Duration) HeartbeatMode {
	return HeartbeatMode{kind: heartbeatPeriodic, period: max(period, time.Millisecond)}
}

// HeartbeatModeSporadic sends a heartbeat at the end of each period in
// which something was published. It is sent with CongestionControlBlock,
// since no other one follows if it is lost.
func HeartbeatModeSporadic(period time.Duration) HeartbeatMode {
	return HeartbeatMode{kind: heartbeatSporadic, period: max(period, time.Millisecond)}
}

// AdvancedPublisherSampleMissDetectionOptions configures sample miss
// detection.
type AdvancedPublisherSampleMissDetectionOptions struct {
	HeartbeatMode HeartbeatMode
}

// AdvancedPublisherOptions controls DeclareAdvancedPublisher. Without any
// of the last three fields the publisher behaves like a zenoh.Publisher.
type AdvancedPublisherOptions struct {
	// PublisherOptions sets the defaults of the publications. TimeStamp and
	// SourceInfo have no effect here.
	zenoh.PublisherOptions

	// Cache keeps the last samples for subscribers that want past or lost
	// ones. Samples are then timestamped.
	Cache *AdvancedPublisherCacheOptions
	// SampleMissDetection numbers the samples, so that subscribers notice
	// when one is missing.
	SampleMissDetection *AdvancedPublisherSampleMissDetectionOptions
	// PublisherDetection announces the publisher with a liveliness token,
	// so that existing subscribers can fetch its history.
	PublisherDetection bool
	// PublisherDetectionMetadata, if set, becomes part of the token's key.
	PublisherDetectionMetadata zenoh.KeyExpr
}

// AdvancedPublisherPutOptions overrides the publisher's defaults for one
// Put or Delete.
type AdvancedPublisherPutOptions struct {
	Encoding      zenoh.Encoding // ignored by Delete
	HasEncoding   bool
	Attachment    zenoh.ZBytes
	HasAttachment bool
	TimeStamp     zenoh.TimeStamp
	HasTimeStamp  bool
	// The zero value keeps the publisher's default.
	TimestampInstrumentation zenoh.TimestampInstrumentation
}

// AdvancedPublisher is a publisher whose samples advanced subscribers can
// recover. Always call Drop when done.
type AdvancedPublisher struct {
	session  *zenoh.Session
	pub      *zenoh.Publisher
	defaults zenoh.PublisherOptions
	numbered bool
	cache    *sampleCache // nil without a cache
	cacheOpt AdvancedPublisherCacheOptions
	token    *zenoh.LivelinessToken // nil without detection

	// mu is held while a sample is sent, so that samples leave in the order
	// of their numbers; subscribers would take another order for a loss.
	mu     sync.Mutex
	nextSN uint32
	sent   bool // whether nextSN-1 is the number of a sample

	heartbeat *zenoh.Publisher // nil without heartbeats
	stop      chan struct{}
	dropped   atomic.Bool
	wg        sync.WaitGroup
}

// DeclareAdvancedPublisher returns an AdvancedPublisher bound to keyExpr.
func (e *SessionExt) DeclareAdvancedPublisher(keyExpr zenoh.KeyExpr, opts *AdvancedPublisherOptions) (*AdvancedPublisher, error) {
	var o AdvancedPublisherOptions
	if opts != nil {
		o = *opts
	}
	if o.Cache != nil && o.Cache.MaxSamples < 0 {
		return nil, errors.New("zenohext: negative MaxSamples")
	}
	o.HasTimeStamp, o.HasSourceInfo = false, false

	p := &AdvancedPublisher{
		session:  e.session,
		defaults: o.PublisherOptions,
		numbered: o.SampleMissDetection != nil,
		stop:     make(chan struct{}),
	}
	if err := p.declare(keyExpr, &o); err != nil {
		p.Drop()
		return nil, err
	}
	return p, nil
}

// declare declares the publisher's entities. On error the caller drops
// those declared so far.
func (p *AdvancedPublisher) declare(keyExpr zenoh.KeyExpr, o *AdvancedPublisherOptions) error {
	var err error
	if p.pub, err = p.session.DeclarePublisher(keyExpr, &p.defaults); err != nil {
		return err
	}
	id := p.pub.Id()
	eid := eidTimestamp
	if p.numbered {
		eid = strconv.FormatUint(uint64(id.EntityId()), 10)
	}
	key, err := entityKey(keyExpr, entityPub, id.ZId(), eid, o.PublisherDetectionMetadata)
	if err != nil {
		return err
	}
	if o.Cache != nil {
		p.cacheOpt = *o.Cache
		if p.cache, err = newSampleCache(p.session, keyExpr, key, max(o.Cache.MaxSamples, 1)); err != nil {
			return err
		}
	}
	if o.PublisherDetection {
		if p.token, err = p.session.Liveliness().DeclareToken(key, nil); err != nil {
			return err
		}
	}
	if o.SampleMissDetection == nil || o.SampleMissDetection.HeartbeatMode.kind == heartbeatNone {
		return nil
	}
	mode := o.SampleMissDetection.HeartbeatMode
	if p.heartbeat, err = p.session.DeclarePublisher(key, &zenoh.PublisherOptions{
		CongestionControl: zenoh.CongestionControlBlock, HasCongestion: mode.kind == heartbeatSporadic,
	}); err != nil {
		return err
	}
	p.wg.Go(func() { p.sendHeartbeats(mode) })
	return nil
}

func (p *AdvancedPublisher) sendHeartbeats(mode HeartbeatMode) {
	ticker := time.NewTicker(mode.period)
	defer ticker.Stop()
	var announced uint32
	first := true
	for {
		select {
		case <-p.stop:
			return
		case <-ticker.C:
		}
		p.mu.Lock()
		last, sent := p.nextSN-1, p.sent
		p.mu.Unlock()
		if !sent || mode.kind == heartbeatSporadic && !first && last == announced {
			continue
		}
		var payload ZSerializer
		payload.SerializeUint32(last)
		// While the link is down this fails; the next period tries again.
		if err := p.heartbeat.Put(payload.Finish(), nil); err == nil {
			announced, first = last, false
		}
	}
}

// KeyExpr returns the publisher's bound key expression.
func (p *AdvancedPublisher) KeyExpr() zenoh.KeyExpr { return p.pub.KeyExpr() }

// Id returns the publisher's network-wide id. The SourceInfo of its samples
// carries it when sample miss detection is enabled.
func (p *AdvancedPublisher) Id() zenoh.EntityGlobalId { return p.pub.Id() }

// Put publishes a sample. A sample that cannot be sent is still in the
// cache, from which subscribers may recover it.
func (p *AdvancedPublisher) Put(payload zenoh.ZBytes, opts *AdvancedPublisherPutOptions) error {
	return p.publish(false, payload, opts)
}

// Delete publishes a DELETE sample.
func (p *AdvancedPublisher) Delete(opts *AdvancedPublisherPutOptions) error {
	return p.publish(true, zenoh.ZBytes{}, opts)
}

func (p *AdvancedPublisher) publish(isDelete bool, payload zenoh.ZBytes, opts *AdvancedPublisherPutOptions) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dropped.Load() {
		return zenoh.ErrAlreadyDropped
	}

	o := p.defaults
	if opts != nil {
		if opts.HasEncoding {
			o.Encoding, o.HasEncoding = opts.Encoding, true
		}
		if opts.HasAttachment {
			o.Attachment, o.HasAttachment = opts.Attachment, true
		}
		o.TimeStamp, o.HasTimeStamp = opts.TimeStamp, opts.HasTimeStamp
		if opts.TimestampInstrumentation != (zenoh.TimestampInstrumentation{}) {
			o.TimestampInstrumentation = opts.TimestampInstrumentation
		}
	}
	if p.cache != nil && !o.HasTimeStamp {
		o.TimeStamp, o.HasTimeStamp = p.session.NewTimestamp(), true
	}
	if p.numbered {
		o.SourceInfo, o.HasSourceInfo = zenoh.NewSourceInfo(p.pub.Id(), p.nextSN), true
		p.nextSN++
		p.sent = true
	}
	if p.cache != nil {
		p.cache.add(cachedSample{isDelete: isDelete, payload: payload, reply: zenoh.QueryReplyOptions{
			Encoding: o.Encoding, HasEncoding: o.HasEncoding,
			Attachment: o.Attachment, HasAttachment: o.HasAttachment,
			TimeStamp: o.TimeStamp, HasTimeStamp: o.HasTimeStamp,
			SourceInfo: o.SourceInfo, HasSourceInfo: o.HasSourceInfo,
			IsExpress: p.cacheOpt.IsExpress,
		}})
	}
	if isDelete {
		return p.pub.Delete(&o)
	}
	return p.pub.Put(payload, &o)
}

// GetMatchingStatus reports whether subscribers match the publisher's key.
func (p *AdvancedPublisher) GetMatchingStatus() (zenoh.MatchingStatus, error) {
	return p.pub.GetMatchingStatus()
}

// DeclareMatchingListener notifies handler when the matching status
// changes.
func (p *AdvancedPublisher) DeclareMatchingListener(handler zenoh.Handler[zenoh.MatchingStatus]) (*zenoh.MatchingListener, error) {
	return p.pub.DeclareMatchingListener(handler)
}

// Drop undeclares the publisher and forgets its cache. Safe to call
// multiple times; only the first call waits until all has ended.
func (p *AdvancedPublisher) Drop() {
	if !p.dropped.CompareAndSwap(false, true) {
		return
	}
	close(p.stop)
	p.wg.Wait()
	if p.heartbeat != nil {
		p.heartbeat.Drop()
	}
	if p.token != nil {
		p.token.Drop()
	}
	if p.cache != nil {
		p.cache.drop()
	}
	if p.pub != nil {
		p.pub.Drop()
	}
}
