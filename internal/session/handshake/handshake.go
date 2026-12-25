package handshake

import (
	"context"
	"fmt"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/limits"
	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// Config captures the locally-chosen parameters of either side of the
// INIT/OPEN exchange: what the initiator proposes, or what the responder
// is prepared to accept. Negotiable fields settle on the smaller value.
type Config struct {
	ZID         wire.ZenohID
	WhatAmI     wire.WhatAmI
	BatchSize   uint16 // max batch size we are willing to receive
	LeaseMillis uint64 // lease duration we propose (milliseconds)
	Resolution  wire.Resolution
	EnableQoS   bool // offer or accept the QoS lanes
	// EnableCompression offers or accepts LZ4 batch compression; it is
	// used only if both sides enable it.
	EnableCompression bool
	// ExpectedZID, when non-empty, is the ZID the responder must present in
	// its INIT ACK; only the initiator checks it. This guards against stale
	// or reused locators only; it is not peer authentication, since HELLO
	// and INIT ACK ZIDs are both unauthenticated.
	ExpectedZID wire.ZenohID
	// UsrPwd is the user/password authentication; nil when it is off. An
	// initiator logs in with its credentials, if it has any. A responder
	// requires initiators to log in as a user of its Dictionary.
	UsrPwd *UsrPwd
}

// DefaultConfig builds a config with the project-wide defaults
// (batch_size=65535 or less on a microcontroller, lease=10s,
// resolution=0x0A, QoS enabled). Caller must fill ZID and WhatAmI.
func DefaultConfig() Config {
	return Config{
		BatchSize:   limits.BatchSize,
		LeaseMillis: 10_000,
		Resolution:  wire.DefaultResolution,
		EnableQoS:   true,
	}
}

// validate checks the fields both sides need; errPrefix names the side.
func (c *Config) validate(errPrefix string) error {
	if !c.ZID.IsValid() {
		return fmt.Errorf("%s: local ZID must be 1..16 bytes", errPrefix)
	}
	if c.BatchSize == 0 {
		return fmt.Errorf("%s: BatchSize must be > 0", errPrefix)
	}
	if c.LeaseMillis == 0 {
		return fmt.Errorf("%s: LeaseMillis must be > 0", errPrefix)
	}
	return nil
}

// Result is the negotiated post-handshake state both peers agreed on.
type Result struct {
	PeerZID              wire.ZenohID
	PeerWhatAmI          wire.WhatAmI
	NegotiatedBatchSize  uint16
	NegotiatedResolution wire.Resolution
	// MyLeaseMillis / PeerLeaseMillis: each side announces its own lease —
	// a commitment to transmit within it. Local keepalive cadence is
	// derived from MyLeaseMillis (we must send within the lease we
	// announced); the lease-watchdog uses PeerLeaseMillis (the peer
	// promised to send within its own lease).
	MyLeaseMillis   uint64
	PeerLeaseMillis uint64
	MyInitialSN     uint64
	PeerInitialSN   uint64
	QoSEnabled      bool
	// CompressionEnabled reports that both sides enabled batch
	// compression, so every batch after the handshake carries the
	// compression header.
	CompressionEnabled bool
}

// DoInitiator runs the 4-message INIT/OPEN exchange as the initiator.
//
// Flow:
//
//	A → INIT SYN
//	A ← INIT ACK (version check, cookie, negotiate batch/resolution)
//	A → OPEN SYN (echo cookie, propose lease + initial_sn)
//	A ← OPEN ACK (peer's lease + initial_sn)
//
// Returns the negotiated parameters or an error on CLOSE / wire / version
// failure. CONNECTION_TO_SELF (peer ZID equals ours) is detected at INIT ACK
// and surfaced as the dedicated CLOSE reason.
//
// A peer that accepts the connection but never answers would otherwise
// block the ACK reads forever, so ctx bounds the whole exchange: when it
// is cancelled or its deadline passes, the link is closed to unblock the
// pending read and the returned error wraps ctx.Err(). The link is
// unusable after such an abort.
func DoInitiator(ctx context.Context, lnk link.Link, cfg Config) (*Result, error) {
	return runHandshake(ctx, lnk, "handshake", func() (*Result, error) {
		return doHandshake(lnk, cfg)
	})
}

func doHandshake(lnk link.Link, cfg Config) (*Result, error) {
	if err := cfg.validate("handshake"); err != nil {
		return nil, err
	}
	cfg.BatchSize = min(cfg.BatchSize, link.MaxBatchSize(lnk))

	// --- INIT SYN ---
	initSyn := &wire.Init{
		Ack:         false,
		Version:     wire.ProtoVersion,
		ZID:         cfg.ZID,
		WhatAmI:     cfg.WhatAmI,
		HasSizeInfo: true,
		Resolution:  cfg.Resolution,
		BatchSize:   cfg.BatchSize,
	}
	if cfg.EnableQoS {
		initSyn.Extensions = append(initSyn.Extensions, qosExt())
	}
	if cfg.EnableCompression {
		initSyn.Extensions = append(initSyn.Extensions, compressionExt())
	}
	authenticate := cfg.UsrPwd.hasCredentials()
	if authenticate {
		ext, err := usrpwdInitSynExt()
		if err != nil {
			return nil, fmt.Errorf("handshake: %w", err)
		}
		initSyn.Extensions = append(initSyn.Extensions, ext)
	}
	if err := writeTransport(lnk, initSyn); err != nil {
		return nil, fmt.Errorf("send INIT SYN: %w", err)
	}

	// --- INIT ACK ---
	initAck, err := readInitAck(lnk)
	if err != nil {
		return nil, err
	}
	if initAck.Version != wire.ProtoVersion {
		return nil, fmt.Errorf("handshake: peer version %#x, want %#x", initAck.Version, wire.ProtoVersion)
	}
	if initAck.ZID.Equal(cfg.ZID) {
		_ = sendClose(lnk, wire.CloseReasonConnectionToSelf)
		return nil, &CloseReasonErr{Reason: wire.CloseReasonConnectionToSelf}
	}
	if cfg.ExpectedZID.Len() > 0 && !initAck.ZID.Equal(cfg.ExpectedZID) {
		_ = sendClose(lnk, wire.CloseReasonInvalid)
		return nil, fmt.Errorf("handshake: peer ZID %x, want %x",
			initAck.ZID.Bytes, cfg.ExpectedZID.Bytes)
	}

	// Negotiate: batch_size = min(proposed, peer's). The responder may
	// lower the resolution per field but never raise it — a non-conforming
	// ack above our proposal must fail the handshake, or our SN mask would
	// exceed what we offered (rust establishment/open.rs closes with
	// INVALID in that case).
	negBatch := cfg.BatchSize
	if initAck.HasSizeInfo && initAck.BatchSize < negBatch {
		negBatch = initAck.BatchSize
	}
	negResolution := cfg.Resolution
	if initAck.HasSizeInfo {
		for _, f := range []wire.Field{wire.FieldFrameSN, wire.FieldRequestID} {
			if initAck.Resolution.Code(f) > cfg.Resolution.Code(f) {
				_ = sendClose(lnk, wire.CloseReasonInvalid)
				return nil, fmt.Errorf("handshake: peer raised resolution field %d to code %d (offered %d)",
					f, initAck.Resolution.Code(f), cfg.Resolution.Code(f))
			}
		}
		negResolution = initAck.Resolution
	}

	// Compute my initial SN from (my ZID, peer ZID, fsn bits).
	fsnBits := negResolution.Bits(wire.FieldFrameSN)
	myInitialSN := ComputeInitialSN(cfg.ZID.Bytes, initAck.ZID.Bytes, fsnBits)

	// --- OPEN SYN ---
	openSyn := &wire.Open{
		Ack:          false,
		LeaseSeconds: false,
		Lease:        cfg.LeaseMillis,
		InitialSN:    myInitialSN,
		Cookie:       initAck.Cookie,
	}
	// QoS is negotiated at INIT: if the peer echoed the QoS ext in INIT ACK,
	// transport lanes are enabled. OPEN ACK may or may not echo it; we
	// don't require it there (matching zenoh-rust).
	qosAccepted := cfg.EnableQoS && hasQoSExt(initAck.Extensions)
	// Echo QoS in OPEN SYN if both sides agreed at INIT time
	// (spec open-accept.adoc §OpenSyn Extensions).
	if qosAccepted {
		openSyn.Extensions = append(openSyn.Extensions, qosExt())
	}
	if authenticate {
		ext, err := usrpwdOpenSynExt(cfg.UsrPwd, initAck.Extensions)
		if err != nil {
			_ = sendAuthClose(lnk)
			return nil, fmt.Errorf("handshake: %w", err)
		}
		openSyn.Extensions = append(openSyn.Extensions, ext)
	}
	if err := writeTransport(lnk, openSyn); err != nil {
		return nil, fmt.Errorf("send OPEN SYN: %w", err)
	}

	// --- OPEN ACK ---
	openAck, err := readOpenAck(lnk)
	if err != nil {
		if authenticate {
			// A responder that rejects the credentials closes the link
			// instead of answering.
			return nil, fmt.Errorf("%w (the peer may have rejected the user/password)", err)
		}
		return nil, err
	}
	if authenticate {
		if err := checkUsrPwdOpenAck(openAck.Extensions); err != nil {
			_ = sendAuthClose(lnk)
			return nil, fmt.Errorf("handshake: %w", err)
		}
	}
	peerLeaseMs := openAck.Lease
	if openAck.LeaseSeconds {
		peerLeaseMs *= 1000
	}
	peerInitialSN := openAck.InitialSN

	return &Result{
		PeerZID:              initAck.ZID,
		PeerWhatAmI:          initAck.WhatAmI,
		NegotiatedBatchSize:  negBatch,
		NegotiatedResolution: negResolution,
		MyLeaseMillis:        cfg.LeaseMillis,
		PeerLeaseMillis:      peerLeaseMs,
		MyInitialSN:          myInitialSN,
		PeerInitialSN:        peerInitialSN,
		QoSEnabled:           qosAccepted,
		CompressionEnabled:   cfg.EnableCompression && hasCompressionExt(initAck.Extensions),
	}, nil
}

// qosExt builds the QoS Unit extension.
func qosExt() codec.Extension {
	return codec.Extension{
		Header: codec.ExtHeader{ID: wire.ExtIDQoS, Encoding: codec.ExtEncUnit},
	}
}

// hasQoSExt reports whether the chain contains the QoS Unit (ID 0x01) ext.
func hasQoSExt(exts []codec.Extension) bool {
	for _, e := range exts {
		if e.Header.ID == wire.ExtIDQoS && e.Header.Encoding == codec.ExtEncUnit {
			return true
		}
	}
	return false
}

// --- helpers ---

// runHandshake runs fn while closing link if ctx ends first. The link's
// Read/Write methods take no context, so closing it is the only way to
// interrupt a read blocked on an unresponsive peer.
func runHandshake(ctx context.Context, lnk link.Link, errPrefix string, fn func() (*Result, error)) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%s: aborted: %w", errPrefix, err)
	}
	stop := context.AfterFunc(ctx, func() { _ = lnk.Close() })
	res, err := fn()
	// stop() fails once the close has started, which makes even a
	// handshake that just succeeded unusable. It can also win the race
	// after ctx is already done (Done closes before AfterFunc fires), so
	// check ctx.Err() too rather than report success past the deadline.
	// Either way the ctx error is the root cause of whatever read/write
	// error fn saw.
	if !stop() || ctx.Err() != nil {
		_ = lnk.Close()
		return nil, fmt.Errorf("%s: aborted: %w", errPrefix, ctx.Err())
	}
	return res, err
}

