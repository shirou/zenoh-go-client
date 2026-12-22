// Package mcast implements a peer on a UDP multicast group: periodic JOINs,
// the table of peers built from theirs, the outbound writer, and the
// receive loop with per-peer FRAGMENT reassembly. It does not depend on the
// session state machine; network messages go to the callbacks the caller
// supplies through Config.DispatchFor.
package mcast
