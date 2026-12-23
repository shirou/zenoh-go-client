package link

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/testutil"
	"go.uber.org/goleak"
)

func TestDialFirstPicksFirstReachable(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	eps := []string{
		"tcp/" + testutil.RefusedTCPAddr(t), // refuses immediately
		"tcp/" + ln.Addr().String(),
	}
	link, tried, err := DialFirst(ctx, eps, LinkConfig{})
	if err != nil {
		t.Fatalf("DialFirst: %v", err)
	}
	defer link.Close()
	if tried != 2 {
		t.Errorf("tried = %d, want 2", tried)
	}
	if link.RemoteLocator().Address != ln.Addr().String() {
		t.Errorf("dialed %q, want %q", link.RemoteLocator().Address, ln.Addr().String())
	}
}

func TestDialFirstAllFail(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, err := DialFirst(ctx, []string{"tcp/" + testutil.RefusedTCPAddr(t), "tcp/" + testutil.RefusedTCPAddr(t)}, LinkConfig{})
	if err == nil {
		t.Fatal("expected failure")
	}
	if !strings.Contains(err.Error(), "all endpoints failed") {
		t.Errorf("want aggregated failure msg, got %v", err)
	}
}

func TestDialFirstEmpty(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	_, _, err := DialFirst(context.Background(), nil, LinkConfig{})
	if err == nil {
		t.Fatal("empty endpoints should fail")
	}
}

func TestDialFirstUnknownScheme(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ctx := context.Background()
	_, _, err := DialFirst(ctx, []string{"bogus/x:1"}, LinkConfig{})
	if err == nil {
		t.Fatal("expected unknown-scheme failure")
	}
}

// handshakeBudget is a LinkConfig.NewHandshakeContext bounded by d.
func handshakeBudget(d time.Duration) func() (context.Context, context.CancelFunc) {
	return func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), d)
	}
}

// TestHandshakeBudgetStartsAfterConnect: a slow TCP connect must not use up
// the handshake's time, so its context is made only once connected.
func TestHandshakeBudgetStartsAfterConnect(t *testing.T) {
	addr := testutil.RefusedTCPAddr(t)
	for _, scheme := range []locator.Scheme{locator.SchemeTLS, locator.SchemeWS, locator.SchemeWSS} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		started := false
		_, err := DialerFor(scheme).Dial(ctx, locator.Locator{Scheme: scheme, Address: addr}, LinkConfig{
			NewHandshakeContext: func() (context.Context, context.CancelFunc) {
				started = true
				return handshakeBudget(time.Second)()
			},
		})
		cancel()
		if err == nil || started {
			t.Errorf("%s: Dial of a refusing address = %v, handshake budget started: %v", scheme, err, started)
		}
	}
}
