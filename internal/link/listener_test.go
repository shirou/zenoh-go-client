package link

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/locator"
)

// listen binds a listener that is closed when the test ends.
func listen(t *testing.T, scheme locator.Scheme, addr string) (Listener, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	ln, err := ListenerFactoryFor(scheme).Listen(ctx, locator.Locator{Scheme: scheme, Address: addr}, LinkConfig{})
	if err == nil {
		t.Cleanup(func() { _ = ln.Close() })
	}
	return ln, err
}

func mustListen(t *testing.T, scheme locator.Scheme, addr string) Listener {
	t.Helper()
	ln, err := listen(t, scheme, addr)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	return ln
}

// acceptOne accepts the next link on ln in the background. The returned
// function waits for it, and closes it when the test ends.
func acceptOne(ctx context.Context, t *testing.T, ln Listener) (wait func() Link) {
	t.Helper()
	type result struct {
		link Link
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		l, err := ln.Accept(ctx)
		ch <- result{l, err}
	}()
	return func() Link {
		t.Helper()
		r := <-ch
		if r.err != nil {
			t.Fatalf("Accept: %v", r.err)
		}
		t.Cleanup(func() { _ = r.link.Close() })
		return r.link
	}
}

// connect dials ln and returns both ends, closed when the test ends.
func connect(t *testing.T, ln Listener) (dialed, accepted Link) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	wait := acceptOne(ctx, t, ln)
	dialed, err := DialerFor(ln.Addr().Scheme).Dial(ctx, ln.Addr(), LinkConfig{})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = dialed.Close() })
	return dialed, wait()
}

// sendBatch writes a batch on from and checks it arrives on to.
func sendBatch(t *testing.T, from, to Link, batch []byte) {
	t.Helper()
	if err := from.WriteBatch(batch); err != nil {
		t.Fatalf("WriteBatch of %d bytes: %v", len(batch), err)
	}
	buf := make([]byte, codec.MaxBatchSize)
	n, err := to.ReadBatch(buf)
	if err != nil {
		t.Fatalf("ReadBatch of %d bytes: %v", len(batch), err)
	}
	if !bytes.Equal(buf[:n], batch) {
		t.Errorf("got %d bytes that differ from the %d written", n, len(batch))
	}
}

// exchangeBatches sends a batch each way.
func exchangeBatches(t *testing.T, a, b Link) {
	t.Helper()
	sendBatch(t, a, b, []byte("ping"))
	sendBatch(t, b, a, []byte("pong"))
}

// forEachListener runs fn against a listener of every scheme that shares
// the Accept contract.
func forEachListener(t *testing.T, fn func(t *testing.T, ln Listener)) {
	for _, scheme := range []locator.Scheme{locator.SchemeTCP, locator.SchemeWS, locator.SchemeUnix, locator.SchemeUDP} {
		t.Run(string(scheme), func(t *testing.T) {
			addr := "127.0.0.1:0"
			if scheme == locator.SchemeUnix {
				addr = unixSocketPath(t)
			}
			fn(t, mustListen(t, scheme, addr))
		})
	}
}

// acceptUntil blocks in Accept, calls interrupt, and returns the error
// Accept ended with.
func acceptUntil(t *testing.T, ctx context.Context, ln Listener, interrupt func()) error {
	t.Helper()
	errCh := make(chan error, 1)
	go func() {
		_, err := ln.Accept(ctx)
		errCh <- err
	}()
	// Give Accept a moment to block.
	time.Sleep(50 * time.Millisecond)
	interrupt()
	select {
	case err := <-errCh:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("Accept still blocked")
		return nil
	}
}

func TestListenerCloseUnblocksAccept(t *testing.T) {
	forEachListener(t, func(t *testing.T, ln Listener) {
		err := acceptUntil(t, context.Background(), ln, func() {
			if err := ln.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
		if !errors.Is(err, ErrListenerClosed) {
			t.Errorf("Accept after Close = %v, want ErrListenerClosed", err)
		}
	})
}

func TestListenerAcceptContextCancel(t *testing.T) {
	forEachListener(t, func(t *testing.T, ln Listener) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := acceptUntil(t, ctx, ln, cancel); !errors.Is(err, context.Canceled) {
			t.Errorf("Accept after cancel = %v, want context.Canceled", err)
		}
		// The listener stays usable after a cancelled Accept.
		if ln.Scheme() == locator.SchemeUDP {
			connectUDP(t, ln)
		} else {
			connect(t, ln)
		}
	})
}