func writeTransport(lnk link.Link, msg codec.Encoder) error {
	w := codec.NewWriter(64)
	if err := msg.EncodeTo(w); err != nil {
		return err
	}
	return lnk.WriteBatch(w.Bytes())
}

// readHandshakeAck reads one transport message, translates a CLOSE into a
// CloseReasonErr, verifies the header ID matches wantID, and decodes via
// the supplied decoder. The returned message has its Ack flag verified by
// the caller (different messages store Ack in different fields, so we
// can't check it here).
func readHandshakeAck[T any](
	lnk link.Link,
	label string,
	wantID byte,
	decode func(*codec.Reader, codec.Header) (T, error),
) (T, error) {
	var zero T
	buf := make([]byte, limits.BatchSize)
	n, err := lnk.ReadBatch(buf)
	if err != nil {
		return zero, fmt.Errorf("read %s: %w", label, err)
	}
	r := codec.NewReader(buf[:n])
	h, err := r.DecodeHeader()
	if err != nil {
		return zero, err
	}
	if h.ID == wire.IDTransportClose {
		return zero, decodeCloseAsError(r, h)
	}
	if h.ID != wantID {
		return zero, fmt.Errorf("handshake: expected %s (id=%#x), got id=%#x", label, wantID, h.ID)
	}
	m, err := decode(r, h)
	if err != nil {
		return zero, fmt.Errorf("decode %s: %w", label, err)
	}
	return m, nil
}

