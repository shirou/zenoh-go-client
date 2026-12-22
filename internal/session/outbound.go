package session

import (
	"context"
	"errors"
	goruntime "runtime"
	"time"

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

// SendQoS says how a network message is sent. The embedded wire.QoS is also
// what the message's QoS extension tells receivers.
type SendQoS struct {
	wire.QoS
	BestEffort bool // use the best-effort channel instead of the reliable one
}

// controlQoS is what declarations and INTERESTs use.
var controlQoS = SendQoS{QoS: wire.QoS{Priority: wire.QoSPriorityControl, DontDrop: true}}

// droppable reports whether congestion may drop the message, as
// zenoh-rust's NetworkMessage::is_droppable does.
func (q SendQoS) droppable() bool { return q.BestEffort || !q.DontDrop }

func (q SendQoS) outbound(encoded []byte) transport.OutboundItem {
	return transport.OutboundItem{NetworkMsg: &transport.OutboundMessage{
		Encoded:  encoded,
		Priority: q.Priority,
		Reliable: !q.BestEffort,
		Express:  q.Express,
	}}
}

// waitBeforeDrop is how long a droppable message waits for room in a
// link's queue (rust transport/unicast tx.queue.congestion_control.drop.
// wait_before_drop: 1000 µs).
const waitBeforeDrop = time.Millisecond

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
	return s.Broadcast(context.Background(), msg, nil, nil, controlQoS)
}

// SendControlTo is SendControl for a single replay target: the reconnect
// replay path and the multicast new-peer catch-up use it so only the
// fresh link or peer receives the catch-up declarations.
func (s *Session) SendControlTo(target EntityReplayTarget, msg Message) error {
	return s.sendTo(target, msg, controlQoS)
}

// Broadcast encodes msg and sends it to every reachable transport: every
// live unicast Runtime plus every multicast Runtime whose peer table
// contains at least one ZID not already reached via unicast.
//
// When alias is non-nil, aliasedMsg goes to the unicast links that have
// declared alias and msg everywhere else. Each form is encoded only if
// some link needs it.
//
// Returns:
//   - ErrNoTransport when a client has no link.
//   - ErrConnectionLost when transports existed but every one of them
//     refused the send (link drops + every multicast OutQ full).
//   - ctx.Err() when the caller's context fired first.
//
// A peer may have nobody to send to, and peers may leave at any time, so
// in peer mode neither having no link nor losing one is an error. Peers
// that connect later get the declarations by replay. A message that only a
// full multicast OutQ kept from being sent is still an ErrConnectionLost.
//
// A message that congestion may drop (see SendQoS) and that a link had no
// room for is counted in the traffic statistics. That is not an error.
//
// Multicast is best-effort: a full-OutQ drop is recorded against the
// runtime's Dropped() counter and surfaces as a missed delivery, but is
// never counted as delivered and never causes an error on its own.
func (s *Session) Broadcast(ctx context.Context, msg, aliasedMsg Message, alias *LocalAlias, qos SendQoS) error {
	_, err := s.broadcast(ctx, msg, aliasedMsg, alias, qos)
	return err
}

