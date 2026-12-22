package zenoh

import (
	"fmt"
	"sync/atomic"

	"github.com/shirou/zenoh-go-client/internal/session"
)

// Publisher is a handle bound to a specific key expression that can emit
// repeated Put / Delete samples without re-supplying the key.
//
// A Publisher also knows whether subscribers match its key; see
// GetMatchingStatus and DeclareMatchingListener. Its samples name the key by
// a short id where possible, which makes them smaller than those of
// Session.Put. Always call Drop when done.
type Publisher struct {
	session    *Session
	keyExpr    KeyExpr
	options    PublisherOptions
	interestID uint32
	alias      aliasUse
	dropped    atomic.Bool
}

// PublisherOptions sets per-publisher defaults for Put / Delete. It is a
// type alias of PutOptions because the per-emission option set is the
// same; keeping the name distinct mirrors zenoh-go's public surface.
type PublisherOptions = PutOptions

// DeclarePublisher returns a Publisher bound to keyExpr.
func (s *Session) DeclarePublisher(keyExpr KeyExpr, opts *PublisherOptions) (*Publisher, error) {
	if s.closed.Load() {
		return nil, ErrSessionClosed
	}
	if keyExpr.IsZero() {
		return nil, ErrInvalidKeyExpr
	}
	id := s.inner.IDs().AllocInterestID()

	s.inner.RegisterMatching(id, keyExpr.internalKeyExpr(), session.MatchingSubscribers)

	if err := s.inner.SendPublisherInterest(id, keyExpr.internalKeyExpr()); err != nil {
		err = mapSendErr(err)
		s.inner.UnregisterMatching(id)
		return nil, fmt.Errorf("send INTEREST: %w", err)
	}

	p := &Publisher{session: s, keyExpr: keyExpr, interestID: id}
	p.alias.alias = s.acquireAlias(keyExpr)
	if opts != nil {
		p.options = *opts
	}
	return p, nil
}

// KeyExpr returns the publisher's bound key expression.
func (p *Publisher) KeyExpr() KeyExpr { return p.keyExpr }

// Id returns the publisher's network-wide id.
func (p *Publisher) Id() EntityGlobalId { return NewEntityGlobalId(p.session.zid, p.interestID) }

// Put emits a PUT sample. perCallOpts, when non-nil, overrides the
// publisher defaults on every field it sets.
func (p *Publisher) Put(payload ZBytes, perCallOpts *PublisherOptions) error {
	alias, ok := p.alias.begin()
	if !ok {
		return ErrAlreadyDropped
	}
	defer p.alias.end(p.session)
	return p.session.Put(p.keyExpr, payload, p.mergeOptions(perCallOpts, alias))
}

// Delete emits a DEL sample on the publisher's key expression.
func (p *Publisher) Delete(perCallOpts *PublisherOptions) error {
	alias, ok := p.alias.begin()
	if !ok {
		return ErrAlreadyDropped
	}
	defer p.alias.end(p.session)
	return p.session.Delete(p.keyExpr, p.mergeOptions(perCallOpts, alias))
}

// Drop undeclares the publisher and ends its matching listeners. Safe to
// call multiple times.
func (p *Publisher) Drop() {
	if !p.dropped.CompareAndSwap(false, true) {
		return
	}
	p.session.inner.UnregisterMatching(p.interestID)
	// This fails while the link is down, when the other side has already
	// forgotten the interest.
	_ = p.session.inner.SendInterestFinal(p.interestID)
	p.alias.close(p.session)
}

// mergeOptions overlays per-call options on the publisher defaults.
// Uses the Has* flags to distinguish "unset" from "zero-valued".
func (p *Publisher) mergeOptions(perCall *PublisherOptions, alias *session.LocalAlias) *PutOptions {
	merged := p.options
	merged.alias = alias
	if perCall == nil {
		return &merged
	}
	if perCall.HasEncoding {
		merged.Encoding, merged.HasEncoding = perCall.Encoding, true
	}
	if perCall.HasPriority {
		merged.Priority, merged.HasPriority = perCall.Priority, true
	}
	if perCall.HasCongestion {
		merged.CongestionControl, merged.HasCongestion = perCall.CongestionControl, true
	}
	if perCall.IsExpress {
		merged.IsExpress = true
	}
	if perCall.HasAttachment {
		merged.Attachment, merged.HasAttachment = perCall.Attachment, true
	}
	if perCall.HasReliability {
		merged.Reliability, merged.HasReliability = perCall.Reliability, true
	}
	if perCall.HasTimeStamp {
		merged.TimeStamp, merged.HasTimeStamp = perCall.TimeStamp, true
	}
	if perCall.AllowedDestination != LocalityAny {
		merged.AllowedDestination = perCall.AllowedDestination
	}
	if perCall.HasSourceInfo {
		merged.SourceInfo, merged.HasSourceInfo = perCall.SourceInfo, true
	}
	if perCall.TimestampInstrumentation != (TimestampInstrumentation{}) {
		merged.TimestampInstrumentation = perCall.TimestampInstrumentation
	}
	return &merged
}
