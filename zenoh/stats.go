package zenoh

// Stats holds cumulative traffic counters for a session: every link it
// has had since Open, unicast and multicast, across reconnects. Counting
// starts after each link's handshake.
//
// The fields are plain counters, so they map directly onto monitoring
// systems; see the README for expvar and Prometheus examples.
type Stats struct {
	// TxBytes and TxBatches count the batches written to links, in bytes
	// as they cross the network: after compression, without the 2-byte
	// length prefix of stream transports.
	TxBytes   uint64 `json:"tx_bytes"`
	TxBatches uint64 `json:"tx_batches"`
	// RxBytes and RxBatches count the batches read from links, likewise.
	RxBytes   uint64 `json:"rx_bytes"`
	RxBatches uint64 `json:"rx_batches"`
	// TxDropped counts network messages that never reached the link:
	// those dropped by congestion (see CongestionControlDrop), those in a
	// batch whose write failed, those discarded after it, and those
	// refused by a full multicast queue. Each message queued on a link
	// counts once, here or in Priorities, except one queued in the instant
	// its link closes, which can be lost uncounted.
	TxDropped uint64 `json:"tx_dropped"`
	// Priorities holds the network-message counters of each priority,
	// indexed by Priority.
	Priorities [8]PriorityStats `json:"priorities"`
}

// PriorityStats counts the network messages of one priority: samples,
// queries, replies, and the session's own declarations. Bytes are the encoded
// messages before batching and compression. A message counts as sent
// once the batch carrying it is written to the link, and as received
// once it is handed to the session. On a link without QoS every message
// counts as Data, although subscribers still see the sample's own priority.
type PriorityStats struct {
	TxMessages uint64 `json:"tx_messages"`
	TxBytes    uint64 `json:"tx_bytes"`
	RxMessages uint64 `json:"rx_messages"`
	RxBytes    uint64 `json:"rx_bytes"`
}

// Stats returns a snapshot of the session's traffic counters. It is cheap
// enough to call on every metrics scrape. Each counter is read
// atomically, but traffic may move between reads, so totals across
// fields can be off by in-flight messages.
func (s *Session) Stats() Stats {
	snap := s.inner.Stats()
	out := Stats{
		TxBytes:   snap.TxBytes,
		TxBatches: snap.TxBatches,
		RxBytes:   snap.RxBytes,
		RxBatches: snap.RxBatches,
		TxDropped: snap.TxDropped,
	}
	for i, p := range snap.Priorities {
		out.Priorities[i] = PriorityStats{
			TxMessages: p.TxMessages,
			TxBytes:    p.TxBytes,
			RxMessages: p.RxMessages,
			RxBytes:    p.RxBytes,
		}
	}
	return out
}