func readInitAck(lnk link.Link) (*wire.Init, error) {
	m, err := readHandshakeAck(lnk, "INIT ACK", wire.IDTransportInit, wire.DecodeInit)
	if err != nil {
		return nil, err
	}
	if !m.Ack {
		return nil, fmt.Errorf("handshake: expected INIT ACK (A=1), got INIT SYN")
	}
	return m, nil
}

func readOpenAck(lnk link.Link) (*wire.Open, error) {
	m, err := readHandshakeAck(lnk, "OPEN ACK", wire.IDTransportOpen, wire.DecodeOpen)
	if err != nil {
		return nil, err
	}
	if !m.Ack {
		return nil, fmt.Errorf("handshake: expected OPEN ACK (A=1), got OPEN SYN")
	}
	return m, nil
}

func decodeCloseAsError(r *codec.Reader, h codec.Header) error {
	cl, err := wire.DecodeClose(r, h)
	if err != nil {
		return fmt.Errorf("decode peer CLOSE: %w", err)
	}
	return &CloseReasonErr{Reason: cl.Reason}
}

// sendClose emits a session-scoped CLOSE with the given reason. Errors are
// suppressed because we're already in a failure path.
func sendClose(lnk link.Link, reason uint8) error {
	return writeTransport(lnk, &wire.Close{Session: true, Reason: reason})
}

// CloseReasonErr reports that the handshake ended with a CLOSE, sent by
// either side.
type CloseReasonErr struct {
	Reason uint8
}

func (e *CloseReasonErr) Error() string {
	return fmt.Sprintf("peer closed session (reason 0x%02x)", e.Reason)
}
