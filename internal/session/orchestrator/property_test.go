package orchestrator

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/wire"
	"go.ymotongpoo.com/pbt"
)

var zidGen = pbt.Map(pbt.BytesN(1, 16), func(b []byte) wire.ZenohID {
	b = bytes.Clone(b)
	b[len(b)-1] |= 1 // a ZID does not end in zeros
	return wire.ZenohID{Bytes: b}
})

// TestPeersKeepTheSameLink: when two peers have dialled each other, both keep
// the same link, in whatever order each of them gets to see the two.
func TestPeersKeepTheSameLink(t *testing.T) {
	pbt.Check(t, func(pt *pbt.T) {
		ids := pbt.SliceOfNDistinct(zidGen, 2, 2, func(z wire.ZenohID) string { return string(z.Bytes) }).Draw(pt, "zids")
		// Each step installs one end: link 0 is dialled by peer 0, link 1 by
		// peer 1.
		type step struct{ peer, link int }
		steps := pbt.Permutation([]step{{0, 0}, {0, 1}, {1, 0}, {1, 1}}).Draw(pt, "steps")

		peers := [2]*Orchestrator{newBarePeer(ids[0]), newBarePeer(ids[1])}
		defer closeBare(peers[0])
		defer closeBare(peers[1])
		var ends [2][2]linkEnd // by peer, link
		for l := range 2 {
			ends[l][l], ends[1-l][l] = handshaken(t, peers[l].handshakeConfig(), peers[1-l].handshakeConfig())
		}
		for _, s := range steps {
			end, dialled := ends[s.peer][s.link], s.peer == s.link
			if _, err := peers[s.peer].startRuntimeForPeer(end.lnk, end.result, dialled); err != nil {
				pt.Fatal(err)
			}
		}

		kept := 0
		if bytes.Compare(ids[1].Bytes, ids[0].Bytes) < 0 {
			kept = 1
		}
		for p, o := range peers {
			rt := o.inner.RuntimeFor(ids[1-p].Bytes)
			if rt == nil || rt.Result != ends[p][kept].result {
				pt.Fatalf("peer %d did not keep link %d", p, kept)
			}
			if isClosed(rt.LinkClosed) {
				pt.Errorf("the link that peer %d kept is closed", p)
			}
		}
	})
}

// TestNothingIsLostBetweenTwoLinks: while two peers that have dialled each other
// settle on one of the links, everything that either of them sends arrives
// once.
func TestNothingIsLostBetweenTwoLinks(t *testing.T) {
	const perStep = 3
	pbt.Check(t, func(pt *pbt.T) {
		type step struct{ peer, link int }
		steps := pbt.Permutation([]step{{0, 0}, {0, 1}, {1, 0}, {1, 1}}).Draw(pt, "steps")

		peers := [2]*Orchestrator{newBarePeer(zid(1)), newBarePeer(zid(2))}
		defer closeBare(peers[0])
		defer closeBare(peers[1])
		var got [2]chan string
		for p, o := range peers {
			got[p] = make(chan string, 100)
			o.inner.RegisterSubscriber(1, mustKE(t, "**"), func(s session.PushSample) { got[p] <- s.KeyExpr }, session.LocalityAny)
		}
		var ends [2][2]linkEnd // by peer, link; peer l has dialled link l
		for l := range 2 {
			ends[l][l], ends[1-l][l] = handshaken(t, peers[l].handshakeConfig(), peers[1-l].handshakeConfig())
		}

		var sent [2][]string // by receiver
		for i, s := range steps {
			end, dialled := ends[s.peer][s.link], s.peer == s.link
			if _, err := peers[s.peer].startRuntimeForPeer(end.lnk, end.result, dialled); err != nil {
				pt.Fatal(err)
			}
			for p, o := range peers {
				if len(o.inner.SnapshotRuntimes()) == 0 {
					continue
				}
				for n := range perStep {
					key := fmt.Sprintf("from%d/%d/%d", p, i, n)
					push := &wire.Push{KeyExpr: wire.WireExpr{Suffix: key}, Body: &wire.PutBody{}}
					if err := o.inner.Broadcast(t.Context(), push, nil, nil, session.SendQoS{}); err != nil {
						pt.Fatal(err)
					}
					sent[1-p] = append(sent[1-p], key)
				}
			}
		}
		for p := range peers {
			var arrived []string
			for len(arrived) < len(sent[p]) {
				select {
				case key := <-got[p]:
					arrived = append(arrived, key)
				case <-time.After(waitFor):
					pt.Fatalf("peer %d got %d of %d: %v", p, len(arrived), len(sent[p]), arrived)
				}
			}
			slices.Sort(arrived)
			slices.Sort(sent[p])
			if !slices.Equal(arrived, sent[p]) {
				pt.Fatalf("peer %d got %v, want %v", p, arrived, sent[p])
			}
		}
	})
}

