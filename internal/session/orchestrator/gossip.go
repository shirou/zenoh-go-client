package orchestrator

import (
	"bytes"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/scout"
	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

const (
	// gossipRetryWindow is how long a node known from gossip is dialled
	// again and again. Nobody announces that a node is gone for good.
	gossipRetryWindow = 2 * time.Minute
	// gossipDialDelay is the head start of the side whose link would win if
	// both dialled at once. Two peers regularly would, as the neighbour they
	// share tells them of each other at the same moment.
	gossipDialDelay = 200 * time.Millisecond
	// maxHeard bounds what a neighbour that makes up nodes can have us
	// remember: the nodes to dial, and the numbers of each neighbour.
	maxHeard = 4096
	// maxRedialPeriod bounds the time between two looks at the nodes to dial,
	// so that none is forgotten before its turn.
	maxRedialPeriod = 4 * time.Second
)

// gossip exchanges LinkStates with the routers and peers this peer is linked
// to. As in zenoh-rust without multihop, a node tells its neighbours about
// itself and about its other neighbours, but passes on nothing it has only
// heard of. So two peers with a neighbour in common learn each other's
// locators.
//
// A router also gets the list of this peer's links: zenohd before 1.10
// forwards data from one peer to another only if it knows the links of the
// first and the second is not among them.
type gossip struct {
	o *Orchestrator

	mu       sync.Mutex
	sn       uint64 // of our own state; changes with our links
	lastPSID uint64 // 0 is ourselves; no number is used twice
	links    map[*session.Runtime]*gossipLink
	// heard holds the nodes others told of that we dial, or would dial
	// again if the link to them were lost.
	heard map[string]heardNode
}

type heardNode struct {
	hello scout.Hello
	until time.Time // forgotten then if there is no link to it
	next  time.Time // not dialled again before
}

// gossipLink is a link to one neighbour and what it said about itself. The
// first LinkState can arrive before the link is up here. While a link takes the
// place of another to the same node, both have an entry.
type gossipLink struct {
	rt      *session.Runtime
	zid     wire.ZenohID
	whatAmI wire.WhatAmI
	up      bool
	psid    uint64 // our number for the neighbour

	sn       uint64
	locators []string // nil until it told them
	version  uint64   // changes with locators

	zids map[uint64]wire.ZenohID // by the neighbour's PSIDs
	sent map[uint64]uint64       // our PSID → version it was last told
	wake chan struct{}
}

// newGossip starts the gossip of o. It ends when the user closes the session.
func newGossip(o *Orchestrator) *gossip {
	g := &gossip{o: o, links: map[*session.Runtime]*gossipLink{}, heard: map[string]heardNode{}}
	o.peerWG.Go(g.redialLoop)
	return g
}

// link returns the entry of rt, made on first use. Must be called with mu held.
func (g *gossip) link(rt *session.Runtime) *gossipLink {
	if l := g.links[rt]; l != nil {
		return l
	}
	g.lastPSID++
	l := &gossipLink{
		rt:      rt,
		zid:     wire.ZenohID{Bytes: bytes.Clone(rt.PeerZIDBytes())},
		whatAmI: rt.Result.PeerWhatAmI,
		psid:    g.lastPSID,
		zids:    map[uint64]wire.ZenohID{},
		sent:    map[uint64]uint64{},
		wake:    make(chan struct{}, 1),
	}
	g.links[rt] = l
	return l
}

// linkUp starts telling the node at the other end of rt.
func (g *gossip) linkUp(rt *session.Runtime) {
	if rt.Result.PeerWhatAmI == wire.WhatAmIClient {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	l := g.link(rt)
	l.up = true
	g.sn++
	g.wakeAll()
	g.o.peerWG.Go(func() { g.runSender(l) })
}

// linkDown forgets the link of rt, which is done.
func (g *gossip) linkDown(rt *session.Runtime) {
	g.mu.Lock()
	defer g.mu.Unlock()
	down := g.links[rt]
	if down == nil {
		return
	}
	delete(g.links, rt)
	for _, l := range g.links {
		delete(l.sent, down.psid)
	}
	g.sn++
	g.wakeAll()
	key := string(rt.PeerZIDBytes())
	if n, ok := g.heard[key]; ok {
		n.next = time.Time{}
		g.heard[key] = n
		g.dial(n.hello)
	}
}

// wakeAll makes every sender look for news. Must be called with mu held.
func (g *gossip) wakeAll() {
	for _, l := range g.links {
		select {
		case l.wake <- struct{}{}:
		default:
		}
	}
}

// runSender sends l what it has not been told yet, until the link closes. A
// neighbour that takes its time holds up nobody else, and gets only the latest
// state in the end.
func (g *gossip) runSender(l *gossipLink) {
	for {
		select {
		case <-l.wake:
		case <-l.rt.LinkClosed:
			return
		}
		states := g.news(l)
		if len(states) == 0 {
			continue
		}
		if err := g.o.inner.SendLinkStates(l.rt, states); err != nil {
			g.o.inner.Logger().Debug("gossip: send failed", "peer", l.zid, "err", err)
		}
	}
}

// news returns the states l has not been told yet, and marks them as told.
func (g *gossip) news(l *gossipLink) []wire.LinkState {
	// Outside the lock, as it asks the OS.
	return g.newsWith(l, g.o.gossipLocators(l.rt))
}

// newsWith is news with our own locators given.
func (g *gossip) newsWith(l *gossipLink, locators []string) []wire.LinkState {
	g.mu.Lock()
	defer g.mu.Unlock()
	own := wire.LinkState{
		SN: g.sn, ZID: g.o.cfg.ZID, WhatAmI: g.o.cfg.WhatAmI, HasWhatAmI: true, Locators: locators,
	}
	var states []wire.LinkState
	if l.whatAmI != wire.WhatAmIRouter {
		if _, told := l.sent[0]; !told {
			states = append(states, own)
			l.sent[0] = g.sn
		}
		for _, n := range g.links {
			if n.zid.Equal(l.zid) || !n.up || n.locators == nil || l.sent[n.psid] == n.version {
				continue
			}
			states = append(states, wire.LinkState{
				PSID: n.psid, SN: n.sn, ZID: n.zid, WhatAmI: n.whatAmI, HasWhatAmI: true, Locators: n.locators,
			})
			l.sent[n.psid] = n.version
		}
		return states
	}
	if l.sent[0] == g.sn {
		return nil
	}
	l.sent[0] = g.sn
	for _, n := range g.links {
		if !n.up {
			continue
		}
		own.Links = append(own.Links, n.psid)
		if _, told := l.sent[n.psid]; !told {
			// This only tells which node the number stands for. With SN 0
			// it cannot pass for news about the node, whose links we do not
			// know: the router would take it to have none.
			states = append(states, wire.LinkState{PSID: n.psid, ZID: n.zid, WhatAmI: n.whatAmI, HasWhatAmI: true})
			l.sent[n.psid] = 1
		}
	}
	return append(states, own)
}

// receive handles the LinkStates that came in on rt. It runs on the link's
// reader and does not block.
func (g *gossip) receive(rt *session.Runtime, body []byte) {
	if rt.Result.PeerWhatAmI == wire.WhatAmIClient {
		return
	}
	states, err := wire.DecodeLinkStates(body)
	if err != nil {
		g.o.inner.Logger().Debug("gossip: malformed message ignored", "err", err)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	l := g.link(rt)
	for _, s := range states {
		zid, ok := s.ZID, s.ZID.IsValid()
		if ok {
			if _, known := l.zids[s.PSID]; !known && len(l.zids) >= maxHeard {
				// Most are of nodes long gone; nobody tells which.
				for psid := range l.zids {
					delete(l.zids, psid)
					break
				}
			}
			zid = wire.ZenohID{Bytes: bytes.Clone(zid.Bytes)}
			l.zids[s.PSID] = zid
		} else if zid, ok = l.zids[s.PSID]; !ok {
			g.o.inner.Logger().Debug("gossip: unknown node number", "peer", l.zid, "psid", s.PSID)
			continue
		}
		switch {
		case zid.Equal(g.o.cfg.ZID) || s.Locators == nil:
		case zid.Equal(l.zid):
			if l.locators != nil && s.SN <= l.sn {
				continue
			}
			l.sn = s.SN
			if l.locators == nil || !slices.Equal(l.locators, s.Locators) {
				l.locators = s.Locators
				l.version++
				g.wakeAll()
			}
		default:
			// zenoh-rust takes a node without a role for a router as well.
			whatAmI := wire.WhatAmIRouter
			if s.HasWhatAmI {
				whatAmI = s.WhatAmI
			}
			if (1<<whatAmI)&g.o.cfg.GossipAutoconnectMask == 0 {
				continue
			}
			g.dial(scout.Hello{WhatAmI: whatAmI, ZID: zid, Locators: s.Locators})
		}
	}
}

// dial remembers h, and connects to it in the background unless there is a
// link to it. Must be called with mu held.
func (g *gossip) dial(h scout.Hello) {
	key := string(h.ZID.Bytes)
	if _, known := g.heard[key]; !known && len(g.heard) >= maxHeard {
		g.o.inner.Logger().Debug("gossip: too many nodes, one ignored", "peer", h.ZID, "limit", maxHeard)
		return
	}
	if h.Locators = g.o.dialableLocators(h.Locators); len(h.Locators) == 0 {
		delete(g.heard, key) // it no longer listens where it did
		return
	}
	n := g.heard[key]
	n.hello, n.until = h, time.Now().Add(gossipRetryWindow)
	g.heard[key] = n
	g.tryDial(key, time.Now())
}

// tryDial makes one attempt to connect to a node in heard in the background,
// unless there is a link to it or the last attempt was a moment ago. If it
// cannot start now, or fails, redialLoop comes back to it. Must be called with
// mu held.
func (g *gossip) tryDial(key string, now time.Time) {
	n := g.heard[key]
	zid := n.hello.ZID.Bytes
	if now.Before(n.next) || g.o.inner.RuntimeFor(zid) != nil {
		return
	}
	if g.o.startDiscoveredDial(key, func() {
		if isCanonicalLink(g.o.cfg.ZID.Bytes, zid, true) || g.o.sleep(gossipDialDelay) {
			g.o.dialDiscoveredUntil(n.hello, n.until)
		}
	}) {
		n.next = now.Add(g.o.dialWindow())
		g.heard[key] = n
	}
}

// redialLoop keeps trying the nodes in heard that there is no link to, and
// forgets those it could not reach for gossipRetryWindow. It runs until the
// user closes the session.
func (g *gossip) redialLoop() {
	period := min(max(g.o.dialWindow(), gossipDialDelay), maxRedialPeriod)
	for g.o.sleep(period) {
		g.redial(time.Now())
	}
}

func (g *gossip) redial(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for key, n := range g.heard {
		switch {
		case g.o.inner.RuntimeFor([]byte(key)) != nil:
		case now.After(n.until):
			delete(g.heard, key)
		default:
			g.tryDial(key, now)
		}
	}
}

// gossipLocators returns our locators for the node at the other end of rt,
// which passes them on to nodes elsewhere.
func (o *Orchestrator) gossipLocators(rt *session.Runtime) []string {
	loc := rt.LinkRemoteLocator()
	src := net.IPv4(127, 0, 0, 1)
	if loc.Scheme != locator.SchemeUnix {
		host, _, _ := net.SplitHostPort(loc.Address)
		if host != "localhost" {
			src = net.ParseIP(host) // nil for another host name
		}
	}
	return withoutLoopback(o.locatorsFor(src))
}

// withoutLoopback drops the loopback addresses from locators, unless there is
// nothing else. It never returns nil.
func withoutLoopback(locators []string) []string {
	isLoopback := func(s string) bool {
		l, err := locator.Parse(s)
		if err != nil {
			return false
		}
		ap, err := netip.ParseAddrPort(l.Address)
		return err == nil && ap.Addr().IsLoopback()
	}
	if out := slices.DeleteFunc(slices.Clone(locators), isLoopback); len(out) > 0 {
		return out
	}
	return append([]string{}, locators...)
}

// sleep waits for d. It returns false if the user closes the session first.
func (o *Orchestrator) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-o.userCloseCtx().Done():
		return false
	}
}
