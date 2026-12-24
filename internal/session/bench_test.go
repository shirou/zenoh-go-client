package session

import (
	"fmt"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// BenchmarkInboundPush measures decoding a PUSH and handing it to the one
// subscriber that matches, among others that do not.
func BenchmarkInboundPush(b *testing.B) {
	for _, subs := range []int{1, 100} {
		b.Run(fmt.Sprintf("subs=%d", subs), func(b *testing.B) {
			s := New()
			b.Cleanup(func() { _ = s.Close() })
			delivered := 0
			for i := range subs {
				ke, err := keyexpr.New(fmt.Sprintf("bench/node%d/**", i))
				if err != nil {
					b.Fatal(err)
				}
				s.RegisterSubscriber(uint32(i+1), ke, func(PushSample) { delivered++ }, LocalityAny)
			}
			msg, err := codec.EncodeToBytes(&wire.Push{
				KeyExpr:    wire.WireExpr{Suffix: "bench/node0/some/sensor/value"},
				Extensions: wire.QoS{Priority: wire.QoSPriorityData, DontDrop: true}.AppendExt(nil),
				Body:       &wire.PutBody{Payload: make([]byte, 64)},
			})
			if err != nil {
				b.Fatal(err)
			}
			dispatch := s.networkDispatcher(wire.ZenohID{}, nil)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if err := transport.DispatchReassembled(msg, 5, dispatch, nil); err != nil {
					b.Fatal(err)
				}
			}
			if delivered != b.N {
				b.Fatalf("delivered %d of %d", delivered, b.N)
			}
		})
	}
}
