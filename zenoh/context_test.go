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
