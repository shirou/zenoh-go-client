package zenoh

import (
	"slices"
	"strings"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/scout"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

func TestProtocolsFromJSON5(t *testing.T) {
	c := Config{Protocols: []string{"tcp"}}
	mustInsert(t, &c, "transport/link/protocols", `["tls", "quic"]`)
	if !slices.Equal(c.Protocols, []string{"tls", "quic"}) {
		t.Errorf("Protocols = %q", c.Protocols)
	}
	mustInsert(t, &c, "transport/link/protocols", `null`)
	if c.Protocols != nil {
		t.Errorf("Protocols after null = %q, want nil", c.Protocols)
	}
	if err := c.InsertJSON5("transport/link/protocols", `[]`); err == nil {
		t.Error("an empty list was accepted")
	}
	c.Protocols = []string{"tls"}
	for range 20 { // the keys are applied in random order
		if err := c.InsertJSON5("transport/link", `{ protocols: null, protocol: ["tls"] }`); err == nil || c.Protocols == nil {
			t.Fatalf("failed insert: %v, Protocols = %q", err, c.Protocols)
		}
	}
	const misspelt = `{ transport: { link: { protocol: ["tls"] } } }`
	if _, err := NewConfigFromString(misspelt); err == nil || !strings.Contains(err.Error(), "transport/link/protocol:") {
		t.Errorf("misspelt key: %v, want an error that names it", err)
	}
}

func TestOpenChecksProtocols(t *testing.T) {
	const tcp, unix = "tcp/127.0.0.1:1", "unixsock-stream//nonexistent/z.sock"
	const notAllowed = "Config.Protocols does not allow tcp"
	unixOnly := []string{"unixsock-stream"}
	for _, tc := range []struct {
		name string
		cfg  Config
		want string // part of the error
	}{
		{"connect", Config{Endpoints: []string{unix, tcp}, Protocols: unixOnly}, notAllowed},
		{"group", Config{OneOfEndpoints: []EndpointGroup{{unix, tcp}}, Protocols: unixOnly}, notAllowed},
		{"listen", Config{Mode: ModePeer, ListenEndpoints: []string{tcp}, Protocols: unixOnly}, notAllowed},
		{"no usable protocol", Config{Endpoints: []string{tcp}, Protocols: []string{"vsock"}}, notAllowed},
		{"misspelt", Config{Endpoints: []string{tcp}, Protocols: []string{"tcp", "tsl"}}, `unknown protocol "tsl"`},
		{"empty", Config{Endpoints: []string{tcp}, Protocols: []string{}}, "empty list"},
		// The dial fails, so the check has passed.
		{"listen endpoint of a client", Config{Endpoints: []string{unix}, ListenEndpoints: []string{tcp}, Protocols: unixOnly}, "dial:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := tryOpen(tc.cfg)
			if err == nil {
				_ = s.Close()
				t.Fatal("Open succeeded")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Open: %v, want an error with %q", err, tc.want)
			}
		})
	}
}

// TestProtocolsLimitDiscoveredPeers: a peer connects to a node it finds only
// over the protocols it allows.
func TestProtocolsLimitDiscoveredPeers(t *testing.T) {
	tcp, ws := "tcp/"+peerListenAddr(t), "ws/"+peerListenAddr(t)
	found := mustOpen(t, Config{Mode: ModePeer, ListenEndpoints: []string{tcp, ws}, Scouting: noScouting})
	dial := func(protocol string) *Session {
		s := openPeer(t, unixEndpoint(t), Config{Protocols: []string{"unixsock-stream", protocol}})
		s.orch.DialDiscoveredPeer(scout.Hello{
			WhatAmI:  wire.WhatAmIPeer,
			ZID:      found.ZId().toWireID(),
			Locators: []string{tcp, ws},
		})
		return s
	}

	if n := countRuntimes(dial("tls")); n != 0 {
		t.Errorf("tls only: %d link(s) to a node without a tls locator, want 0", n)
	}
	s := dial("ws")
	if n := countRuntimes(s); n != 1 {
		t.Fatalf("ws only: %d link(s), want 1", n)
	}
	checkRemoteLocator(t, s, ws)
}
