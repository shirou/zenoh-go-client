package mcast

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// Config captures the inputs the Multicast lifecycle needs.
type Config struct {
	Link             *link.UDPMulticastLink
	ZID              wire.ZenohID
	WhatAmI          wire.WhatAmI
	LeaseMillis      uint64
	KeepAliveDivisor int // JOIN cadence = lease / divisor; 0 → 4
	Resolution       wire.Resolution
	BatchSize        uint16
	// InitialSNs are advertised in JOIN and seeded into the outbound
	// batcher. Why both: receivers validate FRAME SNs against what
	// JOIN announced, mirroring rust's tct.sync(*sn). Zero-valued =
	// auto-generate via GenerateMulticastInitialSNs.
	InitialSNs wire.LaneSNs
	// QoS selects per-priority lanes: JOIN carries the QoS lane-SN
	// extension and FRAMEs carry a QoS extension. When false the group
	// uses one lane per reliability and neither extension is sent. Every
	// node of the group must agree: a rust peer without
	// transport/multicast/qos/enabled ignores a JOIN that has the
	// extension, and one with it panics on FRAMEs from a peer without it
	// (multicast/rx.rs).
	QoS              bool
	MaxMsgSz         int           // per-peer FRAGMENT reassembly cap; 0 → 1 GiB
	OutQSize         int           // outbound buffer depth; 0 → 1024
	EvictionInterval time.Duration // 0 → lease/4
	// DispatchFor returns the callback for the network messages of one
	// peer. It is called when a JOIN introduces the peer, and again if the
	// peer returns after its lease expired, so per-peer decoding state
	// such as key aliases can live in the callback. It must not use the
	// peer table, whose lock is held during the call. nil = drop inbound
	// network messages.
	DispatchFor func(peer wire.ZenohID) transport.InboundDispatch
	// OnPeerJoin / OnPeerGone receive the runtime alongside the entry
	// so the callback can target it without a separate registration
	// step — avoids the "first JOIN arrives before we've stored the
	// runtime pointer externally" race.
	OnPeerJoin, OnPeerGone func(*Runtime, *PeerEntry)
	Stats                  *transport.TrafficStats // nil = not counted
	Logger                 *slog.Logger            // nil = slog.Default()
}

// Runtime owns the multicast Link and the goroutines that
// service it: JOIN-send loop, JOIN-receive loop, outbound writer, and
// eviction loop. The outbound writer is the same transport.WriterLoop
// the unicast Runtime uses; multicast just feeds it a UDPMulticastLink.
type Runtime struct {
	link     *link.UDPMulticastLink
	table    *PeerTable
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	logger   *slog.Logger
	closed   atomic.Bool
	outQ     chan transport.OutboundItem
	batcher  *transport.Batcher
	selfZID  wire.ZenohID
	maxMsgSz int
	snMask   uint64
	dropped  atomic.Uint64
	// txLink is the link with its writes counted in stats.
	txLink     link.Link
	stats      *transport.TrafficStats
	linkClosed chan struct{}
	writerDone chan struct{}
}

// Table is the live peer table.
func (rt *Runtime) Table() *PeerTable { return rt.table }

// Dropped returns the cumulative count of best-effort outbound items
// the multicast OutQ refused because it was full.
func (rt *Runtime) Dropped() uint64 { return rt.dropped.Load() }

// Enqueue queues item for transmission on the multicast group.
// Non-blocking: returns true on accept, false on full-queue or
// torn-down runtime. Multicast is best-effort by design — the caller
// has no useful retry, so the policy is "drop and move on."
func (rt *Runtime) Enqueue(item transport.OutboundItem) bool {
	select {
	case rt.outQ <- item:
		return true
	case <-rt.linkClosed:
		return false
	default:
		// Sample drop logging at powers of two so a sustained drop
		// storm doesn't flood the log; ops still gets a heartbeat.
		if item.NetworkMsg != nil {
			rt.stats.AddTxDropped(1)
		}
		n := rt.dropped.Add(1)
		if n&(n-1) == 0 {
			rt.logger.Debug("multicast: outQ full, dropping",
				"total_drops", n)
		}
		return false
	}
}

