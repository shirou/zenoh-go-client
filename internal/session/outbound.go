package session

import (
	"context"
	"errors"
	goruntime "runtime"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/session/mcast"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

var (
	// ErrNoTransport is returned by the send paths when the session has
	// no unicast Runtime and no multicast Runtime to send through.
	ErrNoTransport = errors.New("session: no transport")
	// ErrConnectionLost is returned when transports existed but none of
	// them accepted the message (link drops, full multicast queues).
	ErrConnectionLost = errors.New("session: connection lost")
)

// Message is a network-layer wire message (PUSH, REQUEST, RESPONSE,
// DECLARE, INTEREST) handed to the send paths.
type Message = codec.Encoder

// AddMulticastRuntime registers rt so the outbound fan-out reaches it.
func (s *Session) AddMulticastRuntime(rt *mcast.Runtime) {
	s.multicastMu.Lock()
	s.multicastRuntimes = append(s.multicastRuntimes, rt)
	s.multicastMu.Unlock()
}

// SnapshotMulticastRuntimes returns every registered multicast runtime.
// Empty when the session has no UDP-multicast endpoint, or after
// CloseMulticastRuntimes.
func (s *Session) SnapshotMulticastRuntimes() []*mcast.Runtime {
	s.multicastMu.Lock()
	defer s.multicastMu.Unlock()
	if len(s.multicastRuntimes) == 0 {
		return nil
	}
	out := make([]*mcast.Runtime, len(s.multicastRuntimes))
	copy(out, s.multicastRuntimes)
	return out
}

// CloseMulticastRuntimes closes and forgets every registered multicast
// runtime. Idempotent.
func (s *Session) CloseMulticastRuntimes() {
	s.multicastMu.Lock()
	rts := s.multicastRuntimes
	s.multicastRuntimes = nil
	s.multicastMu.Unlock()
	for _, rt := range rts {
		_ = rt.Close()
	}
}

// SendControl emits a control-plane message (declarations, INTEREST) on
// the Control priority lane, reliable, non-express, to every transport.
// It always uses a background context because declare / tear-down /
// INTEREST sends must not be abandoned mid-wire; cancellation is via
// Session.Close (propagated through LinkClosed).
func (s *Session) SendControl(msg Message) error {
	return s.Broadcast(context.Background(), msg, nil, nil, wire.QoSPriorityControl, true, false)
}

// SendControlTo is SendControl for a single replay target: the reconnect
// replay path and the multicast new-peer catch-up use it so only the
// fresh link or peer receives the catch-up declarations.
func (s *Session) SendControlTo(target EntityReplayTarget, msg Message) error {
	return s.sendTo(target, msg, wire.QoSPriorityControl, true, false)
}

// Broadcast encodes msg, wraps it in an OutboundMessage with the given
// routing metadata, and sends it to every reachable transport: every
// live unicast Runtime plus every multicast Runtime whose peer table
// contains at least one ZID not already reached via unicast.
//
// When alias is non-nil, aliasedMsg goes to the unicast links that have
// declared alias and msg everywhere else. Each form is encoded only if
// some link needs it.
//
// Returns:
//   - ErrNoTransport when there is no transport at all (no unicast
//     Runtime AND no multicast Runtime configured).
//   - ErrConnectionLost when transports existed but every one of them
//     refused the send (link drops + every multicast OutQ full).
//   - ctx.Err() when the caller's context fired first.
//
// Multicast is best-effort: a full-OutQ drop is recorded against the
// runtime's Dropped() counter and surfaces as a missed delivery, but is
// never counted as delivered and never causes an error on its own.
func (s *Session) Broadcast(ctx context.Context, msg, aliasedMsg Message, alias *LocalAlias, prio wire.QoSPriority, reliable, express bool) error {
	unicastRuntimes := s.SnapshotRuntimes()
	multicastRuntimes := s.SnapshotMulticastRuntimes()
	if len(unicastRuntimes) == 0 && len(multicastRuntimes) == 0 {
		return ErrNoTransport
	}
	var encoded, aliasedEncoded []byte
	encode := func(useAlias bool) ([]byte, error) {
		var err error
		if useAlias {
			if aliasedEncoded == nil {
				aliasedEncoded, err = codec.EncodeToBytes(aliasedMsg)
			}
			return aliasedEncoded, err
		}
		if encoded == nil {
			encoded, err = codec.EncodeToBytes(msg)
		}
		return encoded, err
	}

	// Unicast fan-out, plus build the peer-ZID set the multicast skip
	// uses to detect "every multicast peer is also a unicast peer".
	unicastPeers := make(map[string]struct{}, len(unicastRuntimes))
	var firstErr error
	unicastDelivered := 0
	for _, rt := range unicastRuntimes {
		unicastPeers[string(rt.PeerZIDBytes())] = struct{}{}
		enc, err := encode(alias != nil && rt.HasAlias(alias))
		if err != nil {
			return err
		}
		if err := deliverEncoded(ctx, rt, enc, prio, reliable, express); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		unicastDelivered++
	}

	// Multicast fan-out with prefer-unicast skip. The skip suppresses
	// emissions where every group member is already reachable via a
	// dedicated unicast Runtime — that case the multicast datagram
	// would only produce duplicates. When the group has at least one
	// peer we don't reach over unicast, the emission goes out and the
	// unicast-reachable peers get a duplicate (acknowledged
	// limitation; receiver-side dedup is a follow-up).
	multicastDelivered := 0
	var item transport.OutboundItem
	for _, mrt := range multicastRuntimes {
		if multicastFullyOverlapsUnicast(mrt, unicastPeers) {
			continue
		}
		if item.NetworkMsg == nil {
			enc, err := encode(false)
			if err != nil {
				return err
			}
			item = transport.OutboundItem{NetworkMsg: &transport.OutboundMessage{
				Encoded:  enc,
				Priority: prio,
				Reliable: reliable,
				Express:  express,
			}}
		}
		if mrt.Enqueue(item) {
			multicastDelivered++
		}
	}

	if unicastDelivered+multicastDelivered > 0 {
		// Don't silently swallow a unicast send failure just because a
		// multicast emission covered for it: callers debugging "why
		// didn't peer X get my Put" still need to see this. Best-effort
		// log only — the caller sees nil because at least one transport
		// accepted the bytes.
		if firstErr != nil {
			s.logger.Warn("broadcast: unicast send failed; multicast may cover",
				"err", firstErr,
				"unicast_runtimes", len(unicastRuntimes),
				"unicast_delivered", unicastDelivered,
				"multicast_delivered", multicastDelivered)
		}
		return nil
	}
	// No bytes made it onto any wire. Prefer surfacing the unicast
	// error (more actionable for the caller); otherwise every multicast
	// runtime either dropped the item or was skipped as a duplicate of
	// a unicast send that itself failed, so nothing reached the wire.
	if firstErr != nil {
		return firstErr
	}
	return ErrConnectionLost
}

// multicastFullyOverlapsUnicast reports whether every peer currently
// known to mrt is also reachable through a unicast Runtime — in which
// case multicast emission would be a pure duplicate. An empty peer
// table is treated as "no overlap" (we still want to emit so freshly
// joining peers see DECLAREs).
func multicastFullyOverlapsUnicast(mrt *mcast.Runtime, unicastPeers map[string]struct{}) bool {
	peers := mrt.Table().Snapshot()
	if len(peers) == 0 {
		return false
	}
	for _, p := range peers {
		if _, ok := unicastPeers[string(p.ZID.Bytes)]; !ok {
			return false
		}
	}
	return true
}

// sendTo sends msg to a single replay target. Returns ErrConnectionLost
// when the target's queue refused the item (link drop, or a full
// multicast OutQ).
func (s *Session) sendTo(target EntityReplayTarget, msg Message, prio wire.QoSPriority, reliable, express bool) error {
	if target == nil {
		return ErrNoTransport
	}
	encoded, err := codec.EncodeToBytes(msg)
	if err != nil {
		return err
	}
	item := transport.OutboundItem{NetworkMsg: &transport.OutboundMessage{
		Encoded:  encoded,
		Priority: prio,
		Reliable: reliable,
		Express:  express,
	}}
	if !target.Enqueue(item) {
		return ErrConnectionLost
	}
	return nil
}

// deliverEncoded performs the actual OutQ send. Encoded is shared across
// every runtime in a broadcast — the batcher reads but does not mutate it.
func deliverEncoded(ctx context.Context, rt *Runtime, encoded []byte, prio wire.QoSPriority, reliable, express bool) (err error) {
	// The orchestrator never closes OutQ — shutdown is signalled solely
	// through LinkClosed — so the select below cannot panic on send-to-
	// closed. The recover stays as a narrow safety net in case a future
	// regression reintroduces the close.
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(goruntime.Error); ok {
				err = ErrConnectionLost
				return
			}
			panic(r)
		}
	}()
	select {
	case rt.OutQ <- transport.OutboundItem{NetworkMsg: &transport.OutboundMessage{
		Encoded:  encoded,
		Priority: prio,
		Reliable: reliable,
		Express:  express,
	}}:
		return nil
	case <-rt.LinkClosed:
		return ErrConnectionLost
	case <-ctx.Done():
		return ctx.Err()
	}
}

// BroadcastFarewellClose enqueues a best-effort CLOSE to every live
// unicast Runtime, so a graceful Close tells each peer why the link goes
// away. Runtimes whose link already closed, or whose queue is full, are
// skipped.
func (s *Session) BroadcastFarewellClose() {
	closeBytes, err := codec.EncodeToBytes(&wire.Close{Session: true, Reason: wire.CloseReasonGeneric})
	if err != nil {
		return
	}
	for _, rt := range s.SnapshotRuntimes() {
		farewellTo(rt, closeBytes)
	}
}

// farewellTo enqueues closeBytes on rt without blocking. The orchestrator
// never closes OutQ (shutdown is signalled solely through LinkClosed), so
// the send cannot panic on send-to-closed; the recover stays as a narrow
// safety net in case a future regression reintroduces the close.
func farewellTo(rt *Runtime, closeBytes []byte) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(goruntime.Error); !ok {
				panic(r)
			}
		}
	}()
	select {
	case <-rt.LinkClosed:
		return
	default:
	}
	select {
	case rt.OutQ <- transport.OutboundItem{RawBatch: closeBytes}:
	case <-rt.LinkClosed:
	default:
	}
}
