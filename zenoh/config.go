package zenoh

import (
	"fmt"
	"slices"
	"time"
)

// Config is the session configuration. Field names align with the
// corresponding Rust `DEFAULT_CONFIG.json5` key paths so that values can be
// populated programmatically or via NewConfigFromString / InsertJSON5.
type Config struct {
	// Mode selects the session role; the zero value is ModeClient.
	Mode SessionMode

	// Endpoints is the ordered list of locator strings (e.g.
	// "tcp/127.0.0.1:7447") to try when opening the session. In peer mode a
	// udp/ locator with a multicast address joins that group instead.
	Endpoints []string

	// OneOfEndpoints are groups of alternative locators, most preferred
	// first (a "oneOf" entry of connect/endpoints). In peer mode each group
	// gets a single link, to its first locator that answers; when that
	// link is lost the group is dialled again from its first locator. A
	// client has one link in any case and tries the groups' locators in
	// order after Endpoints. A udp/ locator with a multicast address joins
	// no group here and is passed over like any locator that cannot be
	// dialled. Mixing tls/ and tcp/ in a group lets the link fall back to an
	// unencrypted one.
	OneOfEndpoints []EndpointGroup

	// ListenEndpoints lists the locators on which a peer accepts
	// connections (e.g. "tcp/0.0.0.0:7447"). Ignored in client mode.
	ListenEndpoints []string

	// ZID is the local ZenohID, written as zenoh-rust prints it: a
	// non-zero hexadecimal number of at most 128 bits, most significant first
	// (see NewIdFromHex). Empty means "generate a random ID at Open time".
	ZID string

	// ReconnectInitial / ReconnectMax / ReconnectFactor control the
	// exponential backoff used when the link drops. Zero values fall
	// back to Rust-compatible defaults (1s / 4s / 2.0).
	ReconnectInitial time.Duration
	ReconnectMax     time.Duration
	ReconnectFactor  float64

	// Scouting governs the discovery of nodes. The zero value
	// selects multicast-enabled scouting on 224.0.0.224:7446 with a 3s
	// timeout, matching zenoh-rust defaults.
	Scouting ScoutingConfig

	// AutoconnectMask selects the roles of the nodes that a peer connects to
	// when it finds them by multicast scouting. Zero means WhatDefault
	// (routers and peers). Scouting.Gossip has its own setting.
	AutoconnectMask What

	// DisableAutoconnect keeps a peer from connecting to nodes it finds by
	// multicast scouting, whatever AutoconnectMask is. Others can still find
	// it and connect to it; see Scouting.DisableReplies. An empty array under
	// the JSON5 key scouting/multicast/autoconnect sets it.
	DisableAutoconnect bool

	// TLS configures tls/ endpoints, both dialed and listened on, and
	// dialed wss/ endpoints.
	TLS TLSConfig

	// Protocols lists the protocols the session may use for its links, as
	// they are written at the start of a locator: "tcp", "tls", "udp", "ws",
	// "wss", "unixsock-stream" or "serial" (transport/link/protocols). nil
	// allows all; an empty list is an error. Open fails if one of the
	// session's endpoints uses another protocol, a udp/ multicast group
	// included, and a peer dials the nodes it finds only with those listed.
	//
	// The other protocols of zenoh-rust are accepted too, so that a zenohd
	// config loads, but this client has no links for them.
	//
	// With only "tls" no link of the session is unencrypted. Scouting is not a
	// link and still uses UDP.
	Protocols []string

	// Auth configures session authentication.
	Auth AuthConfig

	// Compression enables LZ4 compression of unicast batches
	// (transport/unicast/compression/enabled). It is used on a link only
	// when the other side enables it too; zenohd leaves it off by default.
	Compression bool

	// MulticastQoS makes the multicast transport keep a separate lane for
	// each priority (transport/multicast/qos/enabled). Off by default, as
	// in zenoh-rust. Enable it on every node of the group or none: a
	// zenoh-rust peer that does not enable it ignores the nodes that do,
	// and one that does panics on messages from the nodes that do not.
	MulticastQoS bool

	// DisableKeyAliases makes Publishers and Queriers send their key in
	// full on every message instead of declaring it once and naming it by
	// a short id. For a peer or tool that mishandles
	// aliases; zenoh-rust has no such setting.
	DisableKeyAliases bool

	// Namespace is a key without wildcards under which the session keeps
	// all its keys (namespace). A Put on "a" goes out on "<namespace>/a",
	// and the session sees a sample on "<namespace>/a" as one on "a" and
	// nothing from outside the namespace. This includes queries, replies
	// and liveliness tokens. "" means none.
	Namespace string

	// TimestampCallback, if set, provides the timestamps the session adds
	// to messages with a TimestampInstrumentation, in place of the ones
	// Session.NewTimestamp returns. Receivers get the bytes from
	// TimestampStackRecord.Custom; without bytes no record is added. It is
	// called for each message on the sending or receiving goroutine, also
	// concurrently, so it must be quick and must not use the session.
	TimestampCallback func(TimestampContext) []byte `json:"-"`
}

// EndpointGroup lists alternative locators for one link, most preferred
// first. See Config.OneOfEndpoints.
type EndpointGroup []string

