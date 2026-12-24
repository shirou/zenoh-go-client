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

// BenchmarkInboundPushKeys is BenchmarkInboundPush for messages that take
// turns in naming one of several keys, with one subscriber for all of them.
func BenchmarkInboundPushKeys(b *testing.B) {
	for _, keys := range []int{1, 100, 10 * maxRoutes} {
		b.Run(fmt.Sprintf("keys=%d", keys), func(b *testing.B) {
			s := New()
			b.Cleanup(func() { _ = s.Close() })
			ke, err := keyexpr.New("bench/**")
			if err != nil {
				b.Fatal(err)
			}
			s.RegisterSubscriber(1, ke, func(PushSample) {}, LocalityAny)
			msgs := make([][]byte, keys)
			for i := range msgs {
				msgs[i], err = codec.EncodeToBytes(&wire.Push{
					KeyExpr: wire.WireExpr{Suffix: fmt.Sprintf("bench/node%d/some/sensor/value", i)},
					Body:    &wire.PutBody{Payload: make([]byte, 64)},
				})
				if err != nil {
					b.Fatal(err)
				}
			}
			dispatch := s.networkDispatcher(wire.ZenohID{}, nil)
			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				if err := transport.DispatchReassembled(msgs[i%keys], 5, dispatch, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
