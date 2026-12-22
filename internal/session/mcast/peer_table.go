package mcast

import (
	"bytes"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// PeerEntry records what we know about one peer discovered on
// the multicast group. Populated/refreshed by JOIN reception, evicted by
// lease expiry.
type PeerEntry struct {
	ZID        wire.ZenohID
	WhatAmI    wire.WhatAmI
	LeaseMs    uint64
	BatchSize  uint16
	Resolution wire.Resolution
	LaneSNs    *wire.LaneSNs // nil when JOIN omits the QoS lane SN ext
	NextSNRel  uint64
	NextSNBE   uint64
	SrcAddr    *net.UDPAddr
	// LastSeenUnixMs is the JOIN reception wallclock; eviction uses it
	// against LeaseMs.
	LastSeenUnixMs atomic.Int64

	// reasm reassembles per-peer FRAGMENT chains. Lazy — multicast
	// peers that only ever send FRAMEs (small payloads) never allocate
	// one. Per-peer because each peer has its own per-lane SN sequence
	// space; sharing one reassembler across peers would gap-detect
	// across unrelated streams.
	reasmMu sync.Mutex
	reasm   *transport.Reassembler

	// dispatch receives this peer's network messages; nil drops them. It
	// is created with the entry (see Config.DispatchFor), so whatever it
	// remembers about the peer goes away when the lease expires.
	dispatch transport.InboundDispatch

	// Evicted is set when the entry leaves the table, before OnPeerGone
	// runs. OnPeerJoin runs on another goroutine and may come later.
	Evicted atomic.Bool
}

// PeerTable is the multicast peer registry. Keyed primarily by
// ZID; bySrcAddr is the fast path FRAME reception uses to map a
// datagram source back to its ZID without walking byZID.
type PeerTable struct {
	mu        sync.RWMutex
	byZID     map[string]*PeerEntry
	bySrcAddr map[string]*PeerEntry

	dispatchFor func(peer wire.ZenohID) transport.InboundDispatch
}

// NewPeerTable returns an empty PeerTable. dispatchFor, unless nil, makes
// the dispatcher of each new entry; see Config.DispatchFor.
func NewPeerTable(dispatchFor func(peer wire.ZenohID) transport.InboundDispatch) *PeerTable {
	return &PeerTable{
		byZID:       make(map[string]*PeerEntry),
		bySrcAddr:   make(map[string]*PeerEntry),
		dispatchFor: dispatchFor,
	}
}

// Insert refreshes an existing entry or creates a new one. Returns the
// entry plus a flag that is true when the JOIN introduced a peer not
// previously in the table.
//
// j.ZID.Bytes aliases the reader buffer; the next ReadBatchFrom will
// overwrite that backing storage. We clone the ZID bytes when building
// a fresh entry so the registry — and every consumer that copies
// entry.ZID by value (Snapshot, dispatchers, MulticastPeers API) —
// keeps a stable view that does not mutate as new datagrams arrive.
func (t *PeerTable) Insert(j *wire.Join, src *net.UDPAddr) (*PeerEntry, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	key := string(j.ZID.Bytes)
	now := time.Now().UnixMilli()
	if entry, ok := t.byZID[key]; ok {
		entry.LastSeenUnixMs.Store(now)
		t.forgetSrcAddr(entry)
		entry.SrcAddr = src
		t.bySrcAddr[src.String()] = entry
		return entry, false
	}
	leaseMs := j.Lease
	if j.LeaseSeconds {
		leaseMs *= 1000
	}
	entry := &PeerEntry{
		ZID:        wire.ZenohID{Bytes: bytes.Clone(j.ZID.Bytes)},
		WhatAmI:    j.WhatAmI,
		LeaseMs:    leaseMs,
		BatchSize:  j.BatchSize,
		Resolution: j.Resolution,
		NextSNRel:  j.NextSNRel,
		NextSNBE:   j.NextSNBE,
		SrcAddr:    src,
	}
	if t.dispatchFor != nil {
		entry.dispatch = t.dispatchFor(entry.ZID)
	}
	if sns, present, err := j.DecodeLaneSNs(); err == nil && present {
		entry.LaneSNs = sns
	}
	entry.LastSeenUnixMs.Store(now)
	t.byZID[key] = entry
	t.bySrcAddr[src.String()] = entry
	return entry, true
}

// forgetSrcAddr unmaps the source address of e, unless another peer has
// taken it over. Must be called with t.mu held.
func (t *PeerTable) forgetSrcAddr(e *PeerEntry) {
	if addr := e.SrcAddr.String(); t.bySrcAddr[addr] == e {
		delete(t.bySrcAddr, addr)
	}
}

// LookupByZID returns the entry for the given ZenohID or nil.
func (t *PeerTable) LookupByZID(zid wire.ZenohID) *PeerEntry {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.byZID[string(zid.Bytes)]
}

// LookupBySrcAddr returns the entry whose last-seen src matches addr,
// or nil. The reverse map is updated on every Insert.
func (t *PeerTable) LookupBySrcAddr(addr *net.UDPAddr) *PeerEntry {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.bySrcAddr[addr.String()]
}

// Snapshot returns a copy of every live entry.
func (t *PeerTable) Snapshot() []*PeerEntry {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]*PeerEntry, 0, len(t.byZID))
	for _, e := range t.byZID {
		out = append(out, e)
	}
	return out
}

// EvictExpired removes every entry whose LastSeenUnixMs + LeaseMs has
// elapsed. Returns the evicted entries so callers can fire any
// downstream "peer gone" hooks.
func (t *PeerTable) EvictExpired(now time.Time) []*PeerEntry {
	cut := now.UnixMilli()
	var dropped []*PeerEntry
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, e := range t.byZID {
		if e.LastSeenUnixMs.Load()+int64(e.LeaseMs) < cut {
			delete(t.byZID, k)
			t.forgetSrcAddr(e)
			e.Evicted.Store(true)
			dropped = append(dropped, e)
		}
	}
	return dropped
}