// Close cancels the lifecycle and joins every owned goroutine. Idempotent.
func (rt *Runtime) Close() error {
	if rt.closed.Swap(true) {
		return nil
	}
	rt.cancel()
	close(rt.linkClosed)
	_ = rt.link.Close()
	rt.wg.Wait()
	return nil
}

// Start brings up the multicast lifecycle: the JOIN
// send/receive loops, an outbound writer driving the same
// transport.WriterLoop the unicast Runtime uses, per-peer FRAGMENT
// reassembly, and the eviction loop. The returned Runtime owns
// the goroutines; call Close to tear them down.
func Start(cfg Config) (*Runtime, error) {
	if cfg.Link == nil {
		return nil, errors.New("multicast: nil link")
	}
	if cfg.LeaseMillis == 0 {
		return nil, errors.New("multicast: LeaseMillis must be > 0")
	}
	if cfg.KeepAliveDivisor <= 0 {
		cfg.KeepAliveDivisor = 4
	}
	if cfg.EvictionInterval == 0 {
		cfg.EvictionInterval = time.Duration(cfg.LeaseMillis/4) * time.Millisecond
	}
	if cfg.BatchSize == 0 {
		cfg.BatchSize = uint16(link.MulticastBatchSize)
	}
	if cfg.Resolution == 0 {
		cfg.Resolution = wire.DefaultResolution
	}
	if cfg.InitialSNs == (wire.LaneSNs{}) {
		cfg.InitialSNs = wire.GenerateMulticastInitialSNs(cfg.Resolution)
	}
	if cfg.MaxMsgSz <= 0 {
		cfg.MaxMsgSz = 1 << 30
	}
	if cfg.OutQSize <= 0 {
		cfg.OutQSize = 1024
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	ctx, cancel := context.WithCancel(context.Background())
	seeds := laneSeedsFromSNs(cfg.InitialSNs)
	snMask := cfg.Resolution.Mask(wire.FieldFrameSN)
	// Writes go through txLink so they are counted; reads are counted
	// in runReadLoop, since ReadBatchFrom is not part of link.Link.
	txLink := transport.NewCountingLink(cfg.Link, cfg.Stats)
	batcher := transport.NewBatcherWithLaneSeeds(int(cfg.BatchSize), cfg.QoS, seeds, snMask, txLink.WriteBatch)
	batcher.SetStats(cfg.Stats)
	rt := &Runtime{
		link:       cfg.Link,
		txLink:     txLink,
		stats:      cfg.Stats,
		table:      NewPeerTable(cfg.DispatchFor),
		cancel:     cancel,
		logger:     cfg.Logger,
		outQ:       make(chan transport.OutboundItem, cfg.OutQSize),
		batcher:    batcher,
		selfZID:    cfg.ZID,
		maxMsgSz:   cfg.MaxMsgSz,
		snMask:     snMask,
		linkClosed: make(chan struct{}),
		writerDone: make(chan struct{}),
	}
	joinInterval := time.Duration(cfg.LeaseMillis) * time.Millisecond / time.Duration(cfg.KeepAliveDivisor)

	rt.wg.Go(func() { rt.runJoinSendLoop(ctx, cfg, joinInterval) })
	rt.wg.Go(func() { rt.runReadLoop(ctx, cfg) })
	rt.wg.Go(func() { rt.runEvictionLoop(ctx, cfg) })
	// transport.WriterLoop's drain channel is never closed — multicast is
	// fire-and-forget, no graceful flush semantics. linkClosed acts as
	// the stop signal.
	neverDrain := make(chan struct{})
	rt.wg.Go(func() {
		transport.WriterLoop(rt.outQ, rt.batcher, rt.txLink, rt.linkClosed, neverDrain, rt.writerDone, rt.logger)
	})
	return rt, nil
}

// laneSeedsFromSNs converts the wire.LaneSNs (priority-major, two
// arrays for reliable / best-effort) into the [8][2]uint64 layout the
// transport.Batcher uses ([priority][reliable]).
func laneSeedsFromSNs(sns wire.LaneSNs) [8][2]uint64 {
	var seeds [8][2]uint64
	for p := range 8 {
		seeds[p][0] = sns.BestEffort[p]
		seeds[p][1] = sns.Reliable[p]
	}
	return seeds
}

// runJoinSendLoop emits JOIN every joinInterval. Misses are logged at
// Debug — the next tick re-emits, so a single hiccup doesn't tear the
// session down.
func (rt *Runtime) runJoinSendLoop(ctx context.Context, cfg Config, interval time.Duration) {
	body, err := encodeJoin(cfg)
	if err != nil {
		rt.logger.Warn("multicast: encode initial JOIN failed", "err", err)
		return
	}
	if err := rt.txLink.WriteBatch(body); err != nil {
		rt.logger.Debug("multicast: initial JOIN send failed", "err", err)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			body, err := encodeJoin(cfg)
			if err != nil {
				rt.logger.Warn("multicast: encode JOIN failed", "err", err)
				continue
			}
			if err := rt.txLink.WriteBatch(body); err != nil {
				if errors.Is(err, net.ErrClosed) {
					return
				}
				rt.logger.Debug("multicast: JOIN send failed", "err", err)
			}
		}
	}
}