// TestRuntimeRegistryFollowsLinks: links to a few peers are installed and lost
// in random order. At any time the registry has the one link to each peer that
// the tiebreak rule says, and each link that lost to another one is closed.
func TestRuntimeRegistryFollowsLinks(t *testing.T) {
	const install, lose, loseAndWait = 0, 1, 2
	type step struct {
		op, peer int
		dialled  bool
	}
	self := zid(5)
	others := []wire.ZenohID{zid(3), zid(7)} // below and above our own
	steps := pbt.SliceOfN(pbt.Custom("step", func(t *pbt.T) step {
		return step{
			op:      pbt.Frequency(pbt.W(4, pbt.Just(install)), pbt.W(1, pbt.Just(lose)), pbt.W(1, pbt.Just(loseAndWait))).Draw(t, "op"),
			peer:    pbt.IntRange(0, len(others)-1).Draw(t, "peer"),
			dialled: pbt.Bool().Draw(t, "dialled"),
		}
	}), 1, 12)

	pbt.Check(t, func(pt *pbt.T) {
		o := newBarePeer(self)
		defer closeBare(o)
		type current struct {
			rt     *session.Runtime
			remote linkEnd
		}
		live := map[int]current{}
		var replaced, refused bool
		for i, s := range steps.Draw(pt, "steps") {
			peer := others[s.peer]
			cur, linked := live[s.peer]
			if s.op != install {
				if !linked {
					continue
				}
				_ = cur.remote.lnk.Close()
				if !closesSoon(cur.rt.LinkClosed) {
					pt.Fatalf("step %d: the loss of the link went unnoticed", i)
				}
				delete(live, s.peer)
				if s.op == loseAndWait && !eventually(func() bool { return o.inner.RuntimeFor(peer.Bytes) == nil }) {
					pt.Fatalf("step %d: the lost link is still registered", i)
				}
				continue
			}

			ours, theirs := o.handshakeConfig(), peerHandshake(peer)
			var local, remote linkEnd
			if s.dialled {
				local, remote = handshaken(t, ours, theirs)
			} else {
				remote, local = handshaken(t, theirs, ours)
			}
			rt, err := o.startRuntimeForPeer(local.lnk, local.result, s.dialled)
			if err != nil {
				pt.Fatal(err)
			}
			// We are below peer 1 and above peer 0, and the link that the
			// lower of two ZIDs has dialled wins.
			wins := s.dialled == (s.peer == 1)
			if linked && !wins {
				refused = true
				if rt != cur.rt {
					pt.Fatalf("step %d: a link that loses the tiebreak was taken", i)
				}
				if !closesSoon(drain(remote)) {
					pt.Fatalf("step %d: the refused link is still open", i)
				}
			} else {
				if rt.Result != local.result {
					pt.Fatalf("step %d: the new link was not taken", i)
				}
				if linked {
					replaced = true
					if !closesSoon(cur.rt.Done()) || o.successorOf(cur.rt) != rt {
						pt.Fatalf("step %d: the old link was not closed in favour of the new one", i)
					}
				}
				// Something has to read what the runtime sends.
				drain(remote)
				live[s.peer] = current{rt, remote}
			}
			for p, c := range live {
				if o.inner.RuntimeFor(others[p].Bytes) != c.rt || isClosed(c.rt.LinkClosed) {
					pt.Fatalf("step %d: the link to peer %d is gone", i, p)
				}
			}
		}
		pt.Cover(replaced, 10, "a link replaced another one")
		pt.Cover(refused, 10, "a link was refused")
	}, pbt.CheckCoverage())
}

// drain reads from end in the background, and closes it once the other side
// says that it is done with the link. The channel is closed when the link is.
func drain(end linkEnd) <-chan struct{} {
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		buf := make([]byte, 1<<16)
		for {
			n, err := end.lnk.ReadBatch(buf)
			if err != nil {
				return
			}
			if h, err := codec.NewReader(buf[:n]).DecodeHeader(); err == nil && h.ID == wire.IDTransportClose {
				_ = end.lnk.Close()
			}
		}
	}()
	return closed
}

// neighbour is the node at the other end of a gossip link: what it has sent,
// and what it knows from the messages it got.
type neighbour struct {
	l        *gossipLink
	zid      byte
	router   bool
	sn       uint64
	locators []string // the latest it sent; nil before

	names map[uint64]string // ZID by number
	links []string          // our links, as a router knows them
	ourSN uint64
	told  map[string][]string // locators by ZID, as a peer knows them
	moved bool                // it was told that a node has new locators
}

// take updates n with a message from us.
func (n *neighbour) take(states []wire.LinkState) error {
	for _, s := range states {
		key := string(s.ZID.Bytes)
		if old, known := n.names[s.PSID]; known && old != key {
			return fmt.Errorf("number %d stood for %x and now for %x", s.PSID, old, key)
		}
		n.names[s.PSID] = key
		if key == string([]byte{n.zid}) && !n.router {
			return fmt.Errorf("node %d is told about itself", n.zid)
		}
		if s.Locators != nil {
			n.moved = n.moved || n.told[key] != nil && !slices.Equal(n.told[key], s.Locators)
			n.told[key] = s.Locators
		}
		if s.PSID != 0 || !n.router {
			continue
		}
		if s.SN <= n.ourSN {
			return fmt.Errorf("our state has SN %d after %d, so it is ignored", s.SN, n.ourSN)
		}
		n.ourSN, n.links = s.SN, nil
		for _, psid := range s.Links {
			name, known := n.names[psid]
			if !known {
				return fmt.Errorf("a link to number %d, which stands for nothing", psid)
			}
			n.links = append(n.links, name)
		}
		slices.Sort(n.links)
	}
	return nil
}

