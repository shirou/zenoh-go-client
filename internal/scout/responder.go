package scout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// maxLocators is what the count field of a HELLO can hold.
const maxLocators = 0xFF

// ResponderOptions configure a Responder.
type ResponderOptions struct {
	// MulticastAddress is the "host:port" group to listen on. Empty means
	// DefaultMulticastAddressV4.
	MulticastAddress string
	// MulticastInterface is the interface on which the group is joined.
	// nil = OS default.
	MulticastInterface *net.Interface
	// ZID and WhatAmI describe the answering node. A SCOUT that carries
	// ZID is the node's own and gets no answer.
	ZID     wire.ZenohID
	WhatAmI wire.WhatAmI
	// Locators returns the locators to tell the scouter at src, most
	// useful first. It is called for each answer.
	Locators func(src net.IP) []string
}

// Responder answers the SCOUTs that arrive on a multicast group.
type Responder struct {
	opts    ResponderOptions
	sockets *link.MulticastSockets
	conn    *net.UDPConn
}

// NewResponder joins the multicast group. SCOUTs that arrive from then on
// are answered once Run is called, which also releases the socket.
func NewResponder(opts ResponderOptions) (*Responder, error) {
	sockets, err := link.OpenMulticast(link.MulticastPlan{
		Group:        scoutMulticastAddress(opts.MulticastAddress),
		Interface:    opts.MulticastInterface,
		EnableListen: true,
	})
	if err != nil {
		return nil, err
	}
	// A group is of one IP family, so exactly one socket is open. Package net
	// binds it to the unspecified address rather than to the group, so answers
	// sent from it have a proper source address.
	return &Responder{opts: opts, sockets: sockets, conn: sockets.Conns()[0]}, nil
}

// Run answers SCOUTs until ctx is cancelled, then closes the socket.
func (r *Responder) Run(ctx context.Context) {
	defer r.sockets.CloseAll()
	stop := context.AfterFunc(ctx, r.sockets.UnblockReaders)
	defer stop()

	logger := slog.Default()
	buf := make([]byte, readBufSize)
	for {
		n, src, err := r.conn.ReadFromUDP(buf)
		if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			// Some systems report here that an earlier answer was
			// undeliverable, so one failure does not end the loop.
			logger.Debug("scout: read SCOUT failed", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		answer, err := r.answer(buf[:n], src.IP)
		if err != nil {
			logger.Debug("scout: cannot answer datagram", "src", src.String(), "err", err)
			continue
		}
		if answer == nil {
			continue
		}
		if _, err := r.conn.WriteToUDP(answer, src); err != nil {
			logger.Debug("scout: send HELLO failed", "dst", src.String(), "err", err)
		}
	}
}

// answer returns the encoded HELLO for a datagram from src, or nil if it
// calls for none.
func (r *Responder) answer(datagram []byte, src net.IP) ([]byte, error) {
	rd := codec.NewReader(datagram)
	h, err := rd.DecodeHeader()
	if err != nil {
		return nil, fmt.Errorf("decode header: %w", err)
	}
	if h.ID != wire.IDScoutScout {
		return nil, nil // the HELLO of another node, for example
	}
	msg, err := wire.DecodeScout(rd, h)
	if err != nil {
		return nil, err
	}
	if !msg.Matcher.Matches(r.opts.WhatAmI) || (msg.HasZID() && msg.ZID.Equal(r.opts.ZID)) {
		return nil, nil
	}
	locators := r.opts.Locators(src)
	return codec.EncodeToBytes(&wire.Hello{
		Version:  wire.ProtoVersion,
		WhatAmI:  r.opts.WhatAmI,
		ZID:      r.opts.ZID,
		Locators: locators[:min(len(locators), maxLocators)],
	})
}
