package session

import (
	"bytes"
	"fmt"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// NetworkDispatcherForPeer is the transport.InboundDispatch a Session uses when
// wired into the reader loop. The ZenohID in rt.Result identifies the remote
// face the link is bound to (zenohd's ZID in client mode, the remote peer's
// ZID in unicast peer mode); it's threaded into the matching dedup
// path so D_SUBSCRIBER / D_QUERYABLE entries from this peer don't
// collide with same-id entries from a different peer.
//
// Each call starts an empty table for the aliases the peer declares, so
// a dispatcher belongs to exactly one link.
func (s *Session) NetworkDispatcherForPeer(rt *Runtime) transport.InboundDispatch {
	return s.networkDispatcher(rt.Result.PeerZID, rt)
}

// networkDispatcher is NetworkDispatcherForPeer with the target of the
// answers to INTERESTs, which are ignored when it is nil.
func (s *Session) networkDispatcher(peerZID wire.ZenohID, answerTo EntityReplayTarget) transport.InboundDispatch {
	aliases := newRemoteAliases()
	var interests interestQueue
	link, _ := answerTo.(*Runtime) // nil: nothing waits for finals from there
	return func(h codec.Header, r *codec.Reader) error {
		switch h.ID {
		case wire.IDNetworkPush:
			push, err := wire.DecodePush(r, h)
			if err != nil {
				return fmt.Errorf("dispatch PUSH: %w", err)
			}
			return s.onPushFromPeer(push, peerZID, aliases)
		case wire.IDNetworkRequest:
			req, err := wire.DecodeRequest(r, h)
			if err != nil {
				return fmt.Errorf("dispatch REQUEST: %w", err)
			}
			return s.onRequest(req, peerZID, aliases)
		case wire.IDNetworkResponse:
			res, err := wire.DecodeResponse(r, h)
			if err != nil {
				return fmt.Errorf("dispatch RESPONSE: %w", err)
			}
			return s.onResponse(res, aliases)
		case wire.IDNetworkResponseFinal:
			rf, err := wire.DecodeResponseFinal(r, h)
			if err != nil {
				return fmt.Errorf("dispatch RESPONSE_FINAL: %w", err)
			}
			s.responderDone(rf.RequestID, link)
			return nil
		case wire.IDNetworkDeclare:
			d, err := wire.DecodeDeclare(r, h)
			if err != nil {
				return fmt.Errorf("dispatch DECLARE: %w", err)
			}
			if _, ok := d.Body.(*wire.DeclareFinal); ok && d.HasInterestID {
				// This ends the answer to one INTEREST: that of a
				// Publisher or Querier, or a liveliness Get.
				s.matchingResponderDone(d.InterestID, link)
				s.livelinessResponderDone(d.InterestID, link)
				return nil
			}
			return s.onDeclareFromPeer(d, peerZID, aliases)
		case wire.IDNetworkInterest:
			m, err := wire.DecodeInterest(r, h)
			if err != nil {
				return fmt.Errorf("dispatch INTEREST: %w", err)
			}
			return s.onInterest(m, answerTo, aliases, &interests)
		case wire.IDNetworkOAM:
			// Decode exactly one OAM so the messages after it in the same
			// batch (routers send link-state OAM next to DECLAREs) survive.
			if _, err := wire.DecodeOAM(r, h); err != nil {
				return fmt.Errorf("dispatch OAM: %w", err)
			}
			return nil
		default:
			return fmt.Errorf("dispatch: unexpected network msg id=%#x", h.ID)
		}
	}
}

// onRequest routes a REQUEST from the node srcZID to every matching
// queryable. One that names no usable key is finished like one that
// matches nothing.
func (s *Session) onRequest(req *wire.Request, srcZID wire.ZenohID, aliases *remoteAliases) error {
	qr := QueryReceived{
		RequestID:      req.RequestID,
		Target:         req.Target(),
		QoS:            wire.FindQoS(req.Extensions),
		TimestampStack: wire.FindTimestampStack(req.Extensions),
		Requester:      string(srcZID.Bytes),
	}
	full, resolution := s.resolveKey(req.KeyExpr, aliases)
	if resolution != keyResolved {
		if resolution == keyUnknownAlias {
			s.logger.Warn("dispatch REQUEST with unknown ExprId alias",
				"scope", req.KeyExpr.Scope)
		}
		s.FinishQuery(&qr)
		return nil
	}
	ke, err := keyexpr.New(full)
	if err != nil {
		// The message decoded cleanly, so the stream is still in sync. A
		// key this client cannot parse must not tear the link down — the
		// rust client logs and continues (api/session.rs). Skip the
		// message.
		s.logger.Warn("dispatch REQUEST: unsupported key; skipping", "key", full, "err", err)
		s.FinishQuery(&qr)
		return nil
	}
	qr.KeyExpr, qr.ParsedKeyExpr = full, ke
	if req.Body != nil {
		qr.SetBody(req.Body)
		qr.Attachment = bytes.Clone(qr.Attachment)
		qr.Payload = bytes.Clone(qr.Payload)
		qr.SourceInfo = wire.CloneSourceInfo(qr.SourceInfo)
	}
	s.DispatchQuery(qr)
	return nil
}

// SetBody fills the fields that come from the QUERY body. They alias b.
func (q *QueryReceived) SetBody(b *wire.QueryBody) {
	q.Parameters = b.Parameters
	if b.Consolidation != nil {
		q.Consolidation = *b.Consolidation
	}
	q.Attachment, q.HasAttachment = b.Attachment()
	q.Encoding, q.Payload, q.HasPayload = b.Value()
	q.SourceInfo = wire.FindSourceInfo(b.Extensions)
}

// onResponse routes a RESPONSE to the in-flight Get identified by RequestID.
//
// Payloads and encodings from wire.PutBody/DelBody/ErrBody alias the
// reader buffer, which is reused on the next batch read. We deep-copy
// everything here because the Get collector channel crosses goroutines
// (the in-flight Get's translator runs asynchronously).
func (s *Session) onResponse(res *wire.Response, aliases *remoteAliases) error {
	full, resolution := s.resolveKey(res.KeyExpr, aliases)
	if resolution == keyOutOfNamespace {
		return nil
	}
	ke, err := keyexpr.New(full)
	// An error is delivered even without a key, because zenohd sends none
	// with its own errors, such as a timeout.
	if _, isErr := res.Body.(*wire.ErrBody); err != nil && !isErr {
		s.logger.Warn("dispatch RESPONSE without a usable key; skipping",
			"key", full, "scope", res.KeyExpr.Scope, "err", err)
		return nil
	}
	reply := InboundReply{
		KeyExpr:        full,
		ParsedKeyExpr:  ke,
		QoS:            wire.FindQoS(res.Extensions),
		TimestampStack: wire.FindTimestampStack(res.Extensions),
	}
	if err := reply.setBody(res.Body); err != nil {
		return fmt.Errorf("dispatch RESPONSE: %w", err)
	}
	switch {
	case reply.Put != nil:
		reply.Put = clonePutBody(reply.Put)
	case reply.Del != nil:
		reply.Del = cloneDelBody(reply.Del)
	default:
		reply.Err = cloneErrBody(reply.Err)
	}
	s.deliverReply(res.RequestID, reply)
	return nil
}

// setBody stores body in the field of its kind, without copying it.
func (r *InboundReply) setBody(body wire.ResponseBody) error {
	switch body := body.(type) {
	case *wire.ReplyBody:
		switch inner := body.Inner.(type) {
		case *wire.PutBody:
			r.Put = inner
		case *wire.DelBody:
			r.Del = inner
		default:
			return fmt.Errorf("unknown reply inner type %T", body.Inner)
		}
	case *wire.ErrBody:
		r.Err = body
	default:
		return fmt.Errorf("unknown body type %T", body)
	}
	return nil
}

// clonePutBody deep-copies the payload (which aliases the reader buffer)
// and the other reference fields.
func clonePutBody(p *wire.PutBody) *wire.PutBody {
	return &wire.PutBody{
		Payload:    bytes.Clone(p.Payload),
		Encoding:   wire.CloneEncoding(p.Encoding),
		Timestamp:  wire.CloneTimestamp(p.Timestamp),
		Extensions: wire.CloneExtensions(p.Extensions),
	}
}

func cloneDelBody(d *wire.DelBody) *wire.DelBody {
	return &wire.DelBody{
		Timestamp:  wire.CloneTimestamp(d.Timestamp),
		Extensions: wire.CloneExtensions(d.Extensions),
	}
}

func cloneErrBody(e *wire.ErrBody) *wire.ErrBody {
	return &wire.ErrBody{
		Payload:  bytes.Clone(e.Payload),
		Encoding: wire.CloneEncoding(e.Encoding),
	}
}

// onDeclareFromPeer routes an inbound DECLARE message, threading the
// originating peer's ZID into the matching dedup path. Handled
// sub-messages:
//   - D_KEYEXPR / U_KEYEXPR maintain the receive-side alias table so a
//     later WireExpr naming the sender's mapping (M flag set) can be
//     resolved.
//   - D_SUBSCRIBER / U_SUBSCRIBER and D_QUERYABLE / U_QUERYABLE drive the
//     matching registry (Publisher / Querier MatchingListener).
//   - D_TOKEN / U_TOKEN fan out to matching liveliness subscribers and
//     (when the DECLARE carries an interest_id from a live liveliness Get)
//     to that query's reply channel.
//   - D_FINAL with an interest_id completes either a matching INTEREST's
//     initial snapshot or a liveliness Get's reply stream.
func (s *Session) onDeclareFromPeer(d *wire.Declare, srcZID wire.ZenohID, aliases *remoteAliases) error {
	switch body := d.Body.(type) {
	case *wire.DeclareKeyExpr:
		// D_KEYEXPR has no M flag: its scope is in the receiver's
		// mapping, as zenoh-rust decodes it. The key is stored resolved,
		// so a later U_KEYEXPR of the scope leaves this alias intact.
		we := wire.WireExpr{Scope: body.Scope, Suffix: body.Suffix}
		key, ok := s.expandKey(we, aliases)
		if !ok {
			s.logger.Warn("D_KEYEXPR with unknown scope; ignoring",
				"peer", srcZID, "expr_id", body.ExprID, "scope", body.Scope)
			return nil
		}
		aliases.declare(body.ExprID, key)
	case *wire.UndeclareKeyExpr:
		aliases.undeclare(body.ExprID)
	case *wire.DeclareEntity:
		switch body.Kind {
		case wire.IDDeclareToken:
			return s.onTokenDeclare(d, srcZID, body, aliases)
		case wire.IDDeclareSubscriber:
			return s.onMatchingEntityDeclare(MatchingSubscribers, srcZID, body, aliases)
		case wire.IDDeclareQueryable:
			return s.onMatchingEntityDeclare(MatchingQueryables, srcZID, body, aliases)
		}
	case *wire.UndeclareEntity:
		switch body.Kind {
		case wire.IDUndeclareToken:
			return s.onTokenUndeclare(d, srcZID, body, aliases)
		case wire.IDUndeclareSubscriber:
			s.onMatchingUndeclare(MatchingSubscribers, srcZID, body.EntityID)
		case wire.IDUndeclareQueryable:
			s.onMatchingUndeclare(MatchingQueryables, srcZID, body.EntityID)
		}
	}
	return nil
}

// onMatchingEntityDeclare resolves the incoming key expression (honouring
// receive-side aliases) and feeds it into the matching registry.
func (s *Session) onMatchingEntityDeclare(kind MatchingKind, srcZID wire.ZenohID, body *wire.DeclareEntity, aliases *remoteAliases) error {
	ke := s.resolveMatchingKey(body.KeyExpr, aliases, kind)
	if ke.IsZero() {
		return nil
	}
	s.onMatchingDeclare(kind, srcZID, body.EntityID, ke)
	return nil
}

// resolveMatchingKey returns the zero KeyExpr, after logging why, when w
// does not resolve to a key we support.
func (s *Session) resolveMatchingKey(w wire.WireExpr, aliases *remoteAliases, kind MatchingKind) keyexpr.KeyExpr {
	full, resolution := s.resolveKey(w, aliases)
	if resolution == keyOutOfNamespace {
		return keyexpr.KeyExpr{}
	}
	if resolution != keyResolved || full == "" {
		// Router sent an unresolvable alias. Log once and ignore; the next
		// D_KEYEXPR should repair the table.
		s.logger.Warn("dispatch: matching entity with unknown alias",
			"kind", kind, "scope", w.Scope)
		return keyexpr.KeyExpr{}
	}
	ke, err := keyexpr.New(full)
	if err != nil {
		// A key this client cannot parse must not be link-fatal; skip the declaration like the rust client does.
		s.logger.Warn("dispatch: matching entity with unsupported key; skipping",
			"kind", kind, "key", full, "err", err)
		return keyexpr.KeyExpr{}
	}
	return ke
}

// onTokenDeclare follows zenoh-rust's DeclareToken handling
// (api/session.rs): a reply to a liveliness Get goes to that Get only. Any
// other D_TOKEN is delivered the first time its (peer, entity id) is seen
// (rust keys by entity id alone; see inboundTokenKey) and, if it answers
// an INTEREST's Current part, only to subscribers with history.
func (s *Session) onTokenDeclare(d *wire.Declare, srcZID wire.ZenohID, body *wire.DeclareEntity, aliases *remoteAliases) error {
	full, resolution := s.resolveKey(body.KeyExpr, aliases)
	if resolution != keyResolved {
		if resolution == keyUnknownAlias {
			s.logger.Warn("dispatch D_TOKEN with unknown ExprId alias",
				"scope", body.KeyExpr.Scope)
		}
		return nil
	}
	ke, err := keyexpr.New(full)
	if err != nil {
		s.logger.Warn("dispatch D_TOKEN: unsupported key; skipping", "key", full, "err", err)
		return nil
	}
	ev := LivelinessEvent{
		KeyExpr:       full,
		ParsedKeyExpr: ke,
		IsAlive:       true,
	}
	if d.HasInterestID {
		if s.deliverLivelinessReply(d.InterestID, ev) {
			return nil
		}
		if body.EntityID == 0 && !s.hasLivelinessSubscriber(d.InterestID) {
			// A late reply to a Get that already finished: the router
			// gives Get replies entity id 0, so remembering it would make
			// a later U_TOKEN with id 0 resolve to this key. rust
			// remembers it; this is a deliberate difference. A reply with
			// a real id (to a subscriber dropped meanwhile) is remembered:
			// the router undeclares that token by id alone.
			s.logger.Debug("dispatch D_TOKEN: reply to a finished liveliness Get; dropping",
				"interestID", d.InterestID, "key", full)
			return nil
		}
	}
	s.rememberInboundToken(newInboundTokenKey(srcZID, body.EntityID), ev, d.HasInterestID)
	return nil
}

func (s *Session) onTokenUndeclare(d *wire.Declare, srcZID wire.ZenohID, body *wire.UndeclareEntity, aliases *remoteAliases) error {
	// zenohd typically sends U_TOKEN with an empty WireExpr and relies
	// on the client having cached the D_TOKEN's entity_id → key mapping.
	// Try the local cache first; fall back to the WireExpr (possibly
	// aliased) if the entity wasn't seen.
	full, fromCache := s.forgetInboundToken(newInboundTokenKey(srcZID, body.EntityID))
	if !fromCache {
		resolved, resolution := s.resolveKey(body.WireExpr, aliases)
		if resolution == keyOutOfNamespace {
			return nil
		}
		if resolved == "" && (s.namespace != "" || resolution == keyResolved) {
			// Most likely a repeated undeclaration (see sendDeclaration),
			// or a token whose declaration was outside the namespace and
			// so was not remembered.
			s.logger.Debug("dispatch U_TOKEN of an unknown token", "entityID", body.EntityID)
			return nil
		}
		if resolved == "" {
			s.logger.Warn("dispatch U_TOKEN with no resolvable key",
				"entityID", body.EntityID, "scope", body.WireExpr.Scope)
			return nil
		}
		full = resolved
	}
	ke, err := keyexpr.New(full)
	if err != nil {
		s.logger.Warn("dispatch U_TOKEN: unsupported key; skipping", "key", full, "err", err)
		return nil
	}
	s.dispatchLiveliness(ke, LivelinessEvent{
		KeyExpr:       full,
		ParsedKeyExpr: ke,
		IsAlive:       false,
	}, d.HasInterestID)
	return nil
}

// onPushFromPeer builds a PushSample from the decoded PUSH and routes
// it to every matching subscriber. srcZID identifies the originating
// peer; populated for both unicast (the Runtime's peer ZID) and
// multicast (decoded from the datagram source).
func (s *Session) onPushFromPeer(p *wire.Push, srcZID wire.ZenohID, aliases *remoteAliases) error {
	full, resolution := s.resolveKey(p.KeyExpr, aliases)
	if resolution != keyResolved {
		if resolution == keyUnknownAlias {
			s.logger.Warn("dispatch PUSH with unknown ExprId alias",
				"scope", p.KeyExpr.Scope)
		}
		return nil
	}
	ke, err := keyexpr.New(full)
	if err != nil {
		s.logger.Warn("dispatch PUSH: unsupported key; skipping", "key", full, "err", err)
		return nil
	}

	sample, ok := PushSampleFromBody(p.Body)
	if !ok {
		return fmt.Errorf("dispatch PUSH: unknown body type %T", p.Body)
	}
	sample.KeyExpr, sample.ParsedKeyExpr, sample.SourceZID = full, ke, srcZID
	sample.QoS = wire.FindQoS(p.Extensions)
	sample.TimestampStack = wire.FindTimestampStack(p.Extensions)
	s.dispatchPush(ke, sample, false)
	return nil
}
