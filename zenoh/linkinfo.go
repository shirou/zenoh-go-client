package zenoh

import "github.com/shirou/zenoh-go-client/internal/session"

// LinkInfo is a snapshot of the currently-active link.
//
// The value is copied at the moment Session.LinkInfo is called; it does not
// track subsequent reconnects or CLOSE events. Session.LinkInfo returns nil
// when no link is active (session closed, or reconnect in progress).
type LinkInfo struct {
	// Scheme is the transport scheme (e.g. "tcp", "tls",
	// "unixsock-stream", "ws" or "wss").
	Scheme string

	// LocalAddress is the local endpoint of the connection (e.g.
	// "192.0.2.1:54321"). Empty when the transport has no meaningful local
	// address.
	LocalAddress string

	// RemoteAddress is the peer address portion of the locator
	// (e.g. "192.0.2.9:7447").
	RemoteAddress string

	// RemoteLocator is the full locator string the link was dialed with
	// (e.g. "tcp/192.0.2.9:7447").
	RemoteLocator string

	// PeerZID is the remote node's ZenohID.
	PeerZID Id

	// PeerWhatAmI is the role advertised by the peer (Router / Peer / Client).
	PeerWhatAmI WhatAmI

	// NegotiatedBatchSize is the largest batch, in bytes, that both sides
	// accept.
	NegotiatedBatchSize uint16

	// NegotiatedResolution holds the agreed widths of frame sequence numbers
	// (bits 0-1) and request ids (bits 2-3). The codes 0 to 3 stand for 7,
	// 14, 28 and 63 bits.
	NegotiatedResolution uint8

	// LocalLeaseMillis is the lease this session announced: the remote node
	// may close the link after hearing nothing for that long.
	LocalLeaseMillis uint64

	// PeerLeaseMillis is the lease the remote node announced: the session
	// closes the link after hearing nothing for that long.
	PeerLeaseMillis uint64

	// QoSEnabled reports whether each priority has its own lane on the link.
	// Without that no priority overtakes another, but subscribers still see
	// the priority of each sample.
	QoSEnabled bool

	// CompressionEnabled reports whether LZ4 batch compression was
	// negotiated.
	CompressionEnabled bool
}

// LinkInfo returns a snapshot of the currently-active link, or nil if the
// session has no link (closed, or currently reconnecting).
func (s *Session) LinkInfo() *LinkInfo {
	if s.closed.Load() {
		return nil
	}
	info, ok := linkInfoFrom(s.snapshotRuntime())
	if !ok {
		return nil
	}
	return &info
}

// linkInfoFrom describes the link of rt. ok is false when rt is nil.
func linkInfoFrom(rt *session.Runtime) (info LinkInfo, ok bool) {
	if rt == nil || rt.Result == nil {
		return LinkInfo{}, false
	}
	loc := rt.LinkRemoteLocator()
	return LinkInfo{
		Scheme:               string(loc.Scheme),
		LocalAddress:         rt.LinkLocalAddress(),
		RemoteAddress:        loc.Address,
		RemoteLocator:        loc.String(),
		PeerZID:              idFromWireID(rt.Result.PeerZID),
		PeerWhatAmI:          WhatAmI(rt.Result.PeerWhatAmI),
		NegotiatedBatchSize:  rt.Result.NegotiatedBatchSize,
		NegotiatedResolution: uint8(rt.Result.NegotiatedResolution),
		LocalLeaseMillis:     rt.Result.MyLeaseMillis,
		PeerLeaseMillis:      rt.Result.PeerLeaseMillis,
		QoSEnabled:           rt.Result.QoSEnabled,
		CompressionEnabled:   rt.Result.CompressionEnabled,
	}, true
}
