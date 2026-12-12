package session

import (
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// TestEncodeJoinQoSExtension: the JOIN carries the QoS lane-SN extension
// only when multicast QoS is enabled. A rust peer with the default
// transport/multicast/qos/enabled=false ignores a JOIN that has it.
func TestEncodeJoinQoSExtension(t *testing.T) {
	sns := wire.GenerateMulticastInitialSNs(wire.DefaultResolution)
	for _, qos := range []bool{false, true} {
		b, err := encodeJoin(MulticastConfig{
			ZID:         wire.ZenohID{Bytes: []byte{1, 2, 3, 4}},
			WhatAmI:     wire.WhatAmIPeer,
			LeaseMillis: 10000,
			Resolution:  wire.DefaultResolution,
			BatchSize:   8192,
			InitialSNs:  sns,
			QoS:         qos,
		})
		if err != nil {
			t.Fatalf("qos=%v: encodeJoin: %v", qos, err)
		}
		r := codec.NewReader(b)
		h, err := r.DecodeHeader()
		if err != nil {
			t.Fatal(err)
		}
		j, err := wire.DecodeJoin(r, h)
		if err != nil {
			t.Fatalf("qos=%v: DecodeJoin: %v", qos, err)
		}
		_, has, err := j.DecodeLaneSNs()
		if err != nil {
			t.Fatalf("qos=%v: DecodeLaneSNs: %v", qos, err)
		}
		if has != qos {
			t.Errorf("qos=%v: JOIN has QoS extension = %v", qos, has)
		}
		if j.NextSNRel != sns.Reliable[wire.QoSPriorityData] || j.NextSNBE != sns.BestEffort[wire.QoSPriorityData] {
			t.Errorf("qos=%v: next SNs = %d/%d, want the Data lane %d/%d", qos,
				j.NextSNRel, j.NextSNBE, sns.Reliable[wire.QoSPriorityData], sns.BestEffort[wire.QoSPriorityData])
		}
	}
}
