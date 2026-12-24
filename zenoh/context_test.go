package zenoh

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/session"
)

func TestCancelledContextIsRefused(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/cancelled")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for name, call := range map[string]func() error{
		"Open": func() error {
			s, err := Open(ctx, NewConfig().WithEndpoint("tcp/"+router.Addr()))
			if s != nil {
				_ = s.Close()
			}
			return err
		},
		"Put":    func() error { return sess.PutWithContext(ctx, ke, NewZBytesFromString("x"), nil) },
		"Delete": func() error { return sess.DeleteWithContext(ctx, ke, nil) },
		"Get": func() error {
			_, err := sess.GetWithContext(ctx, ke, nil)
			return err
		},
		"liveliness Get": func() error {
			_, err := sess.Liveliness().GetWithContext(ctx, ke, nil)
			return err
		},
	} {
		// Without the check up front, sending picks at random between the
		// free queue and the cancelled context.
		for range 10 {
			if err := call(); !errors.Is(err, context.Canceled) {
				t.Errorf("%s with a cancelled context = %v, want context.Canceled", name, err)
				break
			}
		}
	}
}

// TestUnusableCalls makes every call that takes a key expression with the
// zero one and, once the session is closed, with a valid one.
func TestUnusableCalls(t *testing.T) {
	_, sess := openMockSession(t)
	ke := mustKeyExpr(t, "demo/unusable")
	handler := func(*Query) {}
	calls := map[string]func(KeyExpr) error{
		"Put":              func(ke KeyExpr) error { return sess.Put(ke, NewZBytesFromString("x"), nil) },
		"Delete":           func(ke KeyExpr) error { return sess.Delete(ke, nil) },
		"Get":              func(ke KeyExpr) error { _, err := sess.Get(ke, nil); return err },
		"DeclarePublisher": func(ke KeyExpr) error { _, err := sess.DeclarePublisher(ke, nil); return err },
		"DeclareQuerier":   func(ke KeyExpr) error { _, err := sess.DeclareQuerier(ke, nil); return err },
		"DeclareQueryable": func(ke KeyExpr) error { _, err := sess.DeclareQueryable(ke, handler, nil); return err },
		"DeclareQueryableWithHandler": func(ke KeyExpr) error {
			_, err := sess.DeclareQueryableWithHandler(ke, NewFifoChannel[*Query](1), nil)
			return err
		},
		"DeclareSubscriber": func(ke KeyExpr) error { _, err := sess.DeclareSubscriber(ke, NewFifoChannel[Sample](1)); return err },
		"DeclareToken":      func(ke KeyExpr) error { _, err := sess.Liveliness().DeclareToken(ke, nil); return err },
		"liveliness Get":    func(ke KeyExpr) error { _, err := sess.Liveliness().Get(ke, nil); return err },
		"liveliness Subscribe": func(ke KeyExpr) error {
			_, err := sess.Liveliness().DeclareSubscriber(ke, NewFifoChannel[Sample](1), nil)
			return err
		},
	}
	for name, call := range calls {
		if err := call(KeyExpr{}); !errors.Is(err, ErrInvalidKeyExpr) {
			t.Errorf("%s with a zero KeyExpr = %v, want ErrInvalidKeyExpr", name, err)
		}
	}
	if _, err := sess.DeclareQueryable(ke, nil, nil); err == nil || errors.Is(err, ErrInvalidKeyExpr) {
		t.Errorf("DeclareQueryable with a nil handler = %v, want an error about the handler", err)
	}
	if _, err := sess.DeclareQueryableWithHandler(ke, nil, nil); err == nil {
		t.Error("DeclareQueryableWithHandler accepted a nil handler")
	}
	if err := sess.Close(); err != nil {
		t.Fatal(err)
	}
	for name, call := range calls {
		if err := call(ke); !errors.Is(err, ErrSessionClosed) {
			t.Errorf("%s on a closed session = %v, want ErrSessionClosed", name, err)
		}
	}
}

// A Get whose reader gave up first, which a cancelled context can cause,
// must still be taken off the session's list.
func TestCancelWatcherCancelsAfterTranslator(t *testing.T) {
	exited := make(chan struct{})
	close(exited)
	cancelled := false
	runCancelWatcher(context.Background(), 0, exited, func() { cancelled = true })
	if !cancelled {
		t.Error("the Get was not cancelled")
	}
}

// TestOpenCancelAbortsDial dials a TEST-NET-1 address (RFC 5737), where a
// connection attempt normally stays unanswered.
func TestOpenCancelAbortsDial(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		s, err := Open(ctx, NewConfig().WithEndpoint("tcp/192.0.2.1:65530"))
		if s != nil {
			_ = s.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		cancel()
		t.Skipf("the dial ended by itself, probably for lack of a route: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	if err := receive(t, done, "return from Open after cancel"); !errors.Is(err, context.Canceled) {
		t.Errorf("Open after cancel = %v, want context.Canceled", err)
	}
}

// TestPutWithoutLink: a Put fails at once while the router is gone, rather
// than blocking or losing the sample silently.
func TestPutWithoutLink(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/nolink")
	router.Close()
	waitRuntimes(t, sess, 0)
	if err := sess.Put(ke, NewZBytesFromString("x"), nil); !errors.Is(err, ErrSessionNotReady) {
		t.Errorf("Put without a link = %v, want ErrSessionNotReady", err)
	}
}

// A Put that races with the loss of the link gets this error, which is too
// short-lived to provoke here.
func TestMapSendErrConnectionLost(t *testing.T) {
	if err := mapSendErr(fmt.Errorf("send: %w", session.ErrConnectionLost)); !errors.Is(err, ErrConnectionLost) {
		t.Errorf("mapSendErr = %v, want ErrConnectionLost", err)
	}
}
