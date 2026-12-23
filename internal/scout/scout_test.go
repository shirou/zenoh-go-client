package scout

import (
	"context"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// startResponder answers each SCOUT it receives on laddr with hello, until
// the test ends. It returns the address to feed into
// Options.UnicastAddresses.
func startResponder(t *testing.T, network string, laddr *net.UDPAddr, hello *wire.Hello) string {
	t.Helper()
	conn, err := net.ListenUDP(network, laddr)
	if err != nil {
		t.Fatalf("listen %s: %v", network, err)
	}
	w := codec.NewWriter(64)
	if err := hello.EncodeTo(w); err != nil {
		t.Fatalf("encode HELLO: %v", err)
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		buf := make([]byte, 2048)
		for {
			n, src, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			r := codec.NewReader(buf[:n])
			h, err := r.DecodeHeader()
			if err != nil || h.ID != wire.IDScoutScout {
				continue
			}
			if _, err := wire.DecodeScout(r, h); err != nil {
				continue
			}
			_, _ = conn.WriteToUDP(w.Bytes(), src)
		}
	})
	t.Cleanup(func() {
		_ = conn.Close()
		wg.Wait()
	})
	return conn.LocalAddr().String()
}

func startResponder4(t *testing.T, hello *wire.Hello) string {
	t.Helper()
	return startResponder(t, "udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, hello)
}

// runScout scouts addrs long enough to send several SCOUTs and returns the
// HELLOs delivered.
func runScout(t *testing.T, self wire.ZenohID, addrs ...string) []Hello {
	t.Helper()
	var mu sync.Mutex
	var got []Hello
	err := Run(t.Context(), Options{
		UnicastAddresses: addrs,
		ZID:              self,
		Interval:         30 * time.Millisecond,
		Timeout:          250 * time.Millisecond,
	}, func(h Hello) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, h)
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	return got
}

func makeZID(b byte) wire.ZenohID {
	return wire.ZenohID{Bytes: []byte{b, b + 1, b + 2, b + 3}}
}

func TestRun_DeliversUnicastHello(t *testing.T) {
	responderZID := makeZID(0x10)
	addr := startResponder4(t, &wire.Hello{
		Version:  wire.ProtoVersion,
		WhatAmI:  wire.WhatAmIRouter,
		ZID:      responderZID,
		Locators: []string{"tcp/127.0.0.1:7447"},
	})

	got := runScout(t, wire.ZenohID{}, addr)
	if len(got) != 1 {
		t.Fatalf("want 1 HELLO, got %d: %+v", len(got), got)
	}
	if got[0].WhatAmI != wire.WhatAmIRouter {
		t.Errorf("WhatAmI = %v, want Router", got[0].WhatAmI)
	}
	if !got[0].ZID.Equal(responderZID) {
		t.Errorf("ZID = %x, want %x", got[0].ZID.Bytes, responderZID.Bytes)
	}
	if len(got[0].Locators) != 1 || got[0].Locators[0] != "tcp/127.0.0.1:7447" {
		t.Errorf("Locators = %v, want [tcp/127.0.0.1:7447]", got[0].Locators)
	}
}

func TestRun_SelfSuppression(t *testing.T) {
	selfZID := makeZID(0x30)
	addr := startResponder4(t, &wire.Hello{
		Version:  wire.ProtoVersion,
		WhatAmI:  wire.WhatAmIClient,
		ZID:      selfZID, // responder impersonates our own ZID
		Locators: []string{"tcp/127.0.0.1:9999"},
	})

	got := runScout(t, selfZID, addr)
	if len(got) != 0 {
		t.Fatalf("expected self-suppression, got %d deliveries", len(got))
	}
}

func TestRun_SynthesizesLocatorFromSource(t *testing.T) {
	addr := startResponder4(t, &wire.Hello{
		Version: wire.ProtoVersion,
		WhatAmI: wire.WhatAmIRouter,
		ZID:     makeZID(0x40),
		// No locators → receiver should synthesize one from the src addr.
	})

	got := runScout(t, wire.ZenohID{}, addr)
	if len(got) != 1 {
		t.Fatalf("want 1 HELLO, got %d: %+v", len(got), got)
	}
	// The responder replies from the socket it listens on, so its listen
	// address is the source we see.
	if want := []string{"udp/" + addr}; !slices.Equal(got[0].Locators, want) {
		t.Errorf("synthesized locators = %q, want %q", got[0].Locators, want)
	}
}

func TestRun_TimeoutHonoured(t *testing.T) {
	// No responder: the call must return after the timeout.
	start := time.Now()
	err := Run(t.Context(), Options{
		UnicastAddresses: []string{"127.0.0.1:1"}, // black-hole address; no one listens
		Interval:         50 * time.Millisecond,
		Timeout:          150 * time.Millisecond,
	}, func(Hello) { t.Fatal("unexpected delivery") })
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if elapsed < 100*time.Millisecond || elapsed > 1*time.Second {
		t.Errorf("elapsed = %v, expected ~150ms", elapsed)
	}
}

func TestRun_ContextCancelStops(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{
			UnicastAddresses: []string{"127.0.0.1:1"},
			Interval:         30 * time.Millisecond,
			Timeout:          -1, // disable implicit timeout
		}, func(Hello) {})
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Run did not exit after ctx cancel")
	}
}

