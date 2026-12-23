package scout

import (
	"context"
	"fmt"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/testutil"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

func TestResponderAnswer(t *testing.T) {
	self := makeZID(0x10)
	src := net.IPv4(192, 0, 2, 7)
	locators := []string{"tcp/192.0.2.1:7447", "tls/192.0.2.1:7448"}
	r := &Responder{opts: ResponderOptions{
		ZID:     self,
		WhatAmI: wire.WhatAmIPeer,
		Locators: func(got net.IP) []string {
			if !got.Equal(src) {
				t.Errorf("Locators called for %v, want %v", got, src)
			}
			return locators
		},
	}}
	hello, err := codec.EncodeToBytes(&wire.Hello{Version: wire.ProtoVersion, ZID: makeZID(0x20)})
	if err != nil {
		t.Fatal(err)
	}
	scoutOf := func(zid wire.ZenohID, m wire.WhatAmIMatcher) []byte {
		b, err := encodeScout(zid, m)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, tc := range []struct {
		name     string
		datagram []byte
		answered bool
		wantErr  bool
	}{
		{name: "anonymous scouter", datagram: scoutOf(wire.ZenohID{}, wire.MatcherAny), answered: true},
		{name: "scouter with ZID", datagram: scoutOf(makeZID(0x20), wire.MatcherPeer), answered: true},
		{name: "own SCOUT", datagram: scoutOf(self, wire.MatcherAny)},
		{name: "other roles wanted", datagram: scoutOf(wire.ZenohID{}, wire.MatcherRouter|wire.MatcherClient)},
		{name: "HELLO", datagram: hello},
		{name: "empty", datagram: nil, wantErr: true},
		{name: "truncated", datagram: scoutOf(makeZID(0x20), wire.MatcherAny)[:4], wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := r.answer(tc.datagram, src)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error: %v", err, tc.wantErr)
			}
			if (b != nil) != tc.answered {
				t.Fatalf("answer = %x, want one: %v", b, tc.answered)
			}
			if b == nil {
				return
			}
			got, err := decodeHello(b, &net.UDPAddr{IP: src})
			if err != nil {
				t.Fatal(err)
			}
			if got.WhatAmI != wire.WhatAmIPeer || !got.ZID.Equal(self) || !slices.Equal(got.Locators, locators) {
				t.Errorf("HELLO = %+v", got)
			}
		})
	}

	// A peer that listens nowhere is still found.
	locators = nil
	if b, err := r.answer(scoutOf(wire.ZenohID{}, wire.MatcherAny), src); err != nil || b == nil {
		t.Errorf("no locators: answer = %x, err = %v", b, err)
	}

	locators = nil
	for port := range 300 {
		locators = append(locators, fmt.Sprintf("tcp/192.0.2.1:%d", 7447+port))
	}
	b, err := r.answer(scoutOf(wire.ZenohID{}, wire.MatcherAny), src)
	if err != nil {
		t.Fatalf("too many locators: %v", err)
	}
	if got, err := decodeHello(b, &net.UDPAddr{IP: src}); err != nil || !slices.Equal(got.Locators, locators[:255]) {
		t.Errorf("got %d locators, err %v; want the first 255", len(got.Locators), err)
	}
}

// TestResponderRun checks that Run finds a Responder over multicast, and that
// the Responder stops when its context is cancelled.
func TestResponderRun(t *testing.T) {
	testutil.RequireMulticastLoopback(t)
	group := fmt.Sprintf("224.0.0.243:%d", 27200+time.Now().UnixNano()%200)
	r, err := NewResponder(ResponderOptions{
		MulticastAddress: group,
		ZID:              makeZID(0x10),
		WhatAmI:          wire.WhatAmIPeer,
		Locators:         func(net.IP) []string { return []string{"tcp/192.0.2.1:7447"} },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()

	n := 0
	err = Run(t.Context(), Options{
		MulticastEnabled: true,
		MulticastAddress: group,
		Interval:         30 * time.Millisecond,
		Timeout:          300 * time.Millisecond,
	}, func(Hello) { n++ })
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d HELLOs delivered, want 1", n)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not return after cancel")
	}
}
