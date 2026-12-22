package mcast

import (
	"net"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/wire"
)

// TestPeerTableSourceAddressChange: a source address leads to the peer that
// used it last. Neither the former address of a peer that moved nor the
// eviction of that peer may misattribute datagrams.
func TestPeerTableSourceAddressChange(t *testing.T) {
	const leaseMs = 1000
	join := func(id byte) *wire.Join {
		return &wire.Join{ZID: wire.ZenohID{Bytes: []byte{id}}, Lease: leaseMs}
	}
	addr1 := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 1000}
	addr2 := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 2000}

	table := NewPeerTable(nil)
	a, _ := table.Insert(join(0xA), addr1)
	if _, isNew := table.Insert(join(0xA), addr2); isNew {
		t.Fatal("a known peer on a new address was reported as new")
	}
	if got := table.LookupBySrcAddr(addr1); got != nil {
		t.Errorf("former address still leads to peer %x", got.ZID.Bytes)
	}
	if got := table.LookupBySrcAddr(addr2); got != a {
		t.Errorf("new address leads to %v, want peer A", got)
	}

	// B takes over the address of A, which then expires.
	b, _ := table.Insert(join(0xB), addr2)
	a.LastSeenUnixMs.Store(0)
	if dropped := table.EvictExpired(time.Now()); len(dropped) != 1 || dropped[0] != a {
		t.Fatalf("evicted %v, want peer A", dropped)
	}
	if got := table.LookupBySrcAddr(addr2); got != b {
		t.Errorf("after the eviction of A, its last address leads to %v, want peer B", got)
	}
}
