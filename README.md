# zenoh-go-client

A **pure-Go** client for [Eclipse Zenoh](https://zenoh.io/), speaking the Zenoh
1.0 wire protocol (version `0x09`) directly against a `zenohd` router — no
cgo, no `zenoh-c` dependency, no external runtime.

The public API is a thin mirror of the upstream [cgo-based
`eclipse-zenoh/zenoh-go`](https://github.com/eclipse-zenoh/zenoh-go), so code
written against this library can be ported to (or from) the canonical binding
with minimal changes.

**Status: pre-1.0 / API may change.** The wire protocol is stable (Zenoh 1.0)
and interop-tested against `eclipse/zenoh:1.0.0` + Python `eclipse-zenoh` as
the canonical counterpart.

## Why pure Go?

The upstream `zenoh-go` wraps `zenoh-c` via cgo. That brings two constraints
this library removes:

- **No cgo toolchain.** `go build` works out of the box: no CMake, no
  `LD_LIBRARY_PATH`, no platform-specific shared libraries to ship with your
  binary. Fully cross-compilable with `GOOS`/`GOARCH` alone.
- **No external native library at runtime.** Single static binary; no
  version-skew between the Go package and the underlying C library.

The trade-off is scope: this library implements only what has been written
(see below). Features parity with `zenoh-rust` lags the upstream binding.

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

A `udp/<group>:port` entry in `Endpoints` opens a multicast peer
transport: every peer JOINs the group, fans `Put` / `Delete` and
DECLARE through it, and surfaces other peers via
`Session.MulticastPeers()`. No `zenohd` required.

```go
cfg := zenoh.Config{
    Mode:      zenoh.ModePeer,
    Endpoints: []string{"udp/224.0.0.224:7447"},
}
session, _ := zenoh.Open(ctx, cfg)
defer session.Close()

// Same Pub / Sub API as above — declarations and Put traverse the
// multicast group and reach every other peer that joined it.
```

Runnable variants live under [`examples/`](examples/):
`z_pub`, `z_sub`, `z_get`, `z_queryable`, `z_liveliness`, `z_put`,
`z_delete`, `z_info`, `z_scout`, `z_pull`, `z_querier`, `z_storage`,
`z_get_liveliness`, `z_sub_liveliness`, `z_ping`, `z_pong`, `z_pub_thr`,
`z_sub_thr`, `z_pub_matching`.

## Implemented features

### Transport

- TCP unicast (client mode and peer mode)
- TLS unicast (`tls/host:port`), including mutual TLS; see the TLS section
- Unix domain sockets (`unixsock-stream//path/to/zenohd.sock`), for
  dialing and, in peer mode, for listening; see the Unix socket section
- WebSocket (`ws/host:port`), for dialing and, in peer mode, for
  listening; see the WebSocket section
- User/password authentication (zenohd's `transport/auth/usrpwd`); see
  the Authentication section
- LZ4 batch compression on unicast links (`transport/unicast/compression`);
  see the Compression section
- Cumulative traffic counters (`Session.Stats`), per priority, for expvar
  or Prometheus; see the Traffic statistics section
- INIT / OPEN 4-message handshake (initiator and responder)
- Session lease + KEEPALIVE ticker
- Lease watchdog (detects silent peer)
- 16 QoS lanes (8 priorities × reliable / best-effort)
- QoS extension on FRAME (priority, `D` / `E` bits)
- FRAGMENT send + receive (1 GiB reassembly cap)
- Batching with express bypass (`E` flag)
- CLOSE with reason codes, surfaced as typed errors (including `CONNECTION_TO_SELF`)
- SHAKE128 deterministic initial sequence number
- Multi-endpoint failover during `Open`
- **Automatic reconnect** with exponential backoff, configurable via
  `Config.ReconnectInitial` / `ReconnectMax` / `ReconnectFactor`
  - On reconnect, every live `Subscriber` / `Queryable` / `Publisher` /
    `Querier` / `LivelinessToken` / liveliness subscriber is re-declared
    on the fresh link — user code does not need to retry. Matching
    listeners attached to a `Publisher` or `Querier` survive the reset
    and re-receive the fresh snapshot (see the Matching Listener section).

### Key expressions

- Canonical form validation and autocanonize (`**/**` collapse, `**/*` → `*/**`)
- `Intersects` / `Includes` (literal-only fast path)
- `$*` within a chunk (`room$*/temp`), and verbatim chunks: a chunk that
  starts with `@` is matched only by the same chunk, never by a wildcard
- `Join` / `Concat`
- **Key aliases (`D_KEYEXPR`)** — a Publisher or Querier declares its key
  once, as zenoh-rust does, and each PUSH or REQUEST then names it by a
  short id instead of the full string. Publishers and Queriers on the
  same key share one id, released (`U_KEYEXPR`) when the last is
  dropped. Ids are used on unicast links only, once the link has the
  declaration; multicast and a link still being caught up after
  reconnect get the full key. `Session.Put` and `Session.Get` always
  send the full key. Inbound aliases are resolved per link (or per
  multicast peer), in the sender's mapping or, when zenohd names a key
  we declared, in ours. A packet capture therefore shows such messages
  with the id, not the key. `Config.DisableKeyAliases` turns this off,
  so every message carries the full key.

### Publish / Subscribe

- `Session.Put` / `PutWithContext`, `Session.Delete` / `DeleteWithContext`,
  `Publisher.Put`, `Publisher.Delete`
- `DeclareSubscriber` with `Handler[T]`:
  - `Closure[T]` — dedicated dispatcher goroutine per subscriber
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
- **Self-delivery** — A `Put` reaches matching Subscribers in the same
  Session via local dispatch (matching zenoh-rust's default
  `Locality::Any`). The wire round-trip through the router is
  suppressed by zenohd's `egress_filter`, so each subscriber sees
  exactly one delivery.

### Encoding

- Full upstream catalogue of 53 predefined encodings — IDs mirror
  zenoh-rust so the wire representation is identical
  (`EncodingZenohBytes` / `EncodingTextPlain` / `EncodingApplicationJson` /
  `EncodingImagePng` / `EncodingVideoH264` / …)
- `Encoding.String()` / `NewEncodingFromString()` round-trip through the
  canonical `"<prefix>;<schema>"` form (e.g. `text/plain;utf-8`); an
  unknown prefix becomes zenoh-rust's custom encoding (id 0xFFFF) and
  keeps its string. Peers that predate the custom id, such as
  zenoh-python 1.2.1, show it as `unknown(65535);<string>`;
  `EncodingZenohBytes.WithSchema("<string>")` sends the older form

### Query / Queryable

- `Session.Get` (+ `GetWithContext`) with options:
  - `ConsolidationMode` (Auto / None / Monotonic / Latest) — **applied
    client-side** in the translator:
    - `None` streams every reply in arrival order
    - `Monotonic` drops replies whose timestamp ≤ the per-key high-water mark
    - `Latest` / `Auto` (default) buffers every reply and emits at most one
      per key at `RESPONSE_FINAL`, picking the newest timestamp; error
      replies are flushed first, then data replies in first-arrival order
  - **Default changed** from "stream every reply" to `Auto` (= Latest).
    Callers that want the old streaming behaviour must set
    `HasConsolidation: true, Consolidation: ConsolidationNone`.
  - `QueryTarget` (BestMatching / All / AllComplete)
  - `Budget` (max replies)
  - `Timeout` (deadline, enforced client-side *and* advertised on the wire)
  - `Parameters` string
  - `Attachment` (read by the queryable with `Query.Attachment()`)
  - `Payload` and `Encoding` (read with `Query.Payload()` / `Query.Encoding()`)
  - `Priority`, `CongestionControl` (default `Block`) and `IsExpress`; the
    replies use the priority and congestion control of their query
  - `AcceptReplies`: a reply must be on a key that matches the query, unless
    this is `ReplyKeyExprAny`
  - `AllowedDestination`, `SourceInfo`
- A Get also reaches matching Queryables of its own session
- `DeclareQueryable` with `Complete` and `AllowedOrigin` options
- `Query.Reply` / `ReplyDel` (optional reply `Attachment`) / `ReplyErr`;
  `RESPONSE_FINAL` auto-emitted
- `Session.DeclareQuerier` — emits `INTEREST[Mode=CurrentFuture, Q=1,
  restricted=keyExpr]` so the router tracks matching queryables; successive
  `Querier.Get` / `Querier.GetWithContext` inherit the querier's defaults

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

- `Session.Liveliness().DeclareToken(keyExpr, nil)` → `LivelinessToken` —
  own-side presence marker, auto-replayed on reconnect
- `Session.Liveliness().DeclareSubscriber(keyExpr, handler, opts)` — emits
  `INTEREST[Mode=Future|CurrentFuture, K+T, restricted=keyExpr]`. A token
  arrives as a `Put` Sample the first time it is seen, and as a `Delete`
  Sample when undeclared. `opts.History=true` also delivers the tokens
  alive at declare time; without it the subscriber sees only later
  changes. Auto-replayed on reconnect.
- `Session.Liveliness().Get(keyExpr, opts)` (+ `GetWithContext`) — emits
  `INTEREST[Mode=Current, K+T, restricted=keyExpr]`. Returns a reply
  channel that yields one `Put` Sample per currently-alive matching
  token, then closes when the router sends `DeclareFinal`.
- Receive-side `D_KEYEXPR` alias resolution lands alongside the
  Liveliness Subscriber path (zenohd uses scoped expressions when
  forwarding D_TOKEN, so this is required for interop).

### Matching Listener

- `Publisher.DeclareMatchingListener(handler)` — fires when the set of
  matching Subscribers transitions between empty and non-empty. Emits
  `INTEREST[Mode=CurrentFuture, K+S, restricted=keyExpr]` on declare
  and `INTEREST[Final]` on Drop. The first delivery arrives when the
  router's initial snapshot completes (`DeclareFinal`), reflecting the
  current count; subsequent deliveries fire only on 0↔1 transitions.
- `Querier.DeclareMatchingListener(handler)` — same semantics over
  matching Queryables.
- `DeclareBackgroundMatchingListener(Closure)` for fire-and-forget use.
- `GetMatchingStatus()` reads the current flag synchronously.
- Auto-replayed on reconnect: matching counts reset, INTEREST is
  re-emitted, and listeners re-receive the fresh snapshot.

### Peer mode

Set `Config.Mode = ModePeer` to bring up a session that both dials
configured `Endpoints` and accepts incoming connections on
`ListenEndpoints`. Each established peer becomes its own Runtime in
the session-wide registry; declarations made via the Session fan out
to every peer, and `PeersZId` / `RoutersZId` enumerate the live set.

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

When `Scouting.MulticastMode == MulticastAuto` (the default) and the
session is in peer mode, scout is started in the background and
auto-dials any HELLO whose role matches `AutoconnectMask` (default
`WhatPeer | WhatRouter`). Simultaneous mutual dials converge to one
canonical link per pair via a deterministic ZenohID-lex tiebreak.

### Multicast peer

Adding a `udp/<group>:port` entry to `Endpoints` opens a multicast
peer transport that JOINs every `lease/4`, fans PUSH and DECLARE
through the group, and reassembles FRAGMENTed messages per peer.
Peers visible on the group surface through `Session.MulticastPeers()`.

```go
cfg := zenoh.Config{
    Mode:      zenoh.ModePeer,
    Endpoints: []string{"udp/224.0.0.224:7447"},
}
```

Per-priority lanes on the group are off by default, as in zenoh-rust;
`Config.MulticastQoS` (`transport/multicast/qos/enabled`) turns them on.
Set it the same on every node of the group. A zenoh-rust peer without it
ignores JOINs that carry QoS, and one with it panics on FRAMEs from a
peer without it. Earlier versions of this client always sent QoS, so a
zenoh-rust peer configured with `transport/multicast/qos/enabled: true`
to talk to them needs either that setting removed or
`Config.MulticastQoS = true` here.

What works end-to-end:

- **Pub/sub propagation** — `Put` / `Delete` on one peer reach matching
  Subscribers on every other peer in the group.
- **DECLARE flooding** — `D_SUBSCRIBER` / `D_QUERYABLE` / `D_TOKEN` and
  the corresponding undeclares traverse the multicast group; on JOIN of
  a freshly-discovered peer we re-flood our local declarations so the
  new peer catches up without waiting for explicit re-declaration.
- **Per-(peer, entity_id) matching dedup** — multicast's repeated
  declaration floods don't inflate `MatchingListener` counters; the
  registry mirrors zenoh-rust's broker face accounting.
- **Hybrid unicast + multicast deployments** — `enqueueNetwork` adds a
  prefer-unicast skip so a peer reachable via both transports doesn't
  receive duplicates; mixed-reachability groups (some peers
  unicast-only, some multicast-only) still work, with a known caveat
  that the unicast-reachable subset can see one duplicate per send.

What's deferred (REQUEST / RESPONSE on multicast, INTEREST replay over
the group, multi-group per session, IPv6 SSM) is tracked under
[Future work](#future-work).

Multicast is exercised on Linux. Windows / macOS multicast routing
varies by host configuration; use at your own risk.

### Discovery (Scout)

- `zenoh.Scout(config, handler, options)` — UDP SCOUT / HELLO over
  IPv4 or IPv6 multicast (default group `224.0.0.224:7446`). Supports
  unicast targets from `config.Endpoints` (entries beginning with
  `udp/`), outgoing-interface selection, TTL override, and an optional
  listen socket for observing passive HELLO advertisements.
- Background vs foreground is chosen by handler kind: `Closure` blocks,
  `FifoChannel` / `RingChannel` return a channel immediately and close
  it on timeout.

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
cfg, err := zenoh.NewConfigFromString(`{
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
`scouting/multicast/listen` and `scouting/multicast/autoconnect`. A role that
is left out gets the default. With `InsertJSON5`, insert `mode` first.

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
way. Earlier versions of this client read and printed the hex in wire-byte
order, so a pinned ZID now puts the reversed bytes on the wire. To keep the
old wire bytes, reverse the hex string byte by byte (`"deadbeef"` becomes
`"efbeadde"`). That cannot keep trailing zero bytes, which zenoh-rust drops
from every ZenohID (`"1200"`, wire `12 00`, can only become wire `12`), and
an all-zero ZID is now rejected and needs a new value.

`Namespace` (JSON5 `namespace`) is a prefix for all keys of the session,
including queries and liveliness tokens: with `"site/a"`, a Put on `temp`
goes out on `site/a/temp`, and a subscriber on `**` sees only what is below
`site/a`, without that prefix.

JSON5 features supported: `//` and `/* */` comments, single-quoted strings,
trailing commas, unquoted identifier keys, hex integer literals. Keys the
pure-Go client does not yet understand (e.g. most of `transport/*`, `routing/*`) are
silently ignored so a config file aimed at `zenohd` can be reused verbatim;
a wrong value type at a recognised key surfaces as an error.

A `\xHH` or `\uHHHH` escape in a string is the character with that code
point, as JSON5 defines it (`"\xe9"` is `é`). Earlier versions wrote a
`\xHH` above `\x7F` as a single raw byte, so a string that spelled UTF-8
bytes with them (`"\xc3\xa9"`) now reads as `Ã©`; write the character
itself or `\u00e9` instead, which both versions read the same way.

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
or `Open` fails; it also fails when a configured `tls/` connect or listen
endpoint lacks what that side needs. Peers found by scouting are not known at `Open`, so
a TLS problem dialing one shows up only as a failed dial in the debug log.

Enabling TLS does not forbid plain TCP: a peer still dials `tcp/` locators
it learns through scouting. For TLS-only operation, turn scouting off
(`MulticastMode: MulticastOff`) and list only `tls/` endpoints;
`transport/link/protocols` is not supported. `use_public_pki`,
`so_sndbuf` / `so_rcvbuf` and per-endpoint settings after `#` in a
locator are not supported either.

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
`Open`. Unix socket locators learned through scouting are not dialed,
since the HELLO may come from another host. The socket's permissions follow
the process umask, so restrict who may connect through the permissions
of the directory that holds it. The path must fit the OS limit for
socket addresses (about 100 bytes).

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
`transport/auth/usrpwd`. zenoh has no `wss` scheme: put a
TLS-terminating proxy in front of the listener for encryption. zenohd
before 1.10 stops its WebSocket listener after a TCP connection that does
not complete the WebSocket handshake, such as a port check; probe it with
a WebSocket client instead.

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
under `transport/auth/usrpwd` is an error rather than ignored. Versions
of this client without authentication ignore these settings, so a
listening peer rolled back to one accepts every session. Public-key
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
- `TxDropped`: network messages queued for sending that never reached the
  link, because a write failed or the multicast queue was full

Every message queued on a link counts once, either in `Priorities[p]` or
in `TxDropped` (one queued in the instant its link closes can be lost
uncounted). On a link without QoS every message travels on the `Data`
lanes and counts as `Data`; a PUSH still carries its own priority to the
subscriber. Handshake messages are not counted. The struct has JSON tags, so it can be
published with expvar as is:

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

- `Open(ctx, cfg)` — ctx bounds the dial + handshake
- `Session.GetWithContext(ctx, keyExpr, opts)` — ctx cancel closes the reply
  channel promptly; combined with `opts.Timeout` for hard deadlines
- `Session.PutWithContext` / `DeleteWithContext` / `Querier.GetWithContext`
  for symmetric ctx support on every blocking user-facing call
- `CancellationToken` (behind `-tags zenoh_unstable`) — zenoh-rust-style
  cancellation handle. Attach via
  `opts := (&GetOptions{}).WithCancellation(tok)`; `tok.Cancel()` aborts the
  Get whether or not the caller holds the ctx

### Testing

- 100% green under `go test -race -count=1 ./...`
- `go.uber.org/goleak` — zero goroutine leak on `Session.Close`
- Fuzz tests for every wire decoder (INIT / OPEN / FRAME / FRAGMENT / PUSH /
  REQUEST / RESPONSE / DECLARE / INTEREST / SCOUT / HELLO / VLE)
- Integration tests under [`tests/interop/`](tests/interop/) using
  `docker-compose` + `eclipse/zenoh:1.0.0` + Python `eclipse-zenoh==1.2.1` as
  the canonical counterpart — covers both directions (Go ↔ Py) for pub/sub,
  get/queryable, liveliness tokens, and Python-token → Go-liveliness-subscriber,
  and Go over mutual TLS, a Unix socket and user/password authentication
  against zenohd's listeners. The advanced publisher and subscriber are
  checked against `eclipse-zenoh==1.10.2`.

## Future work

Not yet implemented, in rough priority order:

- **Scout enhancements** — IPv6 fully but `MulticastInterface` / TTL
  exercised only on IPv4; periodic-advertisement emitter not yet ported
  (we only listen for them when `MulticastListen` is set)
- **`Session.DeclareKeyExpr`** — Publishers and Queriers alias their key
  automatically; a public call would let `Session.Put`, Subscribers and
  Queryables use an alias too
- **`CancellationToken` wiring on other operations** — currently only
  `GetOptions.WithCancellation` accepts one; extend to liveliness Get /
  Querier Get for symmetry with zenoh-rust
- **QUIC**, **Serial** transports
  (dialer stubs are already registered; they return scheme-not-supported
  errors until a real implementation lands)
- **Public-key authentication** (`transport/auth/pubkey`)
- **LowLatency mode** (INIT extension 0x5)
- **REQUEST / RESPONSE over multicast** — pub/sub and DECLARE work over
  the multicast group, but Get / Queryable replies are dropped on the
  multicast receive path (queries are typically routed via unicast peer
  links in zenoh-rust)
- **INTEREST replay over multicast** — `OnPeerJoin` re-floods our local
  DECLAREs to a freshly-discovered peer, but Publisher / Querier
  INTEREST registrations are not yet replayed the same way
- **Receiver-side dedup for hybrid unicast+multicast** — when some
  group members are reachable via unicast and others only via
  multicast, the unicast-reachable subset can see one duplicate per
  send. A `(srcZID, KeyExpr, Timestamp)` LRU on the receive path
  closes this when Timestamp is set.
- **Patch ≥ 1 wire features** (`BlockFirst`, FRAGMENT First/Drop markers)
- Benchmark suite
- Router-side entity-level ACL support

## Running the interop suite

```sh
make interop-up    # generate test certs, build the Python test image + start zenohd
make interop-test  # go test -race -tags interop ./tests/interop/...
make interop-down
# ZENOHD_VERSION=<tag> make interop-test  runs against another zenohd
# (default 1.0.0; interop-test re-runs interop-up, so set it on that command)
```

zenohd also listens on `tls/127.0.0.1:7448` with mutual TLS. Its CA,
server and client certificates are generated into `tests/interop/certs/`
(git-ignored) when any of them is missing; `make interop-certs-clean` stops
zenohd and discards them. It also listens on the Unix socket
`tests/interop/sock/zenohd.sock` through a bind mount; Docker Desktop does
not pass Unix sockets through bind mounts, so that test skips there.
zenohd offers compression to every client, but only clients that enable
it use it.

A second router, `zenohd-auth` on `tcp/127.0.0.1:7449`, requires the
user/password in `tests/interop/auth/usrpwd.txt`.

The multicast suite uses a host-networked zenohd plus a host-networked
Python sidecar (Linux only) so multicast traffic reaches both the Go
process running on the host and the Python peer in the container. It
covers Scout / HELLO discovery and Go ↔ Python pub/sub over a
multicast group:

```sh
make interop-multicast-up
make interop-multicast-test
make interop-multicast-down
```

Run the wrong harness (`interop-up` instead of `interop-multicast-up`)
and the tests `t.Skip` with a clear message — they probe the multicast
group with a SCOUT before declaring the harness ready, so a bridge-
networked zenohd doesn't trick them into running.

## License

[Apache License 2.0](LICENSE) — same as upstream Eclipse Zenoh.