// SessionMode is the role a session takes.
type SessionMode uint8

const (
	// ModeClient is the default. The session connects to one router or
	// peer at a time and does not accept incoming connections.
	ModeClient SessionMode = iota
	// ModePeer accepts incoming connections, dials configured endpoints,
	// and (when scouting is enabled) auto-connects to discovered peers and
	// lets others discover it.
	ModePeer
	// ModeRouter is not implemented: Open fails with it.
	ModeRouter
)

// String implements fmt.Stringer for SessionMode.
func (m SessionMode) String() string {
	switch m {
	case ModeClient:
		return "client"
	case ModePeer:
		return "peer"
	case ModeRouter:
		return "router"
	default:
		return fmt.Sprintf("unknown(%d)", uint8(m))
	}
}

// AsWhatAmI returns the WhatAmI that other nodes see for a session of mode m.
func (m SessionMode) AsWhatAmI() WhatAmI {
	switch m {
	case ModePeer:
		return WhatAmIPeer
	case ModeRouter:
		return WhatAmIRouter
	default:
		return WhatAmIClient
	}
}

// MulticastMode selects whether Scout transmits to the multicast group.
// The zero value (MulticastAuto) enables multicast on the default group.
type MulticastMode uint8

const (
	// MulticastAuto sends to MulticastAddress (or the default group when empty).
	MulticastAuto MulticastMode = iota
	// MulticastOff does not scout MulticastAddress: Scout asks only the udp/
	// locators of Config.Endpoints, and a peer neither looks for nodes to
	// connect to nor answers those that look for it. A peer still joins the
	// groups in Config.Endpoints.
	MulticastOff
)

// ScoutingConfig is the subset of scouting settings honoured by Scout.
// Field names align with the Rust `scouting/*` config keys so the same
// configuration can be shared across implementations.
type ScoutingConfig struct {
	// MulticastMode selects whether multicast transmission is enabled.
	MulticastMode MulticastMode

	// MulticastAddress is the "host:port" UDP target (or "udp/host:port").
	// For IPv6 use the bracketed form, e.g. "[ff02::224]:7446".
	// Empty = default (224.0.0.224:7446).
	MulticastAddress string

	// MulticastInterface names the outgoing network interface (e.g. "eth0")
	// for scouting. Empty = OS default, which a peer always uses for the
	// udp/ groups in Config.Endpoints.
	MulticastInterface string

	// MulticastTTL sets the multicast hop limit. 0 = OS default (typically
	// 1, i.e. link-local only).
	MulticastTTL int

	// MulticastListen, when true, opens an additional socket bound to the
	// multicast group, which also hears the nodes that announce themselves
	// periodically. Answers to the session's own scouting arrive without
	// it, and it has no influence on DisableReplies.
	MulticastListen bool

	// DisableReplies keeps a peer from answering the scouting of other
	// nodes. By default a peer tells them its ListenEndpoints; one on 0.0.0.0
	// or [::] stands for the addresses of the host's interfaces, and a Unix
	// socket is left out. A client never answers.
	//
	// The JSON5 key scouting/multicast/listen, which in zenoh-rust turns
	// answering on and off, sets this field to its opposite as well as
	// MulticastListen.
	DisableReplies bool

	// Timeout is the overall Scout duration. 0 = default (3s).
	Timeout time.Duration

	// Gossip governs how a peer finds nodes through those it is connected to.
	Gossip GossipConfig
}

// GossipConfig is the gossip a peer takes part in (scouting/gossip). The zero
// value has it on, as in zenoh-rust. It tells the routers and peers it is
// linked to its own locators, and the peers also those of the others, and it
// connects to the nodes it hears of. So peers that share one neighbour find each
// other without multicast. A client takes no part.
type GossipConfig struct {
	// Disabled turns gossip off. A router then does not forward this peer's
	// data to its other peers; since zenoh 1.10 it does not do so in any case.
	Disabled bool

	// AutoconnectMask selects the roles of the nodes that the peer connects
	// to when it hears of them. Zero means WhatDefault (routers and peers).
	AutoconnectMask What

	// DisableAutoconnect keeps the peer from connecting to any of them. It
	// still passes on what it knows, so others can connect to it. An empty
	// array under the JSON5 key scouting/gossip/autoconnect sets it.
	DisableAutoconnect bool
}

// NewConfig returns a Config with no endpoints. Caller fills in fields as
// needed.
func NewConfig() Config { return Config{} }

// WithEndpoint returns a copy of c with endpoint appended.
func (c Config) WithEndpoint(endpoint string) Config {
	out := c
	out.Endpoints = append(append([]string(nil), c.Endpoints...), endpoint)
	return out
}

// WithOneOf returns a copy of c with a group of alternative locators, most
// preferred first, appended to OneOfEndpoints.
func (c Config) WithOneOf(locators ...string) Config {
	out := c
	out.OneOfEndpoints = append(slices.Clone(c.OneOfEndpoints), slices.Clone(locators))
	return out
}

// connectLocators returns every locator the session may dial, in the order
// a client tries them.
func (c Config) connectLocators() []string {
	out := slices.Clone(c.Endpoints)
	for _, group := range c.OneOfEndpoints {
		out = append(out, group...)
	}
	return out
}
