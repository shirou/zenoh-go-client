//go:build interop

package interop

import (
	"bytes"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// TestGoCompressedPublisherThroughZenohd: a Go publisher with compression
// sends a payload larger than one batch through zenohd, which has
// compression enabled in docker-compose.yml. A Go subscriber with
// compression and a Python subscriber without it both receive it, so
// zenohd both read our compressed batches and wrote compressed ones we
// could read.
func TestGoCompressedPublisherThroughZenohd(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const key = "interop/compression"
	payload := bytes.Repeat([]byte(`{"temp":21.5,"unit":"C"},`), 4_000) // ~100 KB

	py := startPython(t, "python_sub.py", "--key", key, "--count", "1")
	defer py.close(t)
	py.waitFor(t, readyMarker, readyTimeout)

	open := func() *zenoh.Session {
		t.Helper()
		s := openGoSession(t, func(c *zenoh.Config) { c.Compression = true })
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
	awaitSubscriber(t, pub, ke)
	// goOnly matches the Go subscriber but not the Python one, so that waiting
	// for a subscriber on it waits for the Go one.
	wild, err := zenoh.NewKeyExpr(key + "/**")
	if err != nil {
		t.Fatal(err)
	}
	goOnly, err := zenoh.NewKeyExpr(key + "/go")
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan []byte, 1)
	s, err := sub.DeclareSubscriber(wild, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) { got <- s.Payload().Bytes() },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Drop()

	awaitSubscriber(t, pub, goOnly)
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
