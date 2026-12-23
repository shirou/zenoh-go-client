//go:build interop && js

package interop

import (
	"strings"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// TestJSWasmOverWS runs two js/wasm sessions against zenohd over the
// host's own WebSocket. There is no reachability check to skip on: the
// net package has no real sockets here.
func TestJSWasmOverWS(t *testing.T) {
	a := zenohtest.MustOpen(t, wsEndpoint)
	defer a.Close()
	b := zenohtest.MustOpen(t, wsEndpoint)
	defer b.Close()

	ke, err := zenoh.NewKeyExpr("interop/ws/js")
	if err != nil {
		t.Fatal(err)
	}
	var log zenohtest.SampleLog
	sub, err := b.DeclareSubscriber(ke, zenoh.Closure[zenoh.Sample]{Call: log.Add})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()
	time.Sleep(zenohtest.SubPropagationDelay)

	// The second payload spans many batches and exceeds what the link lets
	// the browser buffer.
	large := strings.Repeat("x", 4<<20)
	for _, payload := range []string{"over-ws", large} {
		opts := &zenoh.PutOptions{CongestionControl: zenoh.CongestionControlBlock, HasCongestion: true}
		if err := a.Put(ke, zenoh.NewZBytesFromString(payload), opts); err != nil {
			t.Fatal(err)
		}
	}
	log.WaitCount(t, 2, 15*time.Second)
	if got := log.Snapshot(); got[0] != "over-ws" || got[1] != large {
		t.Errorf("received payloads of %d and %d bytes, want %d and %d", len(got[0]), len(got[1]), len("over-ws"), len(large))
	}
}
