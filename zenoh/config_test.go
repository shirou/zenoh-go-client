package zenoh

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// testdata/config/*.json5 is the source of truth for happy-path fixtures.
// Keeping the JSON in files rather than inline makes it easy to paste in
// real zenohd configs and diff them against the expected Config.
const configFixtureDir = "testdata/config"

type fixtureCase struct {
	name string
	file string
	want Config
}

func fixtureCases() []fixtureCase {
	return []fixtureCase{
		{
			name: "minimal",
			file: "minimal.json5",
			want: Config{
				Endpoints: []string{"tcp/127.0.0.1:7447"},
			},
		},
		{
			name: "full",
			file: "full.json5",
			want: Config{
				Endpoints: []string{
					"tcp/127.0.0.1:7447",
					"tcp/[::1]:7447",
					"tcp/router.example:7447",
				},
				ZID:              "0123456789abcdef",
				ReconnectInitial: 250 * time.Millisecond,
				ReconnectMax:     8 * time.Second,
				ReconnectFactor:  1.5,
				Scouting: ScoutingConfig{
					MulticastMode:      MulticastAuto,
					MulticastAddress:   "224.0.0.224:7446",
					MulticastInterface: "eth0",
					MulticastTTL:       4,
					MulticastListen:    true,
					Timeout:            2500 * time.Millisecond,
				},
			},
		},
		{
			name: "rust_compatible",
			file: "rust_compatible.json5",
			want: Config{
				Endpoints:        []string{"tcp/127.0.0.1:7447"},
				ListenEndpoints:  []string{}, // listen.endpoints: [] in the fixture
				ReconnectInitial: time.Second,
				ReconnectMax:     4 * time.Second,
				ReconnectFactor:  2.0,
				Scouting: ScoutingConfig{
					MulticastMode:    MulticastAuto,
					MulticastAddress: "224.0.0.224:7446",
					// "auto" collapses to the empty string
					MulticastInterface: "",
					MulticastTTL:       1,
					MulticastListen:    true, // the "client" entry
					Timeout:            3 * time.Second,
				},
				// mode=client, autoconnect has no "client" key → 0
			},
		},
		{
			name: "scouting_only",
			file: "scouting_only.json5",
			want: Config{
				Scouting: ScoutingConfig{
					MulticastMode:    MulticastOff,
					MulticastAddress: "[ff02::224]:7446",
					Timeout:          5 * time.Second,
				},
			},
		},
		{
			name: "comments_only",
			file: "comments_only.json5",
			want: Config{},
		},
		{
			name: "peer",
			file: "peer.json5",
			want: Config{
				Mode:            ModePeer,
				Endpoints:       []string{"tcp/192.0.2.10:7447"},
				ListenEndpoints: []string{"tcp/0.0.0.0:7447"},
				Scouting: ScoutingConfig{
					MulticastMode: MulticastAuto,
				},
				AutoconnectMask: WhatPeer | WhatRouter,
			},
		},
		{
			name: "tls",
			file: "tls.json5",
			want: Config{
				Mode:            ModePeer,
				Endpoints:       []string{"tls/router.example:7447"},
				ListenEndpoints: []string{"tls/0.0.0.0:7447"},
				TLS: TLSConfig{
					RootCACertificate:        "/etc/zenoh/ca.pem",
					ListenPrivateKey:         "/etc/zenoh/server-key.pem",
					ListenCertificate:        "/etc/zenoh/server-cert.pem",
					EnableMTLS:               true,
					ConnectCertificateBase64: "Y2VydA==",
					ConnectPrivateKeyBase64:  "a2V5",
					SkipNameVerification:     true,
					CloseLinkOnExpiration:    true,
				},
			},
		},
		{
			name: "json5_features",
			file: "json5_features.json5",
			want: Config{
				Endpoints: []string{
					"tcp/127.0.0.1:7447",
					"tcp/[::1]:7447",
				},
				ZID:              "cafe", // hex-escape decoded
				ReconnectInitial: 500 * time.Millisecond,
				ReconnectMax:     10 * time.Second,
				ReconnectFactor:  0.5,
				Scouting: ScoutingConfig{
					MulticastMode: MulticastAuto,
					// line-continuation stripped the backslash+newline
					MulticastAddress:   "224.0.0.224:7446",
					MulticastInterface: "", // "auto" → unset
					MulticastTTL:       2,
					DisableReplies:     true, // listen: false
					Timeout:            3 * time.Second,
				},
			},
		},
	}
}

