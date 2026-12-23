//go:build interop_multicast

package interop

import (
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// requireMulticastZenohd skips the test unless a SCOUT round-trip to
// the multicast group succeeds. A plain TCP probe to 127.0.0.1:7447
// can't tell zenohd-multicast (host networking, multicast reachable)
// apart from the regular interop-up zenohd (bridge networking, no
// multicast traversal) — both bind 7447 on localhost. Send a SCOUT and
// require ≥1 HELLO; on miss, point at the right Make target.
func requireMulticastZenohd(t *testing.T) {
	t.Helper()
	cfg := zenoh.NewConfig()
	cfg.Scouting.MulticastMode = zenoh.MulticastAuto
	ch, err := zenoh.Scout(cfg, zenoh.NewFifoChannel[zenoh.Hello](2), &zenoh.ScoutOptions{
		TimeoutMs: 1500,
		What:      zenoh.WhatRouter,
	})
	if err != nil {
		t.Skipf("multicast scout setup failed (run `make interop-multicast-up`): %v", err)
	}
	got := 0
	for range ch {
		got++
	}
	if got == 0 {
		t.Skip("no multicast HELLO from zenohd-multicast within 1.5s — run `make interop-multicast-up` (NOT `interop-up`); the regular zenohd is bridge-networked and can't traverse the host's multicast group")
	}
}

// TestScoutFindsZenohd broadcasts SCOUT on the default IPv4 group and expects
// at least one HELLO back from the host-networked zenohd container.
func TestScoutFindsZenohd(t *testing.T) {
	// Not requireMulticastZenohd: it relies on Scout itself, so a broken
	// Scout would skip this test.
	zenohtest.RequireZenohd(t)

	cfg := zenoh.NewConfig()
	cfg.Scouting.MulticastMode = zenoh.MulticastAuto

	ch, err := zenoh.Scout(cfg, zenoh.NewFifoChannel[zenoh.Hello](8), &zenoh.ScoutOptions{
		TimeoutMs: 3000,
		What:      zenoh.WhatRouter,
	})
	if err != nil {
		t.Fatalf("Scout: %v", err)
	}

	var got []zenoh.Hello
	for h := range ch {
		got = append(got, h)
	}
	if len(got) == 0 {
		t.Fatal("no HELLO within 3s; if zenohd runs from `make interop-up`, use `make interop-multicast-up` instead")
	}
	// Expect at least one router.
	seenRouter := false
	for _, h := range got {
		if h.WhatAmI() == zenoh.WhatAmIRouter && !h.ZId().IsZero() {
			seenRouter = true
		}
	}
	if !seenRouter {
		t.Fatalf("no Router HELLO with non-empty ZID in %v", got)
	}
}

// TestPythonPeerFindsGoPeer: a Python peer that knows no locator finds a Go
// peer by scouting, connects to it and receives its samples. With the default
// AutoconnectMask the Go peer looks for the Python one at the same time, and
// the two must still settle on a link.
func TestPythonPeerFindsGoPeer(t *testing.T) {
	requireMulticastZenohd(t)
	for _, tc := range []struct {
		name string
		mask zenoh.What
	}{
		{"only Python dials", zenoh.WhatClient},
		{"both dial", zenoh.WhatPeer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const key = "interop/scout/g2p"
			session, err := zenohtest.Open(zenoh.Config{
				Mode:            zenoh.ModePeer,
				ListenEndpoints: []string{"tcp/0.0.0.0:7463"},
				AutoconnectMask: tc.mask,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()

			sub := startPythonIn(t, multicastComposeFile, "python_peer_sub.py",
				"--key", key, "--count", "1", "--scout")
			defer sub.close(t)
			sub.waitFor(t, readyMarker, readyTimeout)
			zenohtest.Await(t, "a link to the Python peer", 10*time.Second, func() bool {
				return len(session.PeersZId()) == 1
			})
			// Long enough for a dial from the other side to interfere.
			time.Sleep(2 * time.Second)

			ke, err := zenoh.NewKeyExpr(key)
			if err != nil {
				t.Fatal(err)
			}
			if err := session.Put(ke, zenoh.NewZBytesFromString("found"), nil); err != nil {
				t.Fatal(err)
			}
			sub.waitFor(t, doneMarker, ioTimeout)
		})
	}
}
