package zenoh

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/shirou/zenoh-go-client/internal/wire"
)

// Priority is the message priority class used by QoS transport lanes.
// Wire values match the zenoh-spec: 0=Control .. 5=Data (default) .. 7=Background.
type Priority uint8

const (
	PriorityControl         Priority = 0
	PriorityRealTime        Priority = 1
	PriorityInteractiveHigh Priority = 2
	PriorityInteractiveLow  Priority = 3
	PriorityDataHigh        Priority = 4
	PriorityData            Priority = 5
	PriorityDataLow         Priority = 6
	PriorityBackground      Priority = 7

	PriorityDefault = PriorityData
)

func (p Priority) String() string {
	switch p {
	case PriorityControl:
		return "Control"
	case PriorityRealTime:
		return "RealTime"
	case PriorityInteractiveHigh:
		return "InteractiveHigh"
	case PriorityInteractiveLow:
		return "InteractiveLow"
	case PriorityDataHigh:
		return "DataHigh"
	case PriorityData:
		return "Data"
	case PriorityDataLow:
		return "DataLow"
	case PriorityBackground:
		return "Background"
	default:
		return fmt.Sprintf("Priority(%d)", uint8(p))
	}
}

// IsValid reports whether the priority value fits in the 3-bit wire field (0..7).
func (p Priority) IsValid() bool { return p <= PriorityBackground }

// CongestionControl says what happens to a message when a link has no room
// for it: Drop discards it after about a millisecond, Block makes the
// sender wait. Routers on the way apply it too. It maps to the D bit of
// the QoS extension.
type CongestionControl uint8

const (
	CongestionControlDrop  CongestionControl = iota // D=0
	CongestionControlBlock                          // D=1

	CongestionControlDefault = CongestionControlDrop
)

func (c CongestionControl) String() string {
	switch c {
	case CongestionControlDrop:
		return "Drop"
	case CongestionControlBlock:
		return "Block"
	default:
		return fmt.Sprintf("CongestionControl(%d)", uint8(c))
	}
}

// Reliability selects the channel a message uses on each link. It does not
// retransmit anything: over TCP both arrive, over a lossy link such as
// UDP a receiver may skip lost best-effort messages. Independently of
// CongestionControlBlock, a best-effort message may be dropped on
// congestion.
type Reliability uint8

const (
	ReliabilityBestEffort Reliability = iota
	ReliabilityReliable

	ReliabilityDefault = ReliabilityReliable
)

func (r Reliability) String() string {
	switch r {
	case ReliabilityBestEffort:
		return "BestEffort"
	case ReliabilityReliable:
		return "Reliable"
	default:
		return fmt.Sprintf("Reliability(%d)", uint8(r))
	}
}

// WhatAmI is the node role. Wire values: 0b00=Router, 0b01=Peer, 0b10=Client.
// Only Client is fully supported in the initial implementation, but all three
// values are defined so types are ready for future work.
type WhatAmI uint8

const (
	WhatAmIRouter WhatAmI = 0b00
	WhatAmIPeer   WhatAmI = 0b01
	WhatAmIClient WhatAmI = 0b10
)

func (w WhatAmI) String() string {
	switch w {
	case WhatAmIRouter:
		return "Router"
	case WhatAmIPeer:
		return "Peer"
	case WhatAmIClient:
		return "Client"
	default:
		return fmt.Sprintf("WhatAmI(%d)", uint8(w))
	}
}

// IsValid reports whether the WhatAmI value is one of the three defined roles.
func (w WhatAmI) IsValid() bool { return w <= WhatAmIClient }

// Id is a ZenohID: a non-zero 128-bit number, carried on the wire as its
// little-endian bytes without the zero high-order bytes (1..16 bytes), as
// zenoh-rust's ZenohIdProto (an uhlc::ID) is.
// The zero-value is an empty (invalid) ID.
type Id struct {
	bytes []byte // 1..16 bytes; little-endian wire order, last byte non-zero
}

// NewIdFromBytes constructs an Id from its little-endian wire bytes
// (1..16 bytes). Zero high-order bytes are dropped, as zenoh-rust does, so
// the Id encodes the way a rust node echoes it back; an all-zero input is
// rejected. The input is copied.
func NewIdFromBytes(b []byte) (Id, error) {
	if len(b) == 0 || len(b) > 16 {
		return Id{}, fmt.Errorf("zenoh: Id length must be 1..16, got %d", len(b))
	}
	b = trimZIDBytes(b)
	if len(b) == 0 {
		return Id{}, fmt.Errorf("zenoh: Id must not be zero")
	}
	return Id{bytes: bytes.Clone(b)}, nil
}

// trimZIDBytes drops the zero high-order (trailing, in little-endian
// order) bytes of a ZenohID.
func trimZIDBytes(b []byte) []byte {
	for len(b) > 0 && b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	return b
}

// NewIdFromHex parses the hexadecimal number zenoh-rust prints for a
// ZenohID (e.g. "a1b2c3d4e5f6": most significant digit first, a non-zero
// value of at most 128 bits, so 32 digits after any leading zeros). Rust
// rejects leading zeros and upper case; they are accepted here, since they
// do not change the value.
func NewIdFromHex(s string) (Id, error) {
	if s == "" {
		return Id{}, fmt.Errorf("zenoh: Id hex is empty")
	}
	digits := strings.TrimLeft(s, "0")
	if len(digits) > 32 {
		return Id{}, fmt.Errorf("zenoh: Id hex %q exceeds 128 bits", s)
	}
	if len(digits)%2 == 1 {
		digits = "0" + digits
	}
	be, err := hex.DecodeString(digits)
	if err != nil {
		return Id{}, fmt.Errorf("zenoh: Id hex decode: %w", err)
	}
	if len(be) == 0 {
		return Id{}, fmt.Errorf("zenoh: Id must not be zero")
	}
	slices.Reverse(be)
	return Id{bytes: be}, nil
}

// String returns the Id as zenoh-rust prints it: the lowercase hex of the
// 128-bit number, most significant digit first, without leading zeros.
func (id Id) String() string {
	be := slices.Clone(id.bytes)
	slices.Reverse(be)
	return strings.TrimLeft(hex.EncodeToString(be), "0")
}

// Bytes returns a copy of the Id bytes.
func (id Id) Bytes() []byte { return bytes.Clone(id.bytes) }

// Len returns the number of bytes in the Id (1..16). Returns 0 for the zero-value.
func (id Id) Len() int { return len(id.bytes) }

// IsZero reports whether the Id is the zero-value (invalid).
func (id Id) IsZero() bool { return len(id.bytes) == 0 }

// Equal reports whether two Ids have the same bytes.
func (id Id) Equal(other Id) bool { return bytes.Equal(id.bytes, other.bytes) }

// ToWireID converts the public Id to the internal wire representation.
// Returns the zero wire.ZenohID for an empty Id. The returned ZenohID owns
// its Bytes slice (copied from the source).
//
// This is an internal-leaning helper exposed so the zenoh package itself
// (which bridges between the public API and internal/wire) does not need to
// reach into the private byte field. User code should not need it.
func (id Id) ToWireID() wire.ZenohID {
	return wire.ZenohID{Bytes: bytes.Clone(id.bytes)}
}

// IdFromWireID builds a public Id from a wire ZenohID, dropping zero
// high-order bytes as NewIdFromBytes does: a peer such as an older version
// of this client may send them, and the Id must still Equal the one built
// from its hex. A zero-length or all-zero wire ZenohID maps to the zero Id.
func IdFromWireID(z wire.ZenohID) Id {
	return Id{bytes: bytes.Clone(trimZIDBytes(z.Bytes))}
}