func loadFixture(t *testing.T, file string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(configFixtureDir, file))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestNewConfigFixtures reads each fixture through both entry points, so
// they can't drift apart.
func TestNewConfigFixtures(t *testing.T) {
	for _, tc := range fixtureCases() {
		t.Run(tc.name, func(t *testing.T) {
			fromString, err := NewConfigFromString(loadFixture(t, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(fromString, tc.want) {
				t.Errorf("NewConfigFromString\n got: %#v\nwant: %#v", fromString, tc.want)
			}
			fromFile, err := NewConfigFromFile(filepath.Join(configFixtureDir, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(fromFile, tc.want) {
				t.Errorf("NewConfigFromFile\n got: %#v\nwant: %#v", fromFile, tc.want)
			}
		})
	}
}

func TestNewConfigFromFileMissing(t *testing.T) {
	_, err := NewConfigFromFile(filepath.Join(configFixtureDir, "does-not-exist.json5"))
	if err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestNewConfigFromStringInvalidFixtures(t *testing.T) {
	cases := []string{
		"invalid/malformed.json5",
		"invalid/bad_mode.json5",
		"invalid/wrong_type.json5",
		"invalid/non_object_root.json5",
	}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := NewConfigFromString(loadFixture(t, name))
			if err == nil {
				t.Errorf("expected error for %s", name)
			}
		})
	}
}

func TestNewConfigFromStringRejectsBadTypes(t *testing.T) {
	// Inline cases exercise the type-coercion helpers directly without a
	// fixture file per line. They complement invalid/wrong_type.json5.
	cases := map[string]string{
		"endpoints-as-string":         `{ connect: { endpoints: "not-an-array" } }`,
		"endpoint-element-non-string": `{ connect: { endpoints: [1, 2] } }`,
		"group-without-strategy":      `{ connect: { endpoints: [{ locators: ["tcp/a:1"] }] } }`,
		"group-unknown-strategy":      `{ connect: { endpoints: [{ strategy: "anyOf", locators: ["tcp/a:1"] }] } }`,
		"group-without-locators":      `{ connect: { endpoints: [{ strategy: "oneOf" }] } }`,
		"group-in-listen":             `{ listen: { endpoints: [{ strategy: "oneOf", locators: ["tcp/a:1"] }] } }`,
		"negative-period-own-role":    `{ connect: { retry: { period_init_ms: { client: -1 } } } }`,
		"unknown-role":                `{ connect: { endpoints: { peers: ["tcp/a:1"] } } }`,
		"bad-value-for-own-role":      `{ listen: { endpoints: { client: 1 } } }`,
		"bad-value-for-other-role":    `{ mode: "client", listen: { endpoints: { peer: 1 } } }`,
		"multicast-listen-as-string":  `{ scouting: { multicast: { listen: "yes" } } }`,
		"ttl-as-string":               `{ scouting: { multicast: { ttl: "nope" } } }`,
		"ttl-negative":                `{ scouting: { multicast: { ttl: -1 } } }`,
		"ttl-non-integer-float":       `{ scouting: { multicast: { ttl: 1.5 } } }`,
		"enabled-as-number":           `{ scouting: { multicast: { enabled: 1 } } }`,
		"period-init-as-string":       `{ connect: { retry: { period_init_ms: "1s" } } }`,
		"factor-as-string":            `{ connect: { retry: { period_increase_factor: "2x" } } }`,
		"scouting-as-scalar":          `{ scouting: 42 }`,
		"multicast-as-scalar":         `{ scouting: { multicast: true } }`,
		"retry-as-scalar":             `{ connect: { retry: 1000 } }`,
		"id-as-number":                `{ id: 42 }`,
		"mode-as-number":              `{ mode: 1 }`,
		"tls-as-scalar":               `{ transport: { link: { tls: true } } }`,
		"tls-ca-as-number":            `{ transport: { link: { tls: { root_ca_certificate: 1 } } } }`,
		"tls-mtls-as-string":          `{ transport: { link: { tls: { enable_mtls: "yes" } } } }`,
		"misspelt-protocols":          `{ transport: { link: { protocol: ["tls"] } } }`,
		"tls-ca-empty-string":         `{ transport: { link: { tls: { root_ca_certificate: "" } } } }`,
	}
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := NewConfigFromString(src); err == nil {
				t.Error("expected error")
			}
		})
	}
}

func TestInsertJSON5(t *testing.T) {
	// Build a full config from single InsertJSON5 calls and check that the
	// result matches the fixture-based "full" config.
	var c Config
	mustInsert(t, &c, "mode", `"client"`)
	mustInsert(t, &c, "id", `"0123456789abcdef"`)
	mustInsert(t, &c, "connect/endpoints",
		`["tcp/127.0.0.1:7447", "tcp/[::1]:7447", "tcp/router.example:7447"]`)
	mustInsert(t, &c, "connect/retry/period_init_ms", `250`)
	mustInsert(t, &c, "connect/retry/period_max_ms", `8000`)
	mustInsert(t, &c, "connect/retry/period_increase_factor", `1.5`)
	mustInsert(t, &c, "scouting/timeout", `2500`)
	mustInsert(t, &c, "scouting/multicast/enabled", `true`)
	mustInsert(t, &c, "scouting/multicast/address", `"224.0.0.224:7446"`)
	mustInsert(t, &c, "scouting/multicast/interface", `"eth0"`)
	mustInsert(t, &c, "scouting/multicast/ttl", `4`)
	mustInsert(t, &c, "scouting/multicast/listen", `true`)

	want := fixtureCases()[1].want // "full"
	if !reflect.DeepEqual(c, want) {
		t.Errorf("InsertJSON5-built config mismatch\n got: %#v\nwant: %#v", c, want)
	}
}

