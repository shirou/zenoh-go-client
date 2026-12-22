package link

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/locator"
)

func TestTCPLinkRoundtrip(t *testing.T) {
	ln := mustListen(t, locator.SchemeTCP, "127.0.0.1:0")
	bound := ln.Addr()
	if bound.Scheme != locator.SchemeTCP {
		t.Errorf("bound scheme = %q, want tcp", bound.Scheme)
	}
	if bound.Address == "127.0.0.1:0" || bound.Address == "" {
		t.Errorf("bound address not resolved: %q", bound.Address)
	}
	dialed, accepted := connect(t, ln)
	if got := dialed.RemoteLocator(); got.String() != bound.String() {
		t.Errorf("RemoteLocator = %v, want %v", got, bound)
	}
	exchangeBatches(t, dialed, accepted)
}

// TestTCPReadEOF: a clean server close must surface as io.EOF so the
// session reader can distinguish peer-closed from protocol-error.
func TestTCPReadEOF(t *testing.T) {
	dialed, accepted := connect(t, mustListen(t, locator.SchemeTCP, "127.0.0.1:0"))
	_ = accepted.Close()
	if _, err := dialed.ReadBatch(make([]byte, 128)); !errors.Is(err, io.EOF) {
		t.Errorf("expected io.EOF on clean peer close, got %v", err)
	}
}

func TestTCPReadAfterClose(t *testing.T) {
	dialed, _ := connect(t, mustListen(t, locator.SchemeTCP, "127.0.0.1:0"))
	_ = dialed.Close()
	if _, err := dialed.ReadBatch(make([]byte, 16)); err == nil {
		t.Error("ReadBatch on closed link should fail")
	}
}

func TestTCPWriteBatchOversize(t *testing.T) {
	dialed, _ := connect(t, mustListen(t, locator.SchemeTCP, "127.0.0.1:0"))
	if err := dialed.WriteBatch(make([]byte, codec.MaxBatchSize+1)); !errors.Is(err, codec.ErrBatchTooLarge) {
		t.Errorf("expected ErrBatchTooLarge, got %v", err)
	}
}

func TestTCPDialContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// TEST-NET-1 is unroutable; the cancelled context must short-circuit
	// before the OS connect timeout.
	loc, err := locator.Parse("tcp/192.0.2.1:1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = DialerFor(locator.SchemeTCP).Dial(ctx, loc, LinkConfig{})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}

// TestTCPListenFailureReturnsNilListener guards against a typed-nil
// *streamListener leaking out through the Listener interface, which callers
// would see as non-nil.
func TestTCPListenFailureReturnsNilListener(t *testing.T) {
	held := mustListen(t, locator.SchemeTCP, "127.0.0.1:0")
	ln, err := listen(t, locator.SchemeTCP, held.Addr().Address)
	if err == nil {
		t.Fatal("second Listen on a bound port succeeded")
	}
	if ln != nil {
		t.Errorf("failed Listen returned non-nil Listener %#v", ln)
	}
}
