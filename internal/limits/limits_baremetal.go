//go:build baremetal

// Package limits holds the sizes that decide how much memory a session takes.
// Microcontrollers get smaller ones.
package limits

// The queues are allocated in full, at about 120 bytes per sample.
const (
	BatchSize        = 2048 // as zenoh-pico
	StreamReadBuffer = 512
	OutboundQueue    = 32
	ClosureQueue     = 16
	FifoQueue        = 16
	MaxMessageSize   = 8 << 10
)