func TestInsertJSON5ObjectValue(t *testing.T) {
	// Writing an entire subtree at once must traverse the walker and land
	// all recognised leaves.
	var c Config
	if err := c.InsertJSON5("scouting/multicast",
		`{ enabled: false, address: "224.0.0.1:7446", ttl: 8 }`); err != nil {
		t.Fatal(err)
	}
	if c.Scouting.MulticastMode != MulticastOff {
		t.Errorf("MulticastMode = %v", c.Scouting.MulticastMode)
	}
	if c.Scouting.MulticastAddress != "224.0.0.1:7446" {
		t.Errorf("MulticastAddress = %q", c.Scouting.MulticastAddress)
	}
	if c.Scouting.MulticastTTL != 8 {
		t.Errorf("MulticastTTL = %d", c.Scouting.MulticastTTL)
	}
}

func TestInsertJSON5Errors(t *testing.T) {
	cases := map[string]struct{ path, value string }{
		"unknown-top":         {"nonsense", `1`},
		"unknown-nested-leaf": {"connect/nonsense", `true`},
		"unknown-deep-leaf":   {"connect/retry/nonsense", `1`},
		"empty-path":          {"", `1`},
		"bad-json5":           {"connect/endpoints", `[`},
		"type-mismatch":       {"connect/endpoints", `42`},
		"ignored-link-leaf":   {"transport/link/tx", `{}`},
		"unknown-tls-leaf":    {"transport/link/tls/nonsense", `true`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var cfg Config
			if err := cfg.InsertJSON5(c.path, c.value); err == nil {
				t.Errorf("expected error for path=%q value=%q", c.path, c.value)
			}
		})
	}
}

func TestInsertJSON5Repeatable(t *testing.T) {
	// Later writes overwrite earlier ones on the same key.
	var c Config
	mustInsert(t, &c, "connect/endpoints", `["tcp/a:1"]`)
	mustInsert(t, &c, "connect/endpoints", `["tcp/b:2", "tcp/c:3"]`)
	if want := []string{"tcp/b:2", "tcp/c:3"}; !reflect.DeepEqual(c.Endpoints, want) {
		t.Errorf("Endpoints = %v, want %v", c.Endpoints, want)
	}
}

func mustInsert(t *testing.T, c *Config, path, value string) {
	t.Helper()
	if err := c.InsertJSON5(path, value); err != nil {
		t.Fatalf("InsertJSON5(%q, %q): %v", path, value, err)
	}
}

// TestBoolConfigKeys checks that rust's on/off keys land in their Config
// fields in both the document and the path form.
func TestBoolConfigKeys(t *testing.T) {
	for _, tc := range []struct {
		doc, path string
		field     func(*Config) *bool
	}{
		{
			`{transport: {multicast: {qos: {enabled: true}}}}`,
			"transport/multicast/qos/enabled",
			func(c *Config) *bool { return &c.MulticastQoS },
		},
		{
			`{transport: {unicast: {compression: {enabled: true}}}}`,
			"transport/unicast/compression/enabled",
			func(c *Config) *bool { return &c.Compression },
		},
	} {
		c, err := NewConfigFromString(tc.doc)
		if err != nil {
			t.Fatal(err)
		}
		if !*tc.field(&c) {
			t.Errorf("%s=true was not applied", tc.path)
		}
		mustInsert(t, &c, tc.path, "false")
		if *tc.field(&c) {
			t.Errorf("%s=false did not turn it off", tc.path)
		}
	}
}

