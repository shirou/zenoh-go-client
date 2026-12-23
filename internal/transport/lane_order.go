package transport

// LaneOrder checks the sequence numbers of a link that can lose, duplicate or
// reorder batches. On a stream link they are always in order.
type LaneOrder struct {
	snMask    uint64
	initialSN uint64
	last      map[LaneKey]uint64
}

// NewLaneOrder returns a LaneOrder for a peer whose lanes all start at
// initialSN. snMask is the negotiated FrameSN mask; 0 means unbounded.
func NewLaneOrder(initialSN, snMask uint64) *LaneOrder {
	return &LaneOrder{
		snMask:    normalizeSNMask(snMask),
		initialSN: initialSN,
		last:      map[LaneKey]uint64{},
	}
}

// Advance takes the sequence number of a FRAME or FRAGMENT. fresh is false for
// one that is not ahead of all earlier ones on its lane, which zenoh-rust
// drops too. gap reports that messages before it are missing.
func (o *LaneOrder) Advance(lane LaneKey, sn uint64) (fresh, gap bool) {
	last, ok := o.last[lane]
	if !ok {
		last = (o.initialSN - 1) & o.snMask
	}
	ahead := (sn - last) & o.snMask
	if ahead == 0 || ahead > o.snMask>>1 {
		return false, false
	}
	o.last[lane] = sn
	return true, ahead > 1
}
