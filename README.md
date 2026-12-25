# zenoh-go-client

A **pure-Go** client for [Eclipse Zenoh](https://zenoh.io/), speaking the Zenoh
1.0 wire protocol (version `0x09`) directly to a `zenohd` router or to other
peers — no cgo, no `zenoh-c` dependency, no external runtime.

The public API is a thin mirror of the upstream [cgo-based
`eclipse-zenoh/zenoh-go`](https://github.com/eclipse-zenoh/zenoh-go), so code
written against this library can be ported to (or from) the canonical binding
with minimal changes.

**Status: pre-1.0 / API may change.** The wire protocol is stable (Zenoh 1.0)
and interop-tested against zenohd 1.0.0 and 1.10.2 and Python `eclipse-zenoh`.

## Why pure Go?

The upstream `zenoh-go` wraps `zenoh-c` via cgo. That brings two constraints
this library removes:

- **No cgo toolchain.** `go build` works out of the box: no CMake, no
  `LD_LIBRARY_PATH`, no platform-specific shared libraries to ship with your
  binary. Fully cross-compilable with `GOOS`/`GOARCH` alone.
- **No external native library at runtime.** Single static binary; no
  version-skew between the Go package and the underlying C library.

The trade-off is scope: this library implements only what has been written
(see below), which is less than the upstream binding offers.

## Install

```sh
go get github.com/shirou/zenoh-go-client
```

Requires Go 1.26+.

## Quick start

### Publisher

```go
package main

import (
	"context"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cfg := zenoh.NewConfig().WithEndpoint("tcp/127.0.0.1:7447")
	session, _ := zenoh.Open(ctx, cfg)
	defer session.Close()

	ke, _ := zenoh.NewKeyExpr("demo/example/zenoh-go")
	pub, _ := session.DeclarePublisher(ke, nil)
	defer pub.Drop()

	_ = pub.Put(zenoh.NewZBytesFromString("hello from pure Go!"), nil)
}
```

### Subscriber

```go
ke, _ := zenoh.NewKeyExpr("demo/example/**")
sub, _ := session.DeclareSubscriber(ke, zenoh.Closure[zenoh.Sample]{
	Call: func(s zenoh.Sample) {
		fmt.Printf(">> %s %q\n", s.KeyExpr(), s.Payload().String())
	},
})
defer sub.Drop()
```

### Get / Queryable

```go
// Queryable side
qbl, _ := session.DeclareQueryable(ke, func(q *zenoh.Query) {
	_ = q.Reply(ke, zenoh.NewZBytesFromString("pong"), nil)
}, nil)
defer qbl.Drop()

// Getter side
replies, _ := session.Get(ke, &zenoh.GetOptions{
	Timeout: 2 * time.Second,
	Target:  zenoh.QueryTargetAll,
	HasTarget: true,
})
for r := range replies {
	if s, ok := r.Sample(); ok {
		fmt.Println("reply:", s.Payload().String())
	}
}
```

### Matching Listener

```go
pub, _ := session.DeclarePublisher(ke, nil)
defer pub.Drop()

listener, _ := pub.DeclareMatchingListener(zenoh.NewFifoChannel[zenoh.MatchingStatus](4))
defer listener.Drop()

for st := range listener.Handler() {
    fmt.Println("matching subscribers present:", st.Matching)
}
```

### Scout

```go
cfg := zenoh.NewConfig() // multicast on 224.0.0.224:7446 by default
ch, _ := zenoh.Scout(cfg, zenoh.NewFifoChannel[zenoh.Hello](8), &zenoh.ScoutOptions{
    TimeoutMs: 3000,
    What:      zenoh.WhatRouter | zenoh.WhatPeer,
})
for hello := range ch {
    fmt.Printf("discovered %s %s %v\n", hello.WhatAmI(), hello.ZId(), hello.Locators())
}
```

### Multicast peer (no router)

Peers that share a multicast group exchange samples without a `zenohd`; see
[Multicast peer](#multicast-peer).

```go
cfg := zenoh.Config{
    Mode:      zenoh.ModePeer,
    Endpoints: []string{"udp/224.0.0.224:7447"},
}
session, _ := zenoh.Open(ctx, cfg)
defer session.Close()
```

Runnable variants live under [`examples/`](examples/):
`z_pub`, `z_sub`, `z_get`, `z_queryable`, `z_liveliness`, `z_put`,
`z_delete`, `z_info`, `z_scout`, `z_pull`, `z_querier`, `z_storage`,
`z_get_liveliness`, `z_sub_liveliness`, `z_ping`, `z_pong`, `z_pub_thr`,
`z_sub_thr`, `z_pub_matching`.

Shorter examples, one per feature, are in the package documentation of
[zenoh](https://pkg.go.dev/github.com/shirou/zenoh-go-client/zenoh#pkg-examples) and
[zenohext](https://pkg.go.dev/github.com/shirou/zenoh-go-client/zenoh/zenohext#pkg-examples).
Most of them run as tests, without a router.

## Implemented features

### Transport

- TCP, [TLS](#tls) including mutual TLS, [Unix domain sockets](#unix-socket),
  [UDP](#udp), [serial lines](#serial) (Linux and microcontrollers) and
  [WebSocket](#websocket), for dialing and, in peer mode, for listening;
  WebSocket over TLS (`wss/`) for dialing through a proxy
- [UDP multicast](#multicast-peer) between peers
- [User/password authentication](#authentication) and
  [LZ4 compression](#compression)
- A separate lane per priority and reliability, so that urgent messages
  overtake others; `IsExpress` sends a message without waiting for a batch
- Fragmentation of large messages (up to 1 GiB on receive)
- Keepalives, and detection of a silent peer by its lease
- `Open` tries the endpoints in order
- **Automatic reconnect** with exponential backoff, configurable via
  `Config.ReconnectInitial` / `ReconnectMax` / `ReconnectFactor`. Everything
  the session has declared is declared again on the new link, and matching
  listeners report the new state
- [Traffic counters](#traffic-statistics) per priority

### Key expressions

- Canonical form validation and autocanonize (`**/**` collapse, `**/*` → `*/**`)
- `Intersects` / `Includes` (literal-only fast path)
- `$*` within a chunk (`room$*/temp`), and verbatim chunks: a chunk that
  starts with `@` is matched only by the same chunk, never by a wildcard
- `Join` / `Concat`
- **Key aliases** — a Publisher or Querier declares its key once, and its
  messages then name it by a short id. A packet capture therefore shows the
  id, not the key. `Session.DeclareKeyExpr` returns a KeyExpr with such an id
  for `Session.Put`, `Session.Delete` and `Session.Get`, which otherwise carry
  the full key, as does everything sent over multicast.
  `Config.DisableKeyAliases` turns aliases off

### Publish / Subscribe

- `Session.Put` / `PutWithContext`, `Session.Delete` / `DeleteWithContext`,
  `Publisher.Put`, `Publisher.Delete`
- `DeclareSubscriber` with `Handler[T]`:
  - `Closure[T]` — callback on a goroutine of its own, drop-on-full after
    1024 waiting samples
  - `FifoChannel[T]` — bounded channel, drop-on-full
  - `RingChannel[T]` — bounded channel, drop-oldest
- Per-emission options: encoding, priority, congestion control (`Block` / `Drop`), express,
  attachment (user metadata such as a W3C `traceparent`; read with `Sample.Attachment()`),
  reliability, timestamp (`Session.NewTimestamp`), allowed destination and source info
- Congestion control and reliability are independent, as in zenoh-rust.
  `Drop` (the default for a Put) waits about 1 ms for room in the send
  queue and then drops the message; `Block` waits as long as it takes.
  `Session.Stats` counts the drops. Reliability (default `Reliable`)
  selects the channel the message is sent on.
- `Sample` exposes the priority, congestion control and express flag it was
  sent with, its timestamp and its source info
- `SubscriberOptions.AllowedOrigin` / `PutOptions.AllowedDestination`
  (`LocalityAny` / `LocalitySessionLocal` / `LocalityRemote`)
- `TimestampInstrumentation`: see [Latency measurement](#latency-measurement)
- A `Put` also reaches matching Subscribers of its own session, once

### Encoding

- The 53 predefined encodings of zenoh-rust (`EncodingZenohBytes` /
  `EncodingTextPlain` / `EncodingApplicationJson` / …)
- `Encoding.String()` / `NewEncodingFromString()` round-trip through the
  canonical `"<prefix>;<schema>"` form (e.g. `text/plain;utf-8`); an
  unknown prefix becomes zenoh-rust's custom encoding (id 0xFFFF) and
  keeps its string. Peers that predate the custom id, such as
  zenoh-python 1.2.1, show it as `unknown(65535);<string>`;
  `EncodingZenohBytes.WithSchema("<string>")` sends the older form

### Query / Queryable

- `Session.Get` (+ `GetWithContext`) with options:
  - `Consolidation`: `Auto` (= `Latest`, the default) waits for all replies
    and delivers one per key, `Monotonic` drops replies older than one already
    delivered on the key, and `None` streams every reply as it arrives
  - `QueryTarget` (BestMatching / All / AllComplete)
  - `Budget` (max replies)
  - `Timeout` (10 s by default)
  - `Parameters` string
  - `Attachment` (read by the queryable with `Query.Attachment()`)
  - `Payload` and `Encoding` (read with `Query.Payload()` / `Query.Encoding()`)
  - `Priority`, `CongestionControl` (default `Block`) and `IsExpress`; the
    replies use the priority and congestion control of their query
  - `AcceptReplies`: a reply must be on a key that matches the query, unless
    this is `ReplyKeyExprAny`
  - `AllowedDestination`, `SourceInfo`
- A Get also reaches matching Queryables of its own session
- `DeclareQueryable` with `Complete` and `AllowedOrigin` options. It handles one
  query at a time, and each ends when the callback returns
- `DeclareQueryableWithHandler` takes a `Handler[*Query]`, for queries that are
  [answered later or in parallel](#answering-queries-later)
- `Query.Reply` / `ReplyDel` (optional reply `Attachment`) / `ReplyErr`
- A query that finds the queue of a queryable full gets an error reply
- `Session.DeclareQuerier` — for repeated Gets on one key with the same
  options

#### Answering queries later

With `DeclareQueryableWithHandler` a query stays open until `Query.Drop`, so any
goroutine can answer it:

```go
qbl, _ := session.DeclareQueryableWithHandler(ke, zenoh.NewFifoChannel[*zenoh.Query](64), nil)
defer qbl.Drop()

for range 8 { // workers
	go func() {
		for q := range qbl.Handler() {
			_ = q.Reply(q.KeyExpr(), lookUp(q.KeyExpr()), nil)
			q.Drop() // without it the querier waits until its timeout
		}
	}()
}
```

A reply fails with `ErrConnectionLost` once the link its query came on is lost,
also after a reconnect.

### Latency measurement

A message can collect timestamps on its way, to show where its latency comes
from. The sender selects the points: where it sends the message (`Send`),
each node that forwards it (`Route`), and where it reaches the receiving
session (`Receive`):

```go
session.Put(ke, payload, &zenoh.PutOptions{
	TimestampInstrumentation: zenoh.TimestampInstrumentation{Send: true, Route: true, Receive: true},
})

// in the subscriber
if stack, ok := sample.TimestampStack(); ok {
	for _, r := range stack.Records() {
		if ts, ok := r.TimeStamp(); ok {
			fmt.Println(r.Point(), ts.Id(), ts.SystemTime())
		}
	}
}
```

- `PutOptions`, `PublisherOptions`, `GetOptions`, `QuerierOptions` and the
  advanced publisher take it. A queryable reads the times with
  `Query.TimestampStack()`; its replies, error replies included, continue them,
  so `Reply.TimestampStack()` covers the whole round trip
- The clocks of the nodes must agree for the differences to mean anything
- `Config.TimestampCallback` replaces the timestamps this session adds with
  bytes of your own, which receivers read with `TimestampStackRecord.Custom()`
- The sender alone decides: a session adds its records, with its ZenohID and
  clock, to every message that asks for them
- Routers need zenoh 1.10 or later; an older one delivers the message without
  the timestamps. This client never forwards messages, so it adds no `Route`
- zenoh marks this API as unstable, so it may change

### Serialization

`zenohext.ZSerialize` and `ZDeserialize` use the serialization format shared
by the zenoh bindings, such as `z_serialize` in Python. They take numbers of
a fixed size, bools, strings, slices, arrays, maps, and types that implement
`ZSerializeable` / `ZDeserializeable`:

```go
payload, err := zenohext.ZSerialize(map[string]float64{"temp": 21.5})
values, err := zenohext.ZDeserialize[map[string]float64](payload)
```

### Advanced publisher and subscriber

Package [`zenoh/zenohext`](zenoh/zenohext/) ports the advanced publisher and
subscriber of zenoh-ext and works with those of the other bindings:

```go
pub, err := zenohext.Ext(session).DeclareAdvancedPublisher(ke, &zenohext.AdvancedPublisherOptions{
	Cache: &zenohext.AdvancedPublisherCacheOptions{MaxSamples: 100},
	SampleMissDetection: &zenohext.AdvancedPublisherSampleMissDetectionOptions{
		HeartbeatMode: zenohext.HeartbeatModePeriodic(500 * time.Millisecond),
	},
	PublisherDetection: true,
})

sub, err := zenohext.Ext(session).DeclareAdvancedSubscriber(ke, zenoh.NewFifoChannel[zenoh.Sample](256),
	&zenohext.AdvancedSubscriberOptions{
		History: &zenohext.AdvancedSubscriberHistoryOptions{DetectLatePublishers: true},
		Recovery: &zenohext.AdvancedSubscriberRecoveryOptions{
			LastSampleMissDetection: zenohext.LastSampleMissDetectionModeHeartbeat(),
		},
	})
```

- **History** — samples published before the subscriber existed, or before
  the link to a publisher came up, limited by number or age
- **Recovery** — a lost sample is fetched from the publisher's cache, and
  later ones wait for it; `DeclareSampleMissListener` reports what could not
  be recovered
- **Detection** — both sides can announce themselves with liveliness tokens
- zenoh marks this API as unstable, so it may change

### Liveliness

`Session.Liveliness()` offers:

- `DeclareToken(keyExpr, nil)` — announces that something is alive until the
  token is dropped or the session ends
- `DeclareSubscriber(keyExpr, handler, opts)` — a `Put` Sample for every
  matching token that appears and a `Delete` Sample when it is gone.
  `opts.History` also delivers the tokens that already exist. A client gets
  no `Delete` for a token that went away while its link was down
- `Get(keyExpr, opts)` / `GetWithContext` — one reply per token that is alive

### Matching Listener

- `Publisher.DeclareMatchingListener(handler)` reports whether any Subscriber
  matches: once when the existing ones are known, and then on every change
- `Querier.DeclareMatchingListener(handler)` does the same for Queryables
- `DeclareBackgroundMatchingListener(closure)` needs no `Drop`; it lasts as
  long as its Publisher or Querier
- `GetMatchingStatus()` reads the current state

### Peer mode

With `Config.Mode = ModePeer` a session dials all `Endpoints`, accepts
connections on `ListenEndpoints`, and talks to every node it is connected to.
`PeersZId` / `RoutersZId` list them.

A peer can declare and publish while nobody is connected: a `Put` then
reaches only the session's own subscribers, and peers that connect later
learn the declarations. When a peer goes away, its liveliness tokens are
reported as deleted and its subscribers and queryables stop matching.

```go
cfg := zenoh.Config{
    Mode:            zenoh.ModePeer,
    ListenEndpoints: []string{"tcp/0.0.0.0:7447"},
    Endpoints:       []string{"tcp/192.0.2.10:7447"}, // optional
}
session, _ := zenoh.Open(ctx, cfg)
```

Every entry of `Endpoints` gets its own link. For alternative ways to reach
one node, add the locators as a group with `WithOneOf` (a `oneOf` group of
`connect/endpoints`), most preferred first. The session keeps one link per
group, to the first locator that answers, and dials the group again from its
first locator when that link is lost:

```go
cfg := zenoh.NewConfig().WithOneOf("tcp/192.0.2.10:7447", "tcp/198.51.100.10:7447")
cfg.Mode = zenoh.ModePeer
session, _ := zenoh.Open(ctx, cfg)
```

A group that mixes `tls/` and `tcp/` falls back to an unencrypted link when
the TLS one fails.

By default a peer also scouts, and dials the nodes it finds whose role is in
`AutoconnectMask` (peers and routers unless set). `Config.DisableAutoconnect`
(JSON5 `scouting/multicast/autoconnect: []`) keeps it from dialing any, while
others can still find it by multicast. It answers the scouting of others with
its `ListenEndpoints`, so peers on one network connect without knowing each
other's locators. A listener on `0.0.0.0` or `[::]` is announced with the
addresses of the host's interfaces, except loopback and IPv6 link-local ones. A
Unix socket is not announced. `Config.Scouting.DisableReplies` (JSON5
`scouting/multicast/listen: false`) keeps a peer from answering, and
`Scouting.MulticastMode = MulticastOff` turns multicast scouting off
altogether. When two peers dial each other at the same time, one of the links
is kept.

#### Gossip

A peer also finds nodes through those it is connected to, without multicast.
It tells the routers and peers it is linked to its own locators, and the peers
also those of the others, and it dials the nodes it hears of. So peers that
share only a router or one other peer end up connected to each other:

```go
cfg := zenoh.Config{
    Mode:            zenoh.ModePeer,
    ListenEndpoints: []string{"tcp/0.0.0.0:7447"},
    Endpoints:       []string{"tcp/router.example:7447"},
    Scouting:        zenoh.ScoutingConfig{MulticastMode: zenoh.MulticastOff},
}
```

- `Config.Scouting.Gossip` has settings of its own, apart from those for
  multicast: `AutoconnectMask`, `DisableAutoconnect` (JSON5
  `scouting/gossip/autoconnect`) and `Disabled` (`scouting/gossip/enabled:
  false`). It is on by default, as in zenoh-rust
- Peers of one router should be able to reach each other. A zenohd 1.10 does
  not forward data between two of its peers at all, and an older one only if it
  knows from gossip that they are not connected, so not with `Disabled`. Nodes
  that cannot reach each other should be clients
- A node hears of the neighbours of its neighbours, not of nodes further
  away: `scouting/gossip/multihop` is not supported

### Multicast peer

A `udp/<group>:<port>` entry in `Endpoints` makes a peer join that multicast
group; several entries join several groups. `Put`, `Delete` and declarations
reach every other peer of the group, and `Session.MulticastPeers()` lists
them. A peer that joins later learns the declarations made before.

- Get does not work over multicast; it needs a link of its own to the other
  peer
- When only some peers of the group also have a link of their own, those
  receive each sample twice
- `Config.MulticastQoS` (`transport/multicast/qos/enabled`) gives each
  priority its own lane. It is off by default, as in zenoh-rust. Set it the
  same on every node of the group: a zenoh-rust peer without it ignores the
  nodes that have it, and one with it panics on messages from the nodes that
  do not
- Multicast is tested on Linux only

### Discovery (Scout)

`zenoh.Scout(config, handler, options)` looks for nodes over IPv4 or IPv6
multicast (group `224.0.0.224:7446` by default) and at the `udp/` entries of
`config.Endpoints`. `Config.Scouting` selects the group, the interface and the
TTL, and can also listen for nodes that announce themselves. With a `Closure`
the call blocks until the timeout; with a `FifoChannel` or `RingChannel` it
returns a channel at once and closes it on timeout.

### Configuration

`Config` can be built programmatically or loaded from JSON5:

```go
// Programmatic
cfg := zenoh.NewConfig().WithEndpoint("tcp/127.0.0.1:7447")
cfg.ZID = "deadbeef" // the hex zenoh-rust prints, most significant digit first
cfg.ReconnectInitial = 500 * time.Millisecond

// From a JSON5 file (Rust-compatible key paths)
cfg, err := zenoh.NewConfigFromFile("zenoh.json5")

// From an inline JSON5 string
cfg, err = zenoh.NewConfigFromString(`{
    mode: "client",
    connect: {
        endpoints: ["tcp/127.0.0.1:7447"],
        retry: { period_init_ms: 500, period_max_ms: 4000 },
    },
    scouting: { multicast: { enabled: false } },
}`)

// Incremental edits via the Rust-style '/' path
cfg.InsertJSON5("connect/endpoints", `["tcp/127.0.0.1:7447"]`)
cfg.InsertJSON5("scouting/multicast/ttl", `4`)
```

An entry of `connect/endpoints` is a locator or a group
`{ strategy: "oneOf", locators: [...] }`; the locators of an `allOf` group are
the same as separate entries. A client has one link in any case and tries all
locators in order.

These keys also take a value per role, of which the one for `mode` is used:
`connect/endpoints`, `connect/retry/*`, `listen/endpoints`,
`scouting/multicast/listen`, `scouting/multicast/autoconnect` and
`scouting/gossip/autoconnect`. A role that is left out gets the default. With
`InsertJSON5`, insert `mode` first.

```json5
{
  mode: "peer",
  connect: { endpoints: {
    peer: [{ strategy: "oneOf", locators: ["tcp/192.0.2.10:7447", "tcp/198.51.100.10:7447"] }],
    client: ["tcp/192.0.2.10:7447"],
  } },
  listen: { endpoints: { router: ["tcp/[::]:7447"], peer: ["tcp/[::]:0"] } },
}
```

`ZID` (JSON5 `id`) is the hexadecimal number zenoh-rust prints for a
ZenohID, most significant digit first, and `Id.String()` prints it the same
way. An all-zero ZID is rejected.

`Namespace` (JSON5 `namespace`) is a prefix for all keys of the session,
including queries and liveliness tokens: with `"site/a"`, a Put on `temp`
goes out on `site/a/temp`, and a subscriber on `**` sees only what is below
`site/a`, without that prefix.

Keys this client does not know (e.g. most of `transport/*`, `routing/*`) are
ignored, so a config file written for `zenohd` can be reused; a wrong value
type at a known key is an error. A key that no zenohd since 1.0 has is an
error in `transport/link`, `transport/link/tls` and `transport/auth/usrpwd`,
because a typo there would silently turn a protection off. `InsertJSON5` also
rejects a path it does not know.

### TLS

`tls/` endpoints work for dialing and, in peer mode, for listening.
`Config.TLS` takes the same settings as zenohd's `transport/link/tls`, so
one set of certificates serves both:

```go
cfg := zenoh.NewConfig().WithEndpoint("tls/router.example:7447")
cfg.TLS = zenoh.TLSConfig{
    RootCACertificate:  "/etc/zenoh/ca.pem",
    // Mutual TLS: present a client certificate the router trusts.
    EnableMTLS:         true,
    ConnectCertificate: "/etc/zenoh/client-cert.pem",
    ConnectPrivateKey:  "/etc/zenoh/client-key.pem",
}
```

| JSON5 key under `transport/link/tls` | `TLSConfig` field |
|---|---|
| `root_ca_certificate[_base64]` | `RootCACertificate[Base64]` |
| `listen_certificate[_base64]` / `listen_private_key[_base64]` | `ListenCertificate[Base64]` / `ListenPrivateKey[Base64]` |
| `connect_certificate[_base64]` / `connect_private_key[_base64]` | `ConnectCertificate[Base64]` / `ConnectPrivateKey[Base64]` |
| `enable_mtls` | `EnableMTLS` |
| `verify_name_on_connect` | `SkipNameVerification` (inverted, so the zero value verifies) |
| `close_link_on_expiration` | `CloseLinkOnExpiration` |

Certificates and keys are PEM, given either as a file path or as the base64
encoding of the PEM text. Without `RootCACertificate` the system roots are
used, except that an mTLS listener requires `RootCACertificate`.

`Open` reads only what the session uses: the listen pair when it listens
on `tls/`, the connect pair with `EnableMTLS`, and the root CA always.
A router's config can therefore be reused for a client that has none of
the router's key files. What is read must exist, be non-empty and parse,
or `Open` fails; it also fails when a configured `tls/` endpoint, or a
`wss/` one to connect to, lacks what that side needs. Peers found by
scouting or gossip are not known at `Open`, so a TLS problem dialing one shows up
only as a failed dial in the debug log.

Enabling TLS does not forbid plain TCP: a peer still dials `tcp/` locators
it learns through scouting or gossip. For TLS-only operation, set `Protocols`
(JSON5 `transport/link/protocols`):

```go
cfg.Protocols = []string{"tls"} // also: tcp, udp, ws, wss, unixsock-stream, serial
```

Links then use only the protocols listed. `Open` fails if an endpoint in the
config uses another one (a `udp/` multicast group counts as `udp`), and a node
that is found only at such locators is not dialed. Scouting itself still sends
and answers UDP messages, unencrypted.
zenoh-rust does not know `wss` and ignores it.

`use_public_pki`, `so_sndbuf` / `so_rcvbuf` and per-endpoint settings after `#`
in a `tls/` locator are not supported.

### Unix socket

`unixsock-stream/<path>` connects to a zenohd or peer on the same host
without going through TCP; an absolute path makes the locator start with
`unixsock-stream//`. A zenohd started with
`-l unixsock-stream//run/zenoh/zenohd.sock` is reached with:

```go
cfg := zenoh.NewConfig().WithEndpoint("unixsock-stream//run/zenoh/zenohd.sock")
```

A peer listening on a Unix socket holds a lock on `<path>.lock`, as zenohd
does, and removes both files on `Close`. If the socket file is left behind
by a process that exited without removing it, `Open` replaces it; a socket
another process still listens on, or a file that is not a socket, makes
`Open` fail. A relative path is resolved against the working directory at
`Open`. Unix socket locators learned through scouting or gossip are not
dialed, since they may belong to another host. The socket's permissions follow
the process umask, so restrict who may connect through the permissions
of the directory that holds it. The path must fit the OS limit for
socket addresses (about 100 bytes).

### UDP

`udp/host:port` with a unicast address reaches a zenohd or peer listening on
UDP, as zenohd does with `-l udp/[::]:7447`. A peer can listen too. With a
multicast address, an entry of `Endpoints` [joins a group](#multicast-peer)
instead.

```go
cfg := zenoh.NewConfig().WithEndpoint("udp/router.example:7447")
```

Nothing is retransmitted, whatever the reliability of the message. A lost
datagram takes its messages with it, and with one fragment the whole message.
That includes declarations: a subscriber whose declaration is lost receives
nothing until the session reconnects. Use UDP on networks that rarely drop
packets, or for data where a late sample is worth less than a lost one. The
reliable variant of zenoh-rust (`?rel=1`, which is QUIC) is not supported.

### Serial

`serial/<device>` reaches a zenohd or a zenoh-pico board at the other end of a
serial line, on Linux and [microcontrollers](#tinygo) only. One side listens and
the other dials. A board that dials needs no router: a peer can listen for it.

```go
cfg := zenoh.Config{
    Mode:            zenoh.ModePeer,
    ListenEndpoints: []string{"serial//dev/ttyUSB0#baudrate=115200"},
}
```

The settings after `#`, separated by `;`, are `baudrate` (9600 if left out) and
`exclusive` (`true` if left out), which keeps other programs from opening the
device. `tout` and `release_on_close` of zenoh-rust are accepted and ignored;
any other setting is an error. An absolute path makes the locator start with
`serial//`.

A listener keeps the device open between links, since opening it restarts many
boards, and opens it again after a USB adapter was unplugged.

A line carries one link at a time. Damaged frames are dropped and nothing is
retransmitted, so what applies to a lost datagram under [UDP](#udp) applies here
too. Neither end notices that the other is gone until the lease expires, unless
the other says so or dials again.

The Docker images of zenohd are built without serial support. Build zenohd with
`--features zenoh/transport_serial`.

### TinyGo

The client builds with [TinyGo](https://tinygo.org), tested with 0.45, and
talks to zenohd or a peer directly over TCP and [serial lines](#serial). TLS,
WebSocket, Unix sockets, multicast and scouting need parts of the standard
library that TinyGo lacks. `Open` fails with an error for them; a peer keeps
retrying the endpoints it connects to and only logs the failures, as with any
that it cannot reach. UDP to a single address is untested. Name the endpoint, and
in peer mode set `Scouting.MulticastMode` to `MulticastOff`.

On Linux, serial devices are opened as usual. A microcontroller has no device
files, so give its UART a name:

```go
machine.UART1.Configure(machine.UARTConfig{BaudRate: 115200, TX: machine.GPIO4, RX: machine.GPIO5})
zenoh.RegisterSerialDevice("uart1", machine.UART1)
session, err := zenoh.Open(ctx, zenoh.NewConfig().WithEndpoint("serial/uart1"))
```

The baud rate is the one given to `Configure`; settings in the locator are not
applied. Up to 230400 baud leaves a safe margin: the UART buffers of TinyGo are
small, and a frame is lost with the bytes that do not fit. Use a UART that
nothing else prints to. For TCP the program has to bring up the network driver
of the board before `Open`.

On a microcontroller batches are at most 2 KiB, as in zenoh-pico. Larger messages
cross in fragments, and received ones over 8 KiB are dropped. A `Closure`,
`FifoChannel` or `RingChannel` queues 16 values unless told otherwise. What a
full `Closure` or `FifoChannel` and the size limit drop is only reported to
`slog`, so send its output somewhere other than the serial line of zenoh, or
discard it.

A program with a subscriber, a queryable and 5 KB messages over a serial line ran
in 256 KB of RAM. Large messages need several times their size, and `Compression`
takes another 140 KB for each link.

### WebSocket

`ws/host:port` reaches a zenohd or peer listening on WebSocket, as
zenohd does with `-l ws/[::]:7450`. Each batch travels as one binary
WebSocket message, as in zenoh-link-ws, so a WebSocket-aware proxy or
load balancer can sit between the two ends. A peer can listen too:

```go
cfg := zenoh.Config{Mode: zenoh.ModePeer, ListenEndpoints: []string{"ws/0.0.0.0:7450"}}
```

The listener upgrades requests on any path and does not check the
`Origin` header, as zenohd does not. Any web page open in a browser on a
host that can reach the listener can therefore connect to it and speak
zenoh: bind it to an interface browsers cannot reach, or enable
`transport/auth/usrpwd`. zenohd before 1.10 stops its WebSocket listener
after a TCP connection that does not complete the WebSocket handshake,
such as a port check; probe it with a WebSocket client instead.

#### WebSocket over TLS

zenoh itself has no `wss` scheme. Put a TLS-terminating proxy in front of
the `ws/` listener and dial the proxy with `wss/host:port`:

```go
cfg := zenoh.NewConfig().WithEndpoint("wss/router.example:443")
cfg.TLS = zenoh.TLSConfig{RootCACertificate: "/etc/zenoh/ca.pem"} // omit for a public CA
```

The settings under [TLS](#tls) for dialing apply to the connection to the
proxy, including the client certificate with `EnableMTLS`. The proxy has to
forward WebSocket upgrades for the path `/`: a locator cannot name another
one. If the proxy drops idle connections, its timeout must be longer than
the keepalive interval. Listening on `wss/` is not supported and makes
`Open` fail.

Only the connection to the proxy is encrypted. The `ws/` listener behind it
stays plaintext, and whoever reaches it directly bypasses the proxy and its
client certificate check: bind it to loopback or a network only the proxy
can reach.

#### In a browser

Built with `GOOS=js GOARCH=wasm`, a client session connects from a web page
over the browser's own WebSocket:

```go
session, err := zenoh.Open(ctx, zenoh.NewConfig().WithEndpoint("ws/router.example:7450"))
```

- `ws` and `wss` are the only transports that work there, and only for
  dialing: a page can neither listen nor scout, so name the endpoint.
- Browsers block `ws` from pages served over https, usually except to
  localhost. Use `wss` through a proxy there.
- For `wss` the browser verifies the certificate by its own settings. Leave
  `Config.TLS` at its zero value: it does not reach the browser, but `Open`
  still checks it and fails on, for example, a file it cannot read.
- Browsers slow down the timers of a tab in the background, so keepalives
  can come too late and the router may drop the session. It reconnects by
  itself, but misses what was published in between.
- `Open` and other blocking calls must not run directly in a `js.FuncOf`
  callback, which would block the event loop they wait for. Start a goroutine.

### Authentication

`Config.Auth.UsrPwd` matches zenohd's `transport/auth/usrpwd`. A client
or peer presents `User` and `Password` to a router that requires them:

```go
cfg := zenoh.NewConfig().WithEndpoint("tcp/router.example:7447")
cfg.Auth.UsrPwd = zenoh.UsrPwdConfig{User: "alice", Password: os.Getenv("ZENOH_PASSWORD")}
```

A listening peer accepts the users in `DictionaryFile`, one
`user:password` per line, the same file zenohd reads. As in zenohd,
setting any of the three makes a listening peer require every incoming
session to authenticate. `Open` fails when only one of `User` and
`Password` is set, or when the dictionary is missing, malformed or empty.

The password is not sent: the session proves it with an HMAC over a
nonce the other side picks. The user name is sent in clear, so run
user/password authentication over `tls/` where the network is not
trusted. A router that rejects the credentials closes the session, and
`Open` returns that handshake error; a listening peer logs refused
sessions at Warn. With `User` and `Password` set, dialing a router or
peer that does not use user/password authentication fails, as it does in
zenohd. Authentication covers unicast sessions only: the multicast
transport (`udp/` multicast endpoints) carries data from any peer in the
group, so leave such endpoints out where that matters. A misspelt key
under `transport/auth/usrpwd` is an error rather than ignored. Public-key
authentication (`transport/auth/pubkey`) is not supported.

### Compression

`Config.Compression` (`transport/unicast/compression/enabled`) compresses
unicast batches with LZ4, as zenohd does, which helps on slow or metered
links carrying repetitive data such as JSON. Each side offers it in the
handshake and it is used only when both do; zenohd leaves it off by
default, so enable it on the router too:

```go
cfg := zenoh.NewConfig().WithEndpoint("tcp/router.example:7447")
cfg.Compression = true
```

`LinkInfo().CompressionEnabled` reports whether the current link negotiated it.
A batch that would not get smaller is sent as is. The multicast transport
does not compress (`transport/multicast/compression` is not supported).

### Introspection

```go
if info := session.LinkInfo(); info != nil {
    fmt.Printf("connected %s ↔ %s (peer %s, batch=%d, qos=%v)\n",
        info.LocalAddress, info.RemoteLocator,
        info.PeerZID, info.NegotiatedBatchSize, info.QoSEnabled)
}
```

`LinkInfo` is a snapshot of the current link (local/remote addresses, peer
ZID + role, negotiated batch size + resolution + leases, QoS and
compression flags). Returns
`nil` when the session is closed or mid-reconnect.

`Session.Transports` and `Session.Links` list the nodes the session is
connected to and the links used. To notice a lost link and the reconnect
after it without polling:

```go
listener, err := session.DeclareLinkEventsListener(zenoh.NewFifoChannel[zenoh.LinkEvent](16),
	&zenoh.LinkEventsListenerOptions{History: true}) // report the current link first
for ev := range listener.Handler() { // closed by Drop and by Session.Close
	up := ev.Kind() == zenoh.SampleKindPut
	fmt.Println(ev.Link().RemoteLocator, up)
}
```

`DeclareTransportEventsListener` does the same per node and also covers
multicast peers. `Transport` in the options of `Links` and
`DeclareLinkEventsListener` limits them to one node.

### Traffic statistics

`Session.Stats()` returns cumulative counters for every link the session
has had since `Open` (unicast and multicast, across reconnects):

- `TxBytes` / `TxBatches` / `RxBytes` / `RxBatches`: batches on the wire,
  in bytes after compression and without the stream length prefix
- `Priorities[p]`: network messages and their encoded bytes on each
  priority. A message counts as sent once the batch carrying it is
  written to the link, and as received once it is handed to the session
- `TxDropped`: network messages that never reached the link, because
  congestion dropped them, a write failed or the multicast queue was full

Every message queued on a link counts once, either in `Priorities[p]` or
in `TxDropped` (one queued in the instant its link closes can be lost
uncounted). On a link without QoS every message counts as `Data`, although
subscribers still see the sample's own priority. Handshake messages are not
counted. The struct has JSON tags, so it can be published with expvar as is:

```go
expvar.Publish("zenoh", expvar.Func(func() any { return session.Stats() }))
```

For Prometheus, read the counters at scrape time:

```go
prometheus.MustRegister(prometheus.NewCounterFunc(
    prometheus.CounterOpts{Name: "zenoh_tx_bytes_total", Help: "Bytes sent on zenoh links."},
    func() float64 { return float64(session.Stats().TxBytes) },
))
```

### Context / cancellation

- `Open(ctx, cfg)` — ctx bounds the dial and the handshake
- `Session.GetWithContext`, `Querier.GetWithContext` and
  `Liveliness.GetWithContext` — cancelling ctx ends the Get and closes the
  reply channel
- `Session.PutWithContext` / `DeleteWithContext` — ctx bounds the wait for
  room in the send queue
- `CancellationToken` (behind `-tags zenoh_unstable`) — the cancellation
  handle of zenoh-rust for `Session.Get`, attached with
  `(&GetOptions{}).WithCancellation(tok)`

## Not implemented

- **Queries over multicast** — Get, replies, and requests for the state of
  other peers are ignored on a multicast group
- **`CancellationToken`** on `Querier.Get` and `Liveliness.Get`
- **QUIC** and reliable UDP (`udp/…?rel=1`) transports
- **Multihop gossip** (`scouting/gossip/multihop`)
- **Public-key authentication** (`transport/auth/pubkey`)
- **Low-latency mode**
- **Router mode**

## Running the interop suite

The unit tests need nothing else: `go test -race ./...`. Neither do the
benchmarks: `go test -run '^$' -bench . ./zenoh ./internal/session`. The interop
tests run against zenohd and Python `eclipse-zenoh` in Docker:

```sh
make interop-test  # generates test certs, builds the Python image, starts zenohd
make interop-down
# ZENOHD_VERSION=<tag> make interop-test  runs against another zenohd (default 1.0.0)
```

The certificates are generated into `tests/interop/certs/` (git-ignored) when
any is missing; `make interop-certs-clean` stops zenohd and discards them. The
Unix socket test skips on Docker Desktop, which does not pass sockets through
bind mounts.

The multicast suite covers scouting in both directions and samples from a
Python peer to a Go one. It needs host networking, so it runs on Linux only:

```sh
make interop-multicast-test
make interop-multicast-down
```

`make interop-stress`, `interop-fault-test` and `interop-chain-test` run the
load, fault-injection and two-router suites, and `make interop-peer-test` the
tests between a Go and a Python peer without a router.

## Contributing

Bug reports, questions and feature requests are welcome as
[issues](https://github.com/shirou/zenoh-go-client/issues). This project does
not accept pull requests; please open an issue instead.

## License

[Apache License 2.0](LICENSE) — same as upstream Eclipse Zenoh.
