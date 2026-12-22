package session

import (
	"fmt"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/session/mcast"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// StartMulticastPeer starts a multicast peer whose traffic counts in this
// session's statistics and whose inbound messages reach this session's
// entities: it sets cfg.Stats and cfg.DispatchFor. The caller registers the
// runtime with AddMulticastRuntime.
func (s *Session) StartMulticastPeer(cfg mcast.Config) (*mcast.Runtime, error) {
	cfg.Stats = &s.stats
	cfg.DispatchFor = s.multicastDispatcherForPeer
	if cfg.Logger == nil {
		cfg.Logger = s.logger
	}
	return mcast.Start(cfg)
}

// multicastDispatcherForPeer returns the inbound dispatcher for one peer
// of a multicast group. It mirrors NetworkDispatcherForPeer for the
// message types that make sense on a best-effort multicast group:
//
//   - PUSH and DECLARE are routed through the normal session
//     handlers, with the originating peer's ZID stamped onto the
//     PushSample so future per-peer accounting work can use it.
//   - REQUEST / RESPONSE / RESPONSE_FINAL / INTEREST are explicitly
//     out of scope for multicast pub/sub propagation; they are
//     dropped with a Debug log so a misconfigured peer (or a future
//     extension) is visible in the trace but does not crash dispatch.
//   - Network OAM is decoded and ignored, matching unicast.
//
// Each call starts an empty table for the aliases the peer declares: peers
// pick ids independently, as unicast links do.
func (s *Session) multicastDispatcherForPeer(srcZID wire.ZenohID) transport.InboundDispatch {
	aliases := newRemoteAliases()
	return func(h codec.Header, r *codec.Reader) error {
		switch h.ID {
		case wire.IDNetworkPush:
			push, err := wire.DecodePush(r, h)
			if err != nil {
				return fmt.Errorf("multicast dispatch PUSH: %w", err)
			}
			return s.onPushFromPeer(push, srcZID, aliases)
		case wire.IDNetworkDeclare:
			d, err := wire.DecodeDeclare(r, h)
			if err != nil {
				return fmt.Errorf("multicast dispatch DECLARE: %w", err)
			}
			return s.onDeclareFromPeer(d, srcZID, aliases)
		case wire.IDNetworkRequest, wire.IDNetworkResponse,
			wire.IDNetworkResponseFinal, wire.IDNetworkInterest,
			wire.IDNetworkOAM:
			// Multicast queries and interests are not in the supported
			// feature set, and OAM is ignored as on unicast. Each is
			// decoded in full so the reader lands on the next message of
			// the same FRAME instead of discarding the rest of the batch.
			if err := skipNetworkMessage(r, h); err != nil {
				return fmt.Errorf("multicast dispatch: %w", err)
			}
			if h.ID != wire.IDNetworkOAM {
				s.logger.Debug("multicast: dropping query/interest message",
					"src", srcZID, "msg_id", h.ID)
			}
			return nil
		default:
			return fmt.Errorf("multicast dispatch: unexpected msg id=%#x", h.ID)
		}
	}
}

// skipNetworkMessage decodes and discards one network message whose header
// has already been read. Decoding (rather than skipping the rest of the
// reader) keeps the later messages of the same batch.
func skipNetworkMessage(r *codec.Reader, h codec.Header) error {
	var err error
	switch h.ID {
	case wire.IDNetworkRequest:
		_, err = wire.DecodeRequest(r, h)
	case wire.IDNetworkResponse:
		_, err = wire.DecodeResponse(r, h)
	case wire.IDNetworkResponseFinal:
		_, err = wire.DecodeResponseFinal(r, h)
	case wire.IDNetworkInterest:
		_, err = wire.DecodeInterest(r, h)
	case wire.IDNetworkOAM:
		_, err = wire.DecodeOAM(r, h)
	default:
		return fmt.Errorf("skip: unexpected msg id=%#x", h.ID)
	}
	if err != nil {
		return fmt.Errorf("skip msg id=%#x: %w", h.ID, err)
	}
	return nil
}
