package session

import (
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/limits"
	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/session/handshake"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// RunConfig bundles everything Session.Run needs to start the per-runtime
// goroutines once a link is up and a handshake has completed.
type RunConfig struct {
	Link      link.Link
	Result    *handshake.Result
	OutQSize  int // buffered size of the outbound item queue
	KeepAlive int // peer lease divisor (defaults to 4)
	// Dispatch returns where the link's incoming network messages go; nil
	// drops them.
	Dispatch func(*Runtime) transport.InboundDispatch
	// ReadAfter, if set, holds the reader back until it is closed.
	ReadAfter <-chan struct{}
}

// Runtime is a per-link bundle: reader, writer, keepalive, watchdog, and
// the outbound queue that carries their traffic. It lives from Run() until
// Shutdown() drains everything; a single Session can create multiple
// Runtimes over its lifetime when the link is re-established after a drop.
type Runtime struct {
	OutQ       chan<- transport.OutboundItem
	Result     *handshake.Result
	LinkClosed <-chan struct{} // closed when the reader goroutine exits
	LastRecvMs *atomic.Int64

	// Successor is the Runtime that replaced this one on a newer link to
	// the same peer; nil if the link was lost. It belongs to the
	// orchestrator, which guards it with its own lock.
	Successor *Runtime

	// Private runtime state: stop/done are closed by the runtime
	// orchestrator; link is held so Shutdown can poke the reader into exit
	// via link.Close().
	stop chan struct{}
	// drain, when closed by GracefulShutdown or Retire, signals the writer
	// to flush remaining outQ items and then exit. writerDone is closed by
	// the writer on exit so that they can wait for the flush before tearing
	// the link down.
	drain      chan struct{}
	writerDone chan struct{}
	drainOnce  sync.Once
	stopOnce   sync.Once
	// retired is closed when Retire begins; nothing is queued after that.
	// Senders hold sendMu for reading, so that Retire can wait for them.
	retired    chan struct{}
	retireOnce sync.Once
	sendMu     sync.RWMutex
	// peerDone is closed once the peer has sent its last message here.
	peerDone     chan struct{}
	peerDoneOnce sync.Once
	done         chan struct{}
	link         link.Link
	logger       *slog.Logger
	// sayGoodbye tells the peer that the link closes, once everything else
	// has been sent; nil if the link does that by itself.
	sayGoodbye func()

	// aliases holds the LocalAliases whose D_KEYEXPR this link has been
	// sent. Only these may name their key by id here; a fresh link starts
	// empty and gets the full key until replay declares them.
	aliasesMu sync.RWMutex
	aliases   map[*LocalAlias]struct{}
	// aliasSendMu serializes this link's D_KEYEXPR and U_KEYEXPR sends,
	// each with the liveness check that decides it.
	aliasSendMu sync.Mutex
}

// LockAliasSends and UnlockAliasSends bracket one D_KEYEXPR or U_KEYEXPR
// decision and send on this link.
func (rt *Runtime) LockAliasSends()   { rt.aliasSendMu.Lock() }
func (rt *Runtime) UnlockAliasSends() { rt.aliasSendMu.Unlock() }

// MarkAliasDeclared records that a's D_KEYEXPR is queued ahead of
// anything queued after this call.
func (rt *Runtime) MarkAliasDeclared(a *LocalAlias) {
	rt.aliasesMu.Lock()
	if rt.aliases == nil {
		rt.aliases = map[*LocalAlias]struct{}{}
	}
	rt.aliases[a] = struct{}{}
	rt.aliasesMu.Unlock()
}

// HasAlias reports whether messages on this link may use a.
func (rt *Runtime) HasAlias(a *LocalAlias) bool {
	rt.aliasesMu.RLock()
	_, ok := rt.aliases[a]
	rt.aliasesMu.RUnlock()
	return ok
}

// ForgetAlias removes a and reports whether this link had it, so the
// caller knows to send U_KEYEXPR.
func (rt *Runtime) ForgetAlias(a *LocalAlias) bool {
	rt.aliasesMu.Lock()
	_, ok := rt.aliases[a]
	delete(rt.aliases, a)
	rt.aliasesMu.Unlock()
	return ok
}

// LinkLocalAddress returns the local endpoint string of the underlying link,
// for surfacing through the public LinkInfo API. Empty when the transport
// has no meaningful local address.
func (rt *Runtime) LinkLocalAddress() string { return rt.link.LocalAddress() }

// LinkRemoteLocator returns the locator the link is connected to.
func (rt *Runtime) LinkRemoteLocator() locator.Locator { return rt.link.RemoteLocator() }

// PeerZIDBytes returns the remote peer's ZenohID bytes, for use as a key
// in the Session.runtimes registry.
func (rt *Runtime) PeerZIDBytes() []byte {
	if rt.Result == nil {
		return nil
	}
	return rt.Result.PeerZID.Bytes
}

// Shutdown initiates orderly teardown of this runtime. Idempotent and safe
// to call concurrently. Returns immediately; wait on Done() for completion.
//
// This is the fast-stop path: the link is closed before the writer can
// flush, so any items still sitting in outQ are abandoned. Use
// GracefulShutdown when pending writes must reach the wire (e.g. a
// fire-and-forget Put followed by Session.Close).
func (rt *Runtime) Shutdown() { rt.shutdown(true) }

// shutdown is Shutdown. tellPeer is false if the peer closed the link itself:
// a listener that is done with us would take a CLOSE for a new link.
func (rt *Runtime) shutdown(tellPeer bool) {
	rt.stopOnce.Do(func() {
		if tellPeer && rt.sayGoodbye != nil {
			rt.sayGoodbye()
		}
		_ = rt.link.Close()
		close(rt.stop)
	})
}

// GracefulShutdown lets the writer flush remaining outQ items (up to
// timeout) before the link is torn down, so a fire-and-forget Put
// immediately followed by Session.Close still reaches the peer.
// Idempotent and safe to call concurrently with Shutdown — whichever
// runs first wins via stopOnce.
//
// timeout bounds the drain: a misbehaving link or sustained sender keeps
// the writer busy past the deadline, after which we fall back to the
// fast-stop path (close link → writer unblocks with net.ErrClosed → exit).
func (rt *Runtime) GracefulShutdown(timeout time.Duration) {
	rt.stopOnce.Do(func() {
		rt.startDrain()
		select {
		case <-rt.writerDone:
		case <-time.After(timeout):
		}
		if rt.sayGoodbye != nil {
			rt.sayGoodbye()
		}
		_ = rt.link.Close()
		close(rt.stop)
	})
}

func (rt *Runtime) startDrain() { rt.drainOnce.Do(func() { close(rt.drain) }) }

const (
	// retireTimeout bounds how long a link that is being retired stays open
	// for the messages under way on it. A peer that is alive needs one round
	// trip.
	retireTimeout = 2 * time.Second
	// successorTimeout bounds how long a link that the peer has retired stays
	// in use while the one that replaces it does not show up here. It has to
	// be shorter than retireTimeout, or the peer stops reading first.
	successorTimeout = time.Second
)

// Retire closes a link that another one to the same peer makes redundant,
// without losing messages. It sends what is queued and then a CLOSE, and goes
// on reading until the peer has done the same. It returns when the link is
// closed, after retireTimeout at the latest.
//
// The reason in the CLOSE, "max links", tells the peer to expect this. One that
// does not know the procedure closes the link at once.
func (rt *Runtime) Retire() {
	timer := time.AfterFunc(retireTimeout, func() {
		rt.logger.Warn("closing a redundant link that the peer still uses; messages may be lost",
			"peer", rt.Result.PeerZID)
		rt.Shutdown()
	})
	defer timer.Stop()
	rt.retireOnce.Do(func() { close(rt.retired) })
	// Senders that were ahead of that are done once the lock is free.
	rt.sendMu.Lock()
	rt.sendMu.Unlock() //nolint:staticcheck // see above
	rt.startDrain()
	<-rt.writerDone
	if msg, err := codec.EncodeToBytes(&wire.Close{Reason: wire.CloseReasonMaxLinks}); err == nil {
		if err := rt.link.WriteBatch(msg); err != nil {
			rt.logger.Debug("cannot tell the peer that a link is redundant", "peer", rt.Result.PeerZID, "err", err)
		}
	}
	<-rt.peerDone
	rt.shutdown(false)
}

// PeerDone returns a channel that is closed once nothing more will arrive on
// this link: the peer has retired it, or it is down.
func (rt *Runtime) PeerDone() <-chan struct{} { return rt.peerDone }

func (rt *Runtime) markPeerDone() { rt.peerDoneOnce.Do(func() { close(rt.peerDone) }) }

// isRetired reports whether messages have to take the link that replaced this
// one.
func (rt *Runtime) isRetired() bool { return hasFired(rt.retired) }

// retiredByPeer handles the peer's side of Retire. The peer has another link
// and still reads this one, which stays in use until that other one is
// installed here too.
func (rt *Runtime) retiredByPeer() {
	if hasFired(rt.peerDone) {
		return // it said so before
	}
	rt.markPeerDone()
	time.AfterFunc(successorTimeout, func() {
		if !rt.isRetired() {
			rt.shutdown(false)
		}
	})
}

// CloseLink closes a link that completed the handshake with result but has no
// Runtime.
func CloseLink(lnk link.Link, result *handshake.Result) {
	if link.IsDatagram(lnk) {
		sendLinkClose(lnk, result)
	}
	_ = lnk.Close()
}

// sendLinkClose sends a CLOSE for a datagram link only, not for the whole
// session. Without it the peer would keep the link until its lease expires. It
// may run next to the writer, as datagrams do not mix.
func sendLinkClose(lnk link.Link, result *handshake.Result) {
	msg, err := codec.EncodeToBytes(&wire.Close{Reason: wire.CloseReasonGeneric})
	if err != nil {
		return
	}
	if result.CompressionEnabled {
		msg = transport.UncompressedBatch(msg)
	}
	_ = lnk.WriteBatch(msg)
}

// Done returns a channel that closes once every goroutine owned by this
// runtime has exited and the outbound queue has drained. A fresh Runtime
// for the same Session can be started only after Done has fired.
func (rt *Runtime) Done() <-chan struct{} { return rt.done }

// BeginHandshake moves the session into Handshaking, either from the
// initial Init state (fresh Open) or from Reconnecting (after a link drop
// followed by an EnterReconnecting call). It is a no-op for a state that
// is already Handshaking so that retries of the same handshake attempt are
// idempotent.
//
// In multi-runtime (peer) mode the single-runtime FSM does not apply —
// concurrent handshakes against unrelated peers are valid and must not
// fail just because an earlier one already drove the state to Active.
// The only refusal is StateClosed.
func (s *Session) BeginHandshake() error {
	if s.multiRuntime {
		if s.state.Load() == StateClosed {
			return fmt.Errorf("session: cannot handshake from state Closed")
		}
		return nil
	}
	for {
		old := s.state.Load()
		switch old {
		case StateHandshaking:
			return nil
		case StateInit, StateReconnecting:
			if s.state.CAS(old, StateHandshaking) {
				return nil
			}
			// someone raced us; reload
		default:
			return fmt.Errorf("session: cannot handshake from state %s", old)
		}
	}
}

// EnterReconnecting transitions Active → Reconnecting. Called by the
// reconnect orchestrator once a Runtime's Done channel
// closes without user intent.
func (s *Session) EnterReconnecting() error {
	if s.state.CAS(StateActive, StateReconnecting) {
		return nil
	}
	return fmt.Errorf("session: cannot enter reconnecting from state %s", s.state.Load())
}

// Run wires up reader / writer / keepalive / watchdog goroutines for an
// active link. Returns a Runtime whose Done channel closes once all of
// those goroutines have exited. Run may be called multiple times on the
// same Session (for reconnect) — each invocation requires Handshaking
// state and produces an independent Runtime.
//
// In multi-runtime (peer) mode the Handshaking→Active CAS is replaced
// with a permissive "not Closed" check so two concurrent handshakes
// against different peers can both produce Runtimes — the canonical-link
// tiebreak in the calling layer resolves duplicates without forcing one
// of them to drop its Link mid-flight (which would mutually destroy
// both directions).
func (s *Session) Run(cfg RunConfig) (*Runtime, error) {
	if s.multiRuntime {
		// Bump to Active without clobbering a concurrent Close that
		// raced past our Closed check. CAS-loop because the source state
		// can be Init (first ever Run on this Session), Handshaking
		// (only one peer ever called BeginHandshake), or Active (the
		// common steady-state once any peer is up).
		for {
			cur := s.state.Load()
			if cur == StateClosed {
				return nil, fmt.Errorf("session: cannot Run from state Closed")
			}
			if cur == StateActive || s.state.CAS(cur, StateActive) {
				break
			}
		}
	} else if !s.state.CAS(StateHandshaking, StateActive) {
		return nil, fmt.Errorf("session: cannot Run from state %s", s.state.Load())
	}

	if cfg.OutQSize <= 0 {
		cfg.OutQSize = limits.OutboundQueue
	}
	if cfg.KeepAlive <= 0 {
		cfg.KeepAlive = 4
	}

	outQ := make(chan transport.OutboundItem, cfg.OutQSize)
	linkClosed := make(chan struct{})
	lastRecv := new(atomic.Int64)
	snMask := cfg.Result.NegotiatedResolution.Mask(wire.FieldFrameSN)
	reasm := transport.NewReassembler(transport.DefaultMaxMessageSize, snMask)

	batchSize := int(cfg.Result.NegotiatedBatchSize)
	var order *transport.LaneOrder
	datagram := link.IsDatagram(cfg.Link)
	rawLink := cfg.Link
	if datagram {
		order = transport.NewLaneOrder(cfg.Result.PeerInitialSN, snMask)
	} else {
		// zenoh-rust reads each stream batch into a buffer of the
		// negotiated size that also holds the length prefix, and drops the
		// link when a batch does not fit, so the prefix counts toward the
		// limit.
		batchSize -= codec.StreamLengthSize
	}
	// Count beneath compression, so the bytes are what crosses the network.
	cfg.Link = transport.NewCountingLink(cfg.Link, &s.stats)
	if cfg.Result.CompressionEnabled {
		// Leave room for the header byte the compressing link adds too, so
		// a batch that does not shrink still fits.
		cfg.Link = transport.NewCompressedLink(cfg.Link)
		batchSize -= transport.CompressionOverhead
	}
	writeBatch := cfg.Link.WriteBatch
	if datagram {
		// The writer sends nothing more after an error. A stream link is
		// broken then and the reader notices too, but this one could go on
		// receiving.
		writeBatch = func(batch []byte) error {
			err := cfg.Link.WriteBatch(batch)
			if err != nil {
				_ = rawLink.Close()
			}
			return err
		}
	}
	batcher := transport.NewBatcher(
		batchSize,
		cfg.Result.QoSEnabled,
		cfg.Result.MyInitialSN,
		snMask,
		writeBatch,
	)
	batcher.SetStats(&s.stats)

	rt := &Runtime{
		OutQ:       outQ,
		Result:     cfg.Result,
		LinkClosed: linkClosed,
		LastRecvMs: lastRecv,
		stop:       make(chan struct{}),
		drain:      make(chan struct{}),
		writerDone: make(chan struct{}),
		retired:    make(chan struct{}),
		peerDone:   make(chan struct{}),
		done:       make(chan struct{}),
		link:       cfg.Link,
		logger:     s.logger,
	}
	if datagram {
		rt.sayGoodbye = func() { sendLinkClose(rawLink, cfg.Result) }
	}

	dispatch := noopDispatch
	if cfg.Dispatch != nil {
		dispatch = cfg.Dispatch(rt)
	}

	waitToRead := func() {
		if cfg.ReadAfter != nil {
			select {
			case <-cfg.ReadAfter:
			case <-rt.stop:
			}
		}
	}

	// wg tracks runtime-scoped goroutines (reader, writer, keepalive,
	// watchdog). The orchestrator joins them all before closing rt.done.
	var wg sync.WaitGroup

	wg.Go(func() {
		defer close(linkClosed)
		defer rt.markPeerDone()
		waitToRead()
		readerLoop(ReaderConfig{
			Link:           cfg.Link,
			Reassembler:    reasm,
			Order:          order,
			Dispatch:       dispatch,
			Logger:         s.logger,
			Stats:          &s.stats,
			LastRecvUnixMs: lastRecv,
			OnClose: func(reason uint8) {
				s.logger.Debug("peer closed the link", "reason", reason)
				if s.multiRuntime && reason == wire.CloseReasonMaxLinks {
					rt.retiredByPeer()
					return
				}
				rt.shutdown(false)
			},
		}, rt.stop)
	})

	wg.Go(func() {
		transport.WriterLoop(outQ, batcher, cfg.Link, rt.stop, rt.drain, rt.writerDone, s.logger)
	})

	// A lease is the announcer's commitment to transmit: we must send within
	// the lease *we* announced, and may expire the peer only after the lease
	// *it* announced (rust transport.rs: keep_alive from own lease, start_rx
	// from other_lease).
	if cfg.Result.MyLeaseMillis > 0 {
		wg.Go(func() {
			keepaliveLoop(outQ, cfg.Result.MyLeaseMillis, cfg.KeepAlive, rt.stop, s.logger)
		})
	}

	if cfg.Result.PeerLeaseMillis > 0 {
		wg.Go(func() {
			waitToRead() // until then the peer only seems silent
			// It ends with peerDone, as a peer that has retired the link
			// sends no KEEPALIVE either.
			leaseWatchdog(lastRecv, cfg.Result.PeerLeaseMillis, rt.peerDone, rt.Shutdown, s.logger)
		})
	}

	// Orchestrator:
	//   1. wait for the reader to exit (link EOF, peer CLOSE, or explicit Shutdown)
	//   2. fire Shutdown (idempotent) to propagate the stop signal to other loops
	//   3. wait for all runtime goroutines to exit
	//   4. close rt.done
	//
	// outQ is intentionally never closed. The writer exits on rt.stop, and
	// external senders (Put / BroadcastFarewellClose) check for a closed link
	// themselves. Closing outQ would race against in-flight sends: the Go
	// race detector flags a close concurrent with a chan-send even when the
	// send arms a LinkClosed branch.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				s.logger.Error("runtime orchestrator panicked",
					"panic", r, "stack", string(debug.Stack()))
			}
			close(rt.done)
		}()
		<-linkClosed
		rt.Shutdown()
		wg.Wait()
		// Cancel any in-flight Gets so their public-side translator
		// goroutines exit. A subsequent Run() on this Session starts
		// fresh — Gets do not survive across Runtimes. In peer mode other
		// peers may still answer, so UnregisterRuntime ends the wait for
		// this one only.
		if !s.multiRuntime {
			s.CancelQueries()
		}
	}()

	return rt, nil
}

// noopDispatch consumes and discards any network message, so the reader's
// "did you consume your body?" guard is satisfied even when no higher layer
// is wired up. Used when RunConfig.Dispatch is nil.
var noopDispatch transport.InboundDispatch = func(_ codec.Header, r *codec.Reader) error {
	_ = r.Skip(r.Len())
	return nil
}
