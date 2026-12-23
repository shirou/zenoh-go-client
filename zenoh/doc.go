// Package zenoh provides a pure-Go client for the Eclipse Zenoh protocol.
//
// It mirrors the public API of eclipse-zenoh/zenoh-go (which is a cgo binding
// to zenoh-c) but is implemented natively in Go. It speaks the Zenoh 1.0
// protocol directly to a zenoh router or peer.
//
// # Scope
//
// A session is a client of a router or a peer among peers; it cannot act as
// a router. It connects over TCP, TLS, Unix domain sockets, WebSocket and UDP,
// and peers also over UDP multicast. The README lists what is not implemented.
//
// # Thread safety
//
// All exported methods on Session, Publisher, Subscriber, Queryable, Querier,
// Query, and KeyExpr are safe for concurrent use unless otherwise documented.
package zenoh