// TestGossipKeepsNeighboursUpToDate: links come and go and neighbours announce
// new locators, in random order. Whenever a neighbour has taken our news, it
// knows our current state, however much it has missed; and it gets nothing
// twice.
func TestGossipKeepsNeighboursUpToDate(t *testing.T) {
	const toggle, announce, stale, tell = 0, 1, 2, 3
	const nodes = 4 // the last two are routers
	type step struct{ op, node, locator int }
	steps := pbt.SliceOfN(pbt.Custom("step", func(t *pbt.T) step {
		return step{
			op:      pbt.Frequency(pbt.W(2, pbt.Just(toggle)), pbt.W(3, pbt.Just(announce)), pbt.W(1, pbt.Just(stale)), pbt.W(4, pbt.Just(tell))).Draw(t, "op"),
			node:    pbt.IntRange(0, nodes-1).Draw(t, "node"),
			locator: pbt.IntRange(0, 2).Draw(t, "locator"),
		}
	}), 10, 60)
	own := []string{"tcp/own:1"}

	pbt.Check(t, func(pt *pbt.T) {
		g := newGossip(newBarePeer(zid(100)))
		defer closeBare(g.o)
		up := map[int]*neighbour{}
		send := func(n *neighbour, sn uint64, locators []string) {
			receive(t, g, n.l, wire.LinkState{SN: sn, ZID: zid(n.zid), WhatAmI: n.l.whatAmI, HasWhatAmI: true, Locators: locators})
		}
		var relinked, moved bool
		gone := map[int]bool{}
		// Two peers from the start, as most of the news is between them.
		all := append([]step{{op: toggle, node: 0}, {op: toggle, node: 1}}, steps.Draw(pt, "steps")...)
		for i, s := range all {
			n := up[s.node]
			if s.op == toggle {
				if n != nil {
					g.linkDown(n.l.rt)
					delete(up, s.node)
					gone[s.node] = true
					continue
				}
				relinked = relinked || gone[s.node]
				n = &neighbour{zid: byte(s.node + 1), router: s.node >= nodes/2,
					names: map[uint64]string{}, told: map[string][]string{}}
				role := wire.WhatAmIPeer
				if n.router {
					role = wire.WhatAmIRouter
				}
				g.mu.Lock()
				n.l = addLink(g, n.zid, role)
				g.mu.Unlock()
				up[s.node] = n
				continue
			}
			if n == nil {
				continue
			}
			locators := []string{fmt.Sprintf("tcp/node%d:%d", n.zid, s.locator+1)}
			switch s.op {
			case announce:
				n.sn++
				n.locators = locators
				send(n, n.sn, locators)
			case stale:
				if n.locators != nil {
					send(n, n.sn-uint64(s.locator%2), locators) // the latest SN is no news either
				}
			case tell:
				if err := n.take(overTheWire(t, g.newsWith(n.l, own))); err != nil {
					pt.Fatalf("step %d: %v", i, err)
				}
				moved = moved || n.moved
				if again := g.newsWith(n.l, own); len(again) != 0 {
					pt.Fatalf("step %d: node %d is told again: %+v", i, n.zid, again)
				}
				if err := n.check(up, own); err != nil {
					pt.Fatalf("step %d: %v", i, err)
				}
			}
		}
		pt.Cover(relinked, 10, "a neighbour came back")
		pt.Cover(moved, 5, "a peer learned new locators of a node it knew")
	}, pbt.CheckCoverage())
}

// check compares what n knows with the links that are up.
func (n *neighbour) check(up map[int]*neighbour, own []string) error {
	if n.router {
		var want []string
		for _, m := range up {
			want = append(want, string([]byte{m.zid}))
		}
		slices.Sort(want)
		if !slices.Equal(n.links, want) {
			return fmt.Errorf("router %d takes us to be linked to %q, want %q", n.zid, n.links, want)
		}
		return nil
	}
	want := map[string][]string{string([]byte{100}): own}
	for _, m := range up {
		if m != n && m.locators != nil {
			want[string([]byte{m.zid})] = m.locators
		}
	}
	got := maps.Clone(n.told)
	for key := range got {
		// Nobody tells a peer that a node has left.
		if _, linked := want[key]; !linked {
			delete(got, key)
		}
	}
	if !maps.EqualFunc(got, want, slices.Equal) {
		return fmt.Errorf("peer %d knows %q, want %q", n.zid, got, want)
	}
	return nil
}

// overTheWire returns states as the other end of a link decodes them.
func overTheWire(t *testing.T, states []wire.LinkState) []wire.LinkState {
	t.Helper()
	body, err := wire.EncodeLinkStates(states)
	if err != nil {
		t.Fatal(err)
	}
	out, err := wire.DecodeLinkStates(body)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
