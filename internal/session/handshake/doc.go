// Package handshake implements the unicast INIT/OPEN exchange that turns
// a freshly dialled or accepted link.Link into a Zenoh session: parameter
// negotiation (batch size, resolution, lease, QoS, compression), the
// UsrPwd authentication extension, and the initial sequence number
// derivation. It does not depend on the session state machine; callers
// pass the Result to session.Run.
package handshake