// runReadLoop reads datagrams off the listen socket and dispatches
// them through handleDatagram: JOINs update the peer table, FRAMEs and
// FRAGMENTs route through the per-peer Reassembler and the
// peer's dispatcher.
func (rt *Runtime) runReadLoop(ctx context.Context, cfg Config) {
	go func() {
		<-ctx.Done()
		_ = rt.link.Close()
	}()
	buf := make([]byte, link.MulticastBatchSize)
	for {
		n, src, err := rt.link.ReadBatchFrom(buf)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			rt.logger.Debug("multicast: read failed", "err", err)
			continue
		}
		rt.stats.AddRxBatch(n)
		rt.handleDatagram(cfg, src, buf[:n])
	}
}

func (rt *Runtime) handleDatagram(cfg Config, src *net.UDPAddr, body []byte) {
	r := codec.NewReader(body)
	for r.Len() > 0 {
		h, err := r.DecodeHeader()
		if err != nil {
			rt.logger.Debug("multicast: header decode failed", "err", err)
			return
		}
		switch h.ID {
		case wire.IDTransportJoin:
			j, err := wire.DecodeJoin(r, h)
			if err != nil {
				rt.logger.Debug("multicast: JOIN decode failed", "err", err)
				return
			}
			// Self-ZID filter: ignore our own JOINs so loopback (or a host with
			// IP_MULTICAST_LOOP=1) does not register us as our own peer.
			if j.ZID.Equal(cfg.ZID) {
				continue
			}
			entry, isNew := rt.table.Insert(j, src)
			if isNew && (entry.LaneSNs != nil) != cfg.QoS {
				// Multicast has no handshake to agree on QoS, and a rust
				// peer either ignores our JOINs or crashes on our FRAMEs
				// when the settings differ; this is the only trace of it.
				rt.logger.Warn("multicast: peer's QoS setting differs from ours; set transport/multicast/qos/enabled the same on every node",
					"peer", entry.ZID, "peer_qos", entry.LaneSNs != nil, "local_qos", cfg.QoS)
			}
			if isNew && cfg.OnPeerJoin != nil {
				cfg.OnPeerJoin(rt, entry)
			}
		case wire.IDTransportKeepAlive:
			if _, err := wire.DecodeKeepAlive(r, h); err != nil {
				rt.logger.Debug("multicast: KEEPALIVE decode failed", "err", err)
				return
			}
		case wire.IDTransportFrame:
			entry := rt.peerForDatagram(src)
			if entry == nil {
				return
			}
			frame, err := wire.DecodeFrame(r, h)
			if err != nil {
				rt.logger.Debug("multicast: FRAME decode failed", "err", err, "peer", entry.ZID)
				return
			}
			prio := transport.LanePriorityFromExts(frame.Extensions)
			// The frame body ends at the first non-network header byte;
			// the rest of the datagram continues with the next transport
			// message (e.g. another FRAME for a different lane).
			if entry.dispatch == nil {
				return
			}
			if err := transport.DispatchFrameMessages(r, prio, entry.dispatch, rt.stats); err != nil {
				rt.logger.Debug("multicast: dispatch failed", "err", err, "peer", entry.ZID)
				return
			}
		case wire.IDTransportFragment:
			entry := rt.peerForDatagram(src)
			if entry == nil {
				return
			}
			frag, err := wire.DecodeFragment(r, h)
			if err != nil {
				rt.logger.Debug("multicast: FRAGMENT decode failed", "err", err, "peer", entry.ZID)
				return
			}
			lane := transport.LaneKey{
				Priority: transport.LanePriorityFromExts(frag.Extensions),
				Reliable: frag.Reliable,
			}
			complete := rt.pushFragment(entry, lane, frag.SeqNum, frag.More, frag.Body)
			if complete != nil && entry.dispatch != nil {
				if err := transport.DispatchReassembled(complete, lane.Priority, entry.dispatch, rt.stats); err != nil {
					rt.logger.Debug("multicast: dispatch failed", "err", err, "peer", entry.ZID)
				}
			}
			// FRAGMENT's body extends to the end of the datagram.
		default:
			// Transport OAM and other transport messages aren't part of
			// the multicast pub/sub data path; without a length we cannot
			// skip them, so drop the rest of the datagram quietly.
			return
		}
	}
}