func TestRun_NoTargetsError(t *testing.T) {
	err := Run(context.Background(), Options{}, func(Hello) {})
	if err == nil {
		t.Fatal("expected error when no targets configured")
	}
}

// Two responders with the same ZID — the dispatcher must dedup across them.
func TestRun_DedupAcrossSockets(t *testing.T) {
	sharedZID := makeZID(0x50)
	hello := &wire.Hello{
		Version:  wire.ProtoVersion,
		WhatAmI:  wire.WhatAmIRouter,
		ZID:      sharedZID,
		Locators: []string{"tcp/127.0.0.1:7447"},
	}
	r1 := startResponder4(t, hello)
	r2 := startResponder4(t, hello)

	got := runScout(t, wire.ZenohID{}, r1, r2)
	if len(got) != 1 {
		t.Fatalf("expected 1 delivery despite two responders, got %d", len(got))
	}
}

// TestRun_Repeat: with Repeat a node is delivered again when it answers a
// later SCOUT.
func TestRun_Repeat(t *testing.T) {
	addr := startResponder4(t, &wire.Hello{Version: wire.ProtoVersion, ZID: makeZID(0x50)})
	ctx, cancel := context.WithCancel(t.Context())
	n := 0
	err := Run(ctx, Options{
		UnicastAddresses: []string{addr},
		Repeat:           true,
		Interval:         20 * time.Millisecond,
		Timeout:          3 * time.Second,
	}, func(Hello) {
		if n++; n == 2 {
			cancel()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if n < 2 {
		t.Errorf("%d HELLOs delivered, want at least 2", n)
	}
}

// TestRun_IPv6Unicast exercises the v6 send/receive path. Skipped when the
// runtime does not have working IPv6 loopback (CI runners sometimes don't).
func TestRun_IPv6Unicast(t *testing.T) {
	probe, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Skipf("IPv6 not available: %v", err)
	}
	_ = probe.Close()

	responderZID := makeZID(0x60)
	addr := startResponder(t, "udp6", &net.UDPAddr{IP: net.IPv6loopback}, &wire.Hello{
		Version:  wire.ProtoVersion,
		WhatAmI:  wire.WhatAmIRouter,
		ZID:      responderZID,
		Locators: []string{"tcp/[::1]:7447"},
	})

	got := runScout(t, wire.ZenohID{}, addr)
	if len(got) != 1 || !got[0].ZID.Equal(responderZID) {
		t.Fatalf("got %+v, want one HELLO from %x", got, responderZID.Bytes)
	}
}

func TestRun_InvalidMulticastAddress(t *testing.T) {
	err := Run(t.Context(), Options{
		MulticastEnabled: true,
		MulticastAddress: "not-a-host:port",
		Interval:         10 * time.Millisecond,
		Timeout:          50 * time.Millisecond,
	}, func(Hello) {})
	if err == nil {
		t.Fatal("expected error for invalid multicast address")
	}
}
