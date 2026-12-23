package orchestrator

import (
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/scout"
	"github.com/shirou/zenoh-go-client/internal/session"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// TestOnHelloLimitsDials: a scouted peer, which answers every SCOUT, is
// dialled once at a time and not again right after a failure, and the number
// of peers being dialled is bounded.
func TestOnHelloLimitsDials(t *testing.T) {
	const cooldown = 400 * time.Millisecond
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()

	o := &Orchestrator{
		cfg: Config{
			Peer:            true,
			ZID:             wire.ZenohID{Bytes: []byte{1}},
			WhatAmI:         wire.WhatAmIPeer,
			AutoconnectMask: 1 << wire.WhatAmIPeer,
			Reconnect:       session.ReconnectConfig{MaxMs: uint64(cooldown / time.Millisecond)},
		},
		inner:      session.New(session.WithMultiRuntime()),
		scoutDials: make(map[string]struct{}),
	}
	t.Cleanup(func() {
		_ = o.inner.Close()
		_ = ln.Close()
		o.peerWG.Wait()
	})
	hello := scout.Hello{
		WhatAmI:  wire.WhatAmIPeer,
		ZID:      wire.ZenohID{Bytes: []byte{2}},
		Locators: []string{"tcp/" + ln.Addr().String()},
	}
	expectDial := func() net.Conn {
		t.Helper()
		select {
		case c := <-accepted:
			return c
		case <-time.After(3 * time.Second):
			t.Fatal("the peer was not dialled")
			return nil
		}
	}
	expectNoDial := func(when string) {
		t.Helper()
		select {
		case <-accepted:
			t.Fatalf("the peer was dialled %s", when)
		case <-time.After(cooldown / 4):
		}
	}

	// Waits for the end of the cooldown too.
	waitDialEnd := func() {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			o.scoutDialsMu.Lock()
			n := len(o.scoutDials)
			o.scoutDialsMu.Unlock()
			if n == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the failed dial still counts as in progress")
			}
		}
	}

	undialable := hello
	undialable.Locators = []string{"unixsock-stream//tmp/z.sock", "quic/192.0.2.1:7447", "serial//dev/ttyS0"}
	o.onHello(undialable)
	synthesised := hello
	synthesised.Locators, synthesised.Synthesised = []string{"udp/192.0.2.1:7446"}, true
	o.onHello(synthesised)
	o.scoutDialsMu.Lock()
	if n := len(o.scoutDials); n != 0 {
		t.Errorf("a HELLO that names nothing to dial started a dial")
	}
	o.scoutDialsMu.Unlock()

	o.onHello(hello)
	conn := expectDial()
	o.onHello(hello)
	expectNoDial("again while a dial was in progress")

	_ = conn.Close() // the handshake fails
	time.Sleep(cooldown / 8)
	o.onHello(hello)
	expectNoDial("again right after a failure")

	waitDialEnd()
	o.onHello(hello)
	_ = expectDial().Close()
	waitDialEnd()

	o.scoutDialsMu.Lock()
	for i := range maxScoutDials {
		o.scoutDials[strconv.Itoa(i)] = struct{}{}
	}
	o.scoutDialsMu.Unlock()
	o.onHello(hello)
	expectNoDial("beyond the limit")
}
