// Package transport implements the Zenoh transport layer on top of a
// physical link.Link: QoS-aware batching of network messages into
// FRAMEs, FRAGMENT splitting and reassembly, the negotiated LZ4 batch
// compression, and traffic counters.
package transport
