package transport

import (
	"fmt"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// InboundDispatch is the callback a receive loop invokes for each decoded
// network message header. The Reader is positioned immediately after the
// header byte; the callback MUST consume the complete message body (via the
// appropriate wire.Decode*) so the next iteration can advance.
//
// Returning an error stops processing of the batch. The unicast reader then
// closes the link; the multicast one only drops the rest of the datagram.
type InboundDispatch func(h codec.Header, r *codec.Reader) error

// DispatchFrameMessages hands each network message of a FRAME body to
// dispatch, until the batch is exhausted or the next header byte is not a
// network message: the following transport message of the same batch (e.g. a
// new FRAME for a different reliability/priority lane) starts there. Each
// message counts in stats, which may be nil, on priority prio.
func DispatchFrameMessages(r *codec.Reader, prio uint8, dispatch InboundDispatch, stats *TrafficStats) error {
	for r.Len() > 0 {
		b, err := r.PeekByte()
		if err != nil {
			return err
		}
		if !wire.IsNetworkMessageID(b & codec.HdrIDMask) {
			return nil
		}
		start := r.Len()
		h, err := r.DecodeHeader()
		if err != nil {
			return fmt.Errorf("network header: %w", err)
		}
		before := r.Len()
		if err := dispatch(h, r); err != nil {
			return err
		}
		stats.AddRxMessage(prio, start-r.Len())
		// Safety net: if bytes remain but dispatch didn't consume any,
		// we'd loop forever on the same header. Empty-body messages
		// legitimately leave r.Len() == 0 here, so only error when there
		// are unread bytes.
		if r.Len() > 0 && r.Len() == before {
			return fmt.Errorf("dispatch did not consume network message id=%#x", h.ID)
		}
	}
	return nil
}

// DispatchReassembled is DispatchFrameMessages for a fully reassembled
// FRAGMENT chain. Unlike a FRAME body inside a batch, the buffer contains
// nothing but network messages, so a non-network header byte is corruption
// rather than a frame boundary.
func DispatchReassembled(body []byte, prio uint8, dispatch InboundDispatch, stats *TrafficStats) error {
	r := codec.NewReader(body)
	if err := DispatchFrameMessages(r, prio, dispatch, stats); err != nil {
		return err
	}
	if r.Len() > 0 {
		return fmt.Errorf("reassembled body: %d bytes after the last network message", r.Len())
	}
	return nil
}
