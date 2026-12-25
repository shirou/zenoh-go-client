//go:build !baremetal

// Package limits holds the sizes that decide how much memory a session takes.
// Microcontrollers get smaller ones.
package limits

const (
	// BatchSize is the largest batch to offer in the handshake, and so the
	// size of the buffers that hold a received one.
	BatchSize = 65535
	// StreamReadBuffer lets one read from a stream connection fetch the
	// length prefix along with a small batch, or several.
	StreamReadBuffer = 16 << 10
	// OutboundQueue is how many messages wait for the writer of a link.
	OutboundQueue = 256
	// ClosureQueue is how many values wait for a slow Closure.
	ClosureQueue = 1024
	// FifoQueue is the capacity of a channel handler that sets none.
	FifoQueue = 256
)
