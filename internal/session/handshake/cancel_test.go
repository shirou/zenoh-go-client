package handshake

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/link"
	"github.com/shirou/zenoh-go-client/internal/testutil"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// silentPeer drains whatever the other side writes and never replies,
// modelling a peer that accepted the TCP connection but stalls.
func silentPeer(lnk link.Link) {
	go func() {
		buf := make([]byte, 65535)
		for {
			if _, err := lnk.ReadBatch(buf); err != nil {
				return
			}
		}
	}()
}

// returnsWithin runs fn and fails the test if it has not returned within
// d, so a regression that blocks forever fails fast instead of hanging
// until the go test timeout.
func returnsWithin(t *testing.T, d time.Duration, fn func() error) error {
	t.Helper()
	errCh := make(chan error, 1)
	go func() { errCh <- fn() }()
	select {
	case err := <-errCh:
		return err
	case <-time.After(d):
		t.Fatalf("did not return within %v", d)
		return nil
	}
}

func TestHandshakeAbortsOnDeadline(t *testing.T) {
	clientLink, serverLink := testutil.NewPipeLinks(t)
	silentPeer(serverLink)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := returnsWithin(t, 2*time.Second, func() error {
		_, err := DoInitiator(ctx, clientLink, testConfig(wire.WhatAmIClient, 0x01))
		return err
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}
