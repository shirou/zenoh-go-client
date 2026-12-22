package zenoh

import (
	"sync/atomic"
	"testing"
	"time"
)

// Drop waits for the last callback, except in that callback.
func TestDropFromCallback(t *testing.T) {
	ke, err := NewKeyExpr("test/drop")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		// declare calls onCall from a callback and returns what drops the
		// callback's entity.
		declare func(s *Session, onCall func()) (drop func(), err error)
	}{
		{"closure", func(s *Session, onCall func()) (func(), error) {
			sub, err := s.DeclareSubscriber(ke, Closure[Sample]{Call: func(Sample) { onCall() }}, nil)
			if err != nil {
				return nil, err
			}
			return sub.Drop, s.Put(ke, NewZBytesFromString("x"), nil)
		}},
		{"queryable", func(s *Session, onCall func()) (func(), error) {
			qbl, err := s.DeclareQueryable(ke, func(*Query) { onCall() }, nil)
			if err != nil {
				return nil, err
			}
			_, err = s.Get(ke, nil)
			return qbl.Drop, err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, s := openMockSession(t)
			drops, returned := make(chan func(), 1), make(chan struct{})
			drop, err := c.declare(s, func() {
				(<-drops)()
				close(returned)
			})
			if err != nil {
				t.Fatal(err)
			}
			drops <- drop
			receive(t, returned, "return from Drop")
		})
		t.Run(c.name+" from outside", func(t *testing.T) {
			_, s := openMockSession(t)
			started := make(chan struct{})
			var finished atomic.Bool
			drop, err := c.declare(s, func() {
				close(started)
				time.Sleep(20 * time.Millisecond)
				finished.Store(true)
			})
			if err != nil {
				t.Fatal(err)
			}
			receive(t, started, "callback")
			drop()
			if !finished.Load() {
				t.Error("Drop returned before the callback")
			}
		})
	}
}
