package zenoh

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

// These benchmarks run a client and a peer in this process, connected over
// TCP loopback, so they need no router. ns/op therefore covers both ends.

// countHandler counts samples in the goroutine that delivers them. Unlike
// the channel handlers it never drops one, however fast they come.
type countHandler struct {
	n    atomic.Int64
	want int64
	done chan struct{}
}

func (h *countHandler) Attach() (func(Sample), func(), any) {
	return func(Sample) {
		if h.n.Add(1) == h.want {
			close(h.done)
		}
	}, func() {}, nil
}

func benchPair(b *testing.B) (client, peer *Session) {
	b.Helper()
	return openClientPeer(b, "tcp/"+peerListenAddr(b), Config{}, Config{})
}

// awaitAll waits until h has all the samples of the benchmark.
func awaitAll(b *testing.B, h *countHandler) {
	b.Helper()
	select {
	case <-h.done:
	case <-time.After(30 * time.Second):
		b.Fatalf("got %d of %d samples", h.n.Load(), h.want)
	}
}

func benchThroughput(b *testing.B, size int, put func(*Session, KeyExpr, ZBytes) func() error) {
	client, peer := benchPair(b)
	h := &countHandler{want: int64(b.N), done: make(chan struct{})}
	sub, err := peer.DeclareSubscriber(mustKeyExpr(b, "bench/throughput/**"), h)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(sub.Drop)

	send := put(client, mustKeyExpr(b, "bench/throughput/some/sensor/value"), NewZBytes(make([]byte, size)))
	b.SetBytes(int64(size))
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := send(); err != nil {
			b.Fatal(err)
		}
	}
	awaitAll(b, h)
	b.StopTimer()
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "msg/s")
}

var blockOpts = PutOptions{CongestionControl: CongestionControlBlock, HasCongestion: true}

func sessionPut(s *Session, ke KeyExpr, payload ZBytes) func() error {
	return func() error { return s.Put(ke, payload, &blockOpts) }
}

func BenchmarkThroughputSessionPut(b *testing.B) {
	for _, size := range []int{8, 64, 256, 1024, 32 << 10, 1 << 20} {
		b.Run(fmt.Sprintf("size=%d", size), func(b *testing.B) { benchThroughput(b, size, sessionPut) })
	}
}

func BenchmarkThroughputPublisher(b *testing.B) {
	put := func(s *Session, ke KeyExpr, payload ZBytes) func() error {
		pub, err := s.DeclarePublisher(ke, &blockOpts)
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(pub.Drop)
		return func() error { return pub.Put(payload, nil) }
	}
	for _, size := range []int{8, 64, 256, 1024} {
		b.Run(fmt.Sprintf("size=%d", size), func(b *testing.B) { benchThroughput(b, size, put) })
	}
}

// BenchmarkRoundTrip measures the latency of a sample and of the one its
// receiver answers with.
func BenchmarkRoundTrip(b *testing.B) {
	client, peer := benchPair(b)
	ping, pong := mustKeyExpr(b, "bench/ping"), mustKeyExpr(b, "bench/pong")
	payload := NewZBytes(make([]byte, 64))
	express := blockOpts
	express.IsExpress = true

	echo, err := peer.DeclareSubscriber(ping, Closure[Sample]{Call: func(s Sample) {
		_ = peer.Put(pong, s.Payload(), &express)
	}})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(echo.Drop)
	back, err := client.DeclareSubscriber(pong, NewFifoChannel[Sample](1))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(back.Drop)
	replies := back.Handler().(<-chan Sample)

	const patience = 30 * time.Second
	timeout := time.NewTimer(patience)
	defer timeout.Stop()

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		timeout.Reset(patience)
		if err := client.Put(ping, payload, &express); err != nil {
			b.Fatal(err)
		}
		select {
		case <-replies:
		case <-timeout.C:
			b.Fatal("no answer")
		}
	}
}
