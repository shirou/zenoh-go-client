package handshake

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/testutil"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// testConfig returns the default config for a node with the given ZID.
func testConfig(whatAmI wire.WhatAmI, zid ...byte) Config {
	cfg := DefaultConfig()
	cfg.ZID = wire.ZenohID{Bytes: zid}
	cfg.WhatAmI = whatAmI
	return cfg
}

// outcome is what one side of a handshake returned.
type outcome struct {
	res *Result
	err error
}

// runBoth runs both sides of a handshake against each other over a pipe.
func runBoth(t *testing.T, initCfg, respCfg Config) (initiator, responder outcome) {
	t.Helper()
	a, b := testutil.NewPipeLinks(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	respCh := make(chan outcome, 1)
	go func() {
		res, err := DoResponder(ctx, b, respCfg)
		respCh <- outcome{res, err}
	}()
	res, err := DoInitiator(ctx, a, initCfg)
	return outcome{res, err}, <-respCh
}

// wantCloseReason checks that err is a CLOSE with the given reason.
func wantCloseReason(t *testing.T, side string, err error, reason uint8) {
	t.Helper()
	var ce *CloseReasonErr
	if !errors.As(err, &ce) || ce.Reason != reason {
		t.Errorf("%s err = %v (%T), want CLOSE with reason %#x", side, err, err, reason)
	}
}
