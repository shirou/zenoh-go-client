//go:build interop

package interop

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// TestGoCompressedPublisherThroughZenohd: a Go publisher with compression
// sends a payload larger than one batch through zenohd, which has
// compression enabled in docker-compose.yml. A Go subscriber with
// compression and a Python subscriber without it both receive it, so
// zenohd both read our compressed batches and wrote compressed ones we
// could read.
func TestGoCompressedPublisherThroughZenohd(t *testing.T) {
	requireZenohd(t)

	const key = "interop/compression"
	payload := bytes.Repeat([]byte(`{"temp":21.5,"unit":"C"},`), 4_000) // ~100 KB

	py := startPython(t, "python_sub.py", "--key", key, "--count", "1")
	defer py.close(t)
	py.waitFor(t, readyMarker, readyTimeout)

	open := func() *zenoh.Session {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cfg := zenoh.NewConfig().WithEndpoint(hostEndpoint)
		cfg.Compression = true
		s, err := zenoh.Open(ctx, cfg)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if info := s.LinkInfo(); info == nil || !info.CompressionEnabled {
			t.Fatalf("LinkInfo = %+v, want compression negotiated with zenohd", info)
		}
		return s
	}
	sub := open()
	defer sub.Close()
	pub := open()
	defer pub.Close()

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan []byte, 1)
	s, err := sub.DeclareSubscriber(ke, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) { got <- s.Payload().Bytes() },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Drop()

	time.Sleep(subPropagationDelay)
	if err := pub.Put(ke, zenoh.NewZBytes(payload), nil); err != nil {
		t.Fatalf("Put: %v", err)
	}
	select {
	case v := <-got:
		if !bytes.Equal(v, payload) {
			t.Errorf("Go subscriber got %d bytes, want the %d sent", len(v), len(payload))
		}
	case <-time.After(ioTimeout):
		t.Fatal("Go subscriber did not receive the Put")
	}
	rec, pyPayload := decodeRecord(t, py.readLine(t, ioTimeout))
	if rec.Key != key || !bytes.Equal(pyPayload, payload) {
		t.Errorf("python got key=%q and %d bytes, want %d", rec.Key, len(pyPayload), len(payload))
	}
	py.waitFor(t, doneMarker, ioTimeout)
}
