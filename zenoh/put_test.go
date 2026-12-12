package zenoh

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// TestPutRejectsInvalidPriority: an out-of-range priority fails the Put
// before anything is delivered, locally or on the wire.
func TestPutRejectsInvalidPriority(t *testing.T) {
	addr := peerListenAddr(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	peer, err := Open(ctx, Config{
		Mode:            ModePeer,
		ListenEndpoints: []string{"tcp/" + addr},
		Scouting:        ScoutingConfig{MulticastMode: MulticastOff},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	s, err := Open(ctx, Config{Endpoints: []string{"tcp/" + addr}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ke, err := NewKeyExpr("demo/priority")
	if err != nil {
		t.Fatal(err)
	}
	// The peer registers the link just after the client's Open returns;
	// declaring before that races with it.
	if err := waitForCondition(2*time.Second, func() bool { return countRuntimes(peer) == 1 }); err != nil {
		t.Fatal(err)
	}
	// One subscriber on each side: the local one sees what the client
	// delivers to itself, the remote one what it sends.
	var local, remote atomic.Int32
	for _, c := range []struct {
		s *Session
		n *atomic.Int32
	}{{s, &local}, {peer, &remote}} {
		sub, err := c.s.DeclareSubscriber(ke, Closure[Sample]{Call: func(Sample) { c.n.Add(1) }})
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Drop()
	}

	bad := &PutOptions{Priority: PriorityBackground + 1, HasPriority: true}
	if err := s.Put(ke, NewZBytes([]byte("x")), bad); !errors.Is(err, ErrInvalidPriority) {
		t.Errorf("Put = %v, want ErrInvalidPriority", err)
	}
	if err := s.Delete(ke, bad); !errors.Is(err, ErrInvalidPriority) {
		t.Errorf("Delete = %v, want ErrInvalidPriority", err)
	}
	dropped := s.Stats().TxDropped
	if err := s.Put(ke, NewZBytes([]byte("x")), nil); err != nil {
		t.Fatal(err)
	}
	if err := waitForCondition(2*time.Second, func() bool { return local.Load() >= 1 && remote.Load() >= 1 }); err != nil {
		t.Fatal("subscribers missed the valid Put")
	}
	if l, r := local.Load(), remote.Load(); l != 1 || r != 1 {
		t.Errorf("local saw %d, remote saw %d samples; want only the valid Put on each", l, r)
	}
	// The valid Put, queued after the bad ones, has been delivered: had
	// they been queued too, the batcher would have dropped them by now.
	if got := s.Stats().TxDropped; got != dropped {
		t.Errorf("TxDropped went from %d to %d; rejected messages must not be queued", dropped, got)
	}
}
