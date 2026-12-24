package orchestrator

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// TestReplacedLinkKeepsOrder: a link is replaced while its peer sends without a
// pause. Everything arrives, in the order in which it was sent.
func TestReplacedLinkKeepsOrder(t *testing.T) {
	const before, after = 200, 200
	for range 20 {
		receiver, sender := newBarePeer(zid(1)), newBarePeer(zid(2))
		got := make(chan string, 16)
		receiver.inner.RegisterSubscriber(1, mustKE(t, "**"), func(s session.PushSample) { got <- s.KeyExpr }, session.LocalityAny)
		install := func(o *Orchestrator, end linkEnd, dialled bool) {
			if _, err := o.startRuntimeForPeer(end.lnk, end.result, dialled); err != nil {
				t.Error(err)
			}
		}
		// The sender has dialled the first link, so the second one wins.
		first, firstAtReceiver := handshaken(t, sender.handshakeConfig(), receiver.handshakeConfig())
		install(receiver, firstAtReceiver, false)
		install(sender, first, true)

		half, replaced, total := make(chan struct{}), make(chan struct{}), make(chan int, 1)
		go func() {
			n := 0
			put := func() {
				push := &wire.Push{KeyExpr: wire.WireExpr{Suffix: fmt.Sprint(n)}, Body: &wire.PutBody{}}
				if err := sender.inner.Broadcast(t.Context(), push, nil, nil, session.SendQoS{QoS: wire.QoS{DontDrop: true}}); err != nil {
					t.Error(err)
				}
				n++
			}
			for range before {
				put()
			}
			close(half)
			for !isClosed(replaced) {
				put()
			}
			for range after {
				put()
			}
			total <- n
		}()
		for want := range before {
			if key := <-got; key != fmt.Sprint(want) {
				t.Fatalf("got message %s, want %d", key, want)
			}
		}
		<-half
		second, secondAtSender := handshaken(t, receiver.handshakeConfig(), sender.handshakeConfig())
		go install(receiver, second, true)
		go func() {
			install(sender, secondAtSender, false)
			close(replaced)
		}()

		for want, n := before, -1; want != n; {
			select {
			case key := <-got:
				if key != fmt.Sprint(want) {
					t.Fatalf("got message %s, want %d", key, want)
				}
				want++
			case n = <-total:
			case <-time.After(waitFor):
				t.Fatalf("message %d is lost", want)
			}
		}
		closeBare(receiver)
		closeBare(sender)
	}
}

// TestLinkRetiredByPeer: a peer that prefers another link says so. Until that
// one is there the link stays in use, but not for ever.
func TestLinkRetiredByPeer(t *testing.T) {
	o := newBarePeer(zid(1))
	defer closeBare(o)
	peer := peerHandshake(zid(2))
	peer.LeaseMillis = 200 // it sends no KEEPALIVE after the CLOSE
	remote, local := handshaken(t, peer, o.handshakeConfig())
	rt, err := o.startRuntimeForPeer(local.lnk, local.result, false)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := codec.EncodeToBytes(&wire.Close{Reason: wire.CloseReasonMaxLinks})
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.lnk.WriteBatch(msg); err != nil {
		t.Fatal(err)
	}
	if !closesSoon(rt.PeerDone()) {
		t.Fatal("the CLOSE went unnoticed")
	}

	time.Sleep(500 * time.Millisecond) // more than the lease
	const key = "after/the/close"
	push := &wire.Push{KeyExpr: wire.WireExpr{Suffix: key}, Body: &wire.PutBody{}}
	if err := o.inner.Broadcast(t.Context(), push, nil, nil, session.SendQoS{}); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, codec.MaxBatchSize)
	for n := 0; !bytes.Contains(buf[:n], []byte(key)); { // declarations come first
		if n, err = remote.lnk.ReadBatch(buf); err != nil {
			t.Fatalf("the link was not used any more: %v", err)
		}
	}
	if !closesSoon(rt.Done()) {
		t.Error("the link is still open")
	}
}

// TestRetireWithoutAnswer: a peer that never says it is done, because it is
// gone without a trace, does not keep the old link open or the new one unread.
func TestRetireWithoutAnswer(t *testing.T) {
	o := newBarePeer(zid(1))
	defer closeBare(o)
	peer := peerHandshake(zid(2))
	install := func() (*session.Runtime, linkEnd) {
		local, remote := handshaken(t, o.handshakeConfig(), peer)
		rt, err := o.startRuntimeForPeer(local.lnk, local.result, true)
		if err != nil {
			t.Fatal(err)
		}
		return rt, remote
	}
	old, _ := install()    // nobody reads or writes at the other end
	peer.LeaseMillis = 500 // shorter than the wait for the old link
	rt, remote := install()
	drain(remote)
	if !closesSoon(old.Done()) {
		t.Fatal("the old link is still open")
	}
	if isClosed(rt.LinkClosed) {
		t.Fatal("the lease of the new link expired while nothing was read")
	}
	_ = remote.lnk.Close()
	if !closesSoon(rt.LinkClosed) {
		t.Error("the new link is not read")
	}
}

// TestRefusedLinkDeclaresNothing: what a peer declares on a link that is
// refused does not count, as it could undo a later change on the other link.
func TestRefusedLinkDeclaresNothing(t *testing.T) {
	o := newBarePeer(zid(1))
	defer closeBare(o)
	o.inner.RegisterLivelinessSubscriber(1, mustKE(t, "**"), false, func(e session.LivelinessEvent) {
		t.Errorf("a token was taken: %+v", e)
	})
	got := make(chan struct{}, 1)
	o.inner.RegisterSubscriber(2, mustKE(t, "**"), func(session.PushSample) { got <- struct{}{} }, session.LocalityAny)

	local, remote := handshaken(t, o.handshakeConfig(), peerHandshake(zid(2)))
	if _, err := o.startRuntimeForPeer(local.lnk, local.result, true); err != nil {
		t.Fatal(err)
	}
	drain(remote)
	remote, local = handshaken(t, peerHandshake(zid(2)), o.handshakeConfig())
	if _, err := o.startRuntimeForPeer(local.lnk, local.result, false); err != nil {
		t.Fatal(err)
	}
	w := codec.NewWriter(64)
	for _, msg := range []codec.Encoder{
		&wire.Frame{Reliable: true, SeqNum: remote.result.MyInitialSN},
		&wire.Declare{Body: wire.NewDeclareToken(1, wire.WireExpr{Suffix: "token"})},
		&wire.Push{KeyExpr: wire.WireExpr{Suffix: "a"}, Body: &wire.PutBody{}},
	} {
		if err := msg.EncodeTo(w); err != nil {
			t.Fatal(err)
		}
	}
	if err := remote.lnk.WriteBatch(w.Bytes()); err != nil {
		t.Fatal(err)
	}
	refused := drain(remote)
	if !closesSoon(got) {
		t.Error("the message on the refused link is lost")
	}
	if !closesSoon(refused) {
		t.Error("the refused link is still open")
	}
}