// broadcast is Broadcast that also returns the unicast links that
// accepted the message.
func (s *Session) broadcast(ctx context.Context, msg, aliasedMsg Message, alias *LocalAlias, qos SendQoS) (reached []*Runtime, err error) {
	unicastRuntimes := s.SnapshotRuntimes()
	multicastRuntimes := s.SnapshotMulticastRuntimes()
	if len(unicastRuntimes) == 0 && len(multicastRuntimes) == 0 {
		if s.multiRuntime {
			return nil, nil
		}
		return nil, ErrNoTransport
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
		enc, err := encode(alias != nil && rt.HasAlias(alias))
		if err != nil {
			return nil, err
		}
		sent, err := s.deliverEncoded(ctx, rt, enc, qos)
		if s.multiRuntime && errors.Is(err, ErrConnectionLost) {
			continue // multicast may still reach the peer
		}
		unicastPeers[string(rt.PeerZIDBytes())] = struct{}{}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		unicastDelivered++
		if sent {
			reached = append(reached, rt)
		}
	}

	// Multicast fan-out with prefer-unicast skip. The skip suppresses
	// emissions where every group member is already reachable via a
	// dedicated unicast Runtime — that case the multicast datagram
	// would only produce duplicates. When the group has at least one
	// peer we don't reach over unicast, the emission goes out and the
	// unicast-reachable peers get a duplicate (acknowledged
	// limitation; receiver-side dedup is a follow-up).
	multicastDelivered, multicastRefused := 0, 0
	var item transport.OutboundItem
	for _, mrt := range multicastRuntimes {
		if multicastFullyOverlapsUnicast(mrt, unicastPeers) {
			continue
		}
		if item.NetworkMsg == nil {
			enc, err := encode(false)
			if err != nil {
				return nil, err
			}
			item = qos.outbound(enc)
		}
		if mrt.Enqueue(item) {
			multicastDelivered++
		} else {
			multicastRefused++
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
		return reached, nil
	}
	// No bytes made it onto any wire. Prefer surfacing the unicast
	// error (more actionable for the caller); otherwise every multicast
	// runtime either dropped the item or was skipped as a duplicate of
	// a unicast send that itself failed, so nothing reached the wire.
	if firstErr != nil {
		return nil, firstErr
	}
	if s.multiRuntime && multicastRefused == 0 {
		return nil, nil // the peers left meanwhile
	}
	return nil, ErrConnectionLost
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
func (s *Session) sendTo(target EntityReplayTarget, msg Message, qos SendQoS) error {
	if target == nil {
		return ErrNoTransport
	}
	encoded, err := codec.EncodeToBytes(msg)
	if err != nil {
		return err
	}
	if !target.Enqueue(qos.outbound(encoded)) {
		return ErrConnectionLost
	}
	return nil
}

// sendToPeer sends msg over the unicast link to the given node. The error
// is ErrNoTransport when the session has no link at all, ErrConnectionLost
// when it has none to that node.
func (s *Session) sendToPeer(ctx context.Context, peerZID string, msg Message, qos SendQoS) error {
	rt := s.RuntimeFor([]byte(peerZID))
	if rt == nil {
		if len(s.SnapshotRuntimes()) == 0 {
			return ErrNoTransport
		}
		return ErrConnectionLost
	}
	encoded, err := codec.EncodeToBytes(msg)
	if err != nil {
		return err
	}
	_, err = s.deliverEncoded(ctx, rt, encoded, qos)
	return err
}

// deliverEncoded performs the actual OutQ send. Encoded is shared across
// every runtime in a broadcast — the batcher reads but does not mutate it.
//
// While the queue is full, a droppable message waits waitBeforeDrop and is
// then discarded (sent is false and err nil); any other message waits
// until there is room, the link closes or ctx is done.
func (s *Session) deliverEncoded(ctx context.Context, rt *Runtime, encoded []byte, qos SendQoS) (sent bool, err error) {
	// The orchestrator never closes OutQ — shutdown is signalled solely
	// through LinkClosed — so the select below cannot panic on send-to-
	// closed. The recover stays as a narrow safety net in case a future
	// regression reintroduces the close.
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(goruntime.Error); ok {
				sent, err = false, ErrConnectionLost
				return
			}
			panic(r)
		}
	}()
	item := qos.outbound(encoded)
	var giveUp <-chan time.Time
	if qos.droppable() {
		select {
		case <-rt.LinkClosed:
			return false, ErrConnectionLost
		case rt.OutQ <- item:
			return true, nil
		default:
		}
		timer := time.NewTimer(waitBeforeDrop)
		defer timer.Stop()
		giveUp = timer.C
	}
	select {
	case rt.OutQ <- item:
		return true, nil
	case <-giveUp:
		s.stats.AddTxDropped(1)
		return false, nil
	case <-rt.LinkClosed:
		return false, ErrConnectionLost
	case <-ctx.Done():
		return false, ctx.Err()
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