// peerForDatagram looks up the JOIN-built entry for a datagram's
// source address. Returns nil for unknown sources (the JOIN flood will
// repair the table on the next interval). Loopback safety is upstream:
// the JOIN handler drops our own JOIN before Insert, so bySrcAddr
// never contains our own send-socket port — a self-loop FRAME from a
// multi-NIC / SSM rebound exits here via the nil entry, not via a
// per-FRAME ZID compare.
func (rt *Runtime) peerForDatagram(src *net.UDPAddr) *PeerEntry {
	entry := rt.table.LookupBySrcAddr(src)
	if entry == nil {
		rt.logger.Debug("multicast: data from unknown peer; dropping until JOIN seen",
			"src", src.String())
		return nil
	}
	return entry
}

// pushFragment lazily allocates the per-peer Reassembler under the
// entry's mutex, pushes the fragment, and returns the assembled body
// (or nil when more fragments are pending). SN gaps and oversize
// errors clear the buffer and return nil so the next valid fragment
// chain can start fresh.
func (rt *Runtime) pushFragment(entry *PeerEntry, lane transport.LaneKey, sn uint64, more bool, body []byte) []byte {
	entry.reasmMu.Lock()
	defer entry.reasmMu.Unlock()
	if entry.reasm == nil {
		entry.reasm = transport.NewReassembler(rt.maxMsgSz, rt.snMask)
	}
	complete, err := entry.reasm.Push(lane, sn, more, body)
	if err != nil {
		rt.logger.Debug("multicast: fragment reassembly reset",
			"err", err, "peer", entry.ZID, "lane", lane)
		return nil
	}
	return complete
}

// runEvictionLoop drops peers whose lease has expired.
func (rt *Runtime) runEvictionLoop(ctx context.Context, cfg Config) {
	t := time.NewTicker(cfg.EvictionInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			for _, e := range rt.table.EvictExpired(now) {
				if cfg.OnPeerGone != nil {
					cfg.OnPeerGone(rt, e)
				}
			}
		}
	}
}

// encodeJoin builds a JOIN message body from the multicast config. The
// NextSNRel/NextSNBE fields carry the Data-priority lane: without QoS it
// is the one lane the batcher sends on and the one a receiver without
// QoS reads. With QoS the per-lane initial SNs also go in the QoS-ZBuf
// extension via AttachLaneSNs.
func encodeJoin(cfg Config) ([]byte, error) {
	j := &wire.Join{
		Version:     wire.ProtoVersion,
		ZID:         cfg.ZID,
		WhatAmI:     cfg.WhatAmI,
		HasSizeInfo: true,
		Resolution:  cfg.Resolution,
		BatchSize:   cfg.BatchSize,
		Lease:       cfg.LeaseMillis,
		NextSNRel:   cfg.InitialSNs.Reliable[wire.QoSPriorityData],
		NextSNBE:    cfg.InitialSNs.BestEffort[wire.QoSPriorityData],
	}
	if cfg.QoS {
		if err := j.AttachLaneSNs(cfg.InitialSNs); err != nil {
			return nil, fmt.Errorf("encode JOIN: attach lane SNs: %w", err)
		}
	}
	w := codec.NewWriter(64)
	if err := j.EncodeTo(w); err != nil {
		return nil, fmt.Errorf("encode JOIN: %w", err)
	}
	return w.Bytes(), nil
}