// TestPerRoleValues checks that each role gets its own values, and the
// defaults where the document has none for it.
func TestPerRoleValues(t *testing.T) {
	const doc = `
		connect: {
			endpoints: { peer: [{ strategy: "oneOf", locators: ["tcp/p:1", "tcp/p:3"] }], client: ["tcp/c:1"] },
			retry: {
				period_init_ms: { peer: 100, client: 200, router: -1 },
				period_max_ms: { peer: 1000, client: 2000 },
				period_increase_factor: { peer: 1.5, client: 3 },
			},
		},
		listen: { endpoints: { peer: ["tcp/p:2"], client: null } },
		scouting: { multicast: {
			listen: { peer: true, client: false },
			autoconnect: { peer: ["router"], client: [] },
		}, gossip: { enabled: false, autoconnect: { peer: [], client: ["peer"] } } },
	}`
	for mode, want := range map[string]Config{
		"peer": {
			Mode:             ModePeer,
			Endpoints:        []string{},
			OneOfEndpoints:   []EndpointGroup{{"tcp/p:1", "tcp/p:3"}},
			ListenEndpoints:  []string{"tcp/p:2"},
			ReconnectInitial: 100 * time.Millisecond,
			ReconnectMax:     time.Second,
			ReconnectFactor:  1.5,
			Scouting: ScoutingConfig{MulticastListen: true,
				Gossip: GossipConfig{Disabled: true, DisableAutoconnect: true}},
			AutoconnectMask: WhatRouter,
		},
		"client": {
			Endpoints:        []string{"tcp/c:1"},
			ReconnectInitial: 200 * time.Millisecond,
			ReconnectMax:     2 * time.Second,
			ReconnectFactor:  3,
			Scouting: ScoutingConfig{DisableReplies: true,
				Gossip: GossipConfig{Disabled: true, AutoconnectMask: WhatPeer}},
			DisableAutoconnect: true,
		},
	} {
		t.Run(mode, func(t *testing.T) {
			got, err := NewConfigFromString(`{ mode: "` + mode + `",` + doc)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("\n got: %#v\nwant: %#v", got, want)
			}
		})
	}
}

// TestPerRoleInsertReplaces checks that an object without the local role
// resets what an earlier write set, and that a rejected one changes nothing.
func TestPerRoleInsertReplaces(t *testing.T) {
	var c Config
	mustInsert(t, &c, "mode", `"peer"`)
	mustInsert(t, &c, "connect/endpoints", `[{ strategy: "oneOf", locators: ["tcp/a:1"] }, "tcp/b:1"]`)
	before := c
	if err := c.InsertJSON5("connect/endpoints", `{ peer: ["tcp/c:1"], client: 1 }`); err == nil {
		t.Error("expected an error for the client entry")
	}
	if !reflect.DeepEqual(c, before) {
		t.Errorf("a rejected write changed the config to %#v", c)
	}
	mustInsert(t, &c, "connect/endpoints", `{ client: ["tcp/c:1"] }`)
	for _, kv := range []struct{ path, own, other string }{
		{"connect/retry/period_init_ms", `100`, `{ client: 200 }`},
		{"connect/retry/period_max_ms", `100`, `{ client: 200 }`},
		{"connect/retry/period_increase_factor", `3`, `{ client: 4 }`},
		{"listen/endpoints", `["tcp/a:1"]`, `{ client: ["tcp/c:1"] }`},
		{"scouting/multicast/listen", `true`, `{ client: true }`},
		{"scouting/multicast/listen", `false`, `{ client: false }`},
		{"scouting/multicast/autoconnect", `["router"]`, `{ client: ["peer"] }`},
		{"scouting/multicast/autoconnect", `[]`, `{ client: [] }`},
		{"scouting/gossip/autoconnect", `[]`, `{ client: [] }`},
	} {
		mustInsert(t, &c, kv.path, kv.own)
		mustInsert(t, &c, kv.path, kv.other)
	}
	if want := (Config{Mode: ModePeer}); !reflect.DeepEqual(c, want) {
		t.Errorf("got %#v, want %#v", c, want)
	}
}

// TestEndpointGroups checks how groups end up in the Config of each mode.
func TestEndpointGroups(t *testing.T) {
	const doc = `connect: { endpoints: [
		{ strategy: "oneOf", locators: ["quic/a:1", "tls/a:1"] },
		"tcp/b:1",
		{ strategy: "allOf", locators: ["tcp/c:1", "tcp/c:2"] },
		{ strategy: "oneOf", locators: [] },
		{ strategy: "oneOf", locators: ["tcp/d:1", "tcp/d:2"] },
	] } }`
	for mode, want := range map[string]Config{
		"peer": {
			Mode:           ModePeer,
			Endpoints:      []string{"tcp/b:1", "tcp/c:1", "tcp/c:2"},
			OneOfEndpoints: []EndpointGroup{{"quic/a:1", "tls/a:1"}, {"tcp/d:1", "tcp/d:2"}},
		},
		"client": {
			Endpoints: []string{"quic/a:1", "tls/a:1", "tcp/b:1", "tcp/c:1", "tcp/c:2", "tcp/d:1", "tcp/d:2"},
		},
	} {
		t.Run(mode, func(t *testing.T) {
			got, err := NewConfigFromString(`{ mode: "` + mode + `",` + doc)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("\n got: %#v\nwant: %#v", got, want)
			}
		})
	}
}
