package zenoh

import (
	"bytes"
	"log/slog"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
)

// Handler is the callback contract for subscriber (and queryable/get) receivers.
//
// Attach returns a deliver function that the session calls for every
// value, a drop function that it calls when the receiver is undeclared, and
// a handle value exposed to the user (typically a receive-only channel; nil
// for pure callback handlers). deliver must not block, since it holds up
// everything else the session receives.
type Handler[T any] interface {
	Attach() (deliver func(T), drop func(), handle any)
}

// Closure wraps a user callback. Call is invoked for each delivered value
// one at a time in a goroutine of its own, so a slow callback does not hold up
// the session. When it falls 1024 values behind, new ones are dropped. A
// panic in Call is recovered and logged. Drop (optional) runs after the last
// Call.
//
// Undeclaring the receiver waits for the last Call to return, so that none
// runs afterwards. A Call that undeclares its own receiver does not wait:
// the values still queued are delivered after it returns. Undeclaring again
// returns at once, even while the first time still waits.
type Closure[T any] struct {
	Call func(T)
	Drop func()
}

const closureQueue = 1024

// Attach implements Handler. Its handle is nil.
func (c Closure[T]) Attach() (func(T), func(), any) {
	deliver, drop := c.attach(closureQueue, discard[T])
	return deliver, drop, nil
}

// attach is Attach with the capacity of the queue in front of Call, and with
// a function that is given every value the full queue has no room for.
func (c Closure[T]) attach(capacity int, onOverflow func(T)) (deliver func(T), drop func()) {
	ch := make(chan T, capacity)
	wait := goDispatcher(func() {
		for v := range ch {
			callSafe(c.Call, v)
		}
		if c.Drop != nil {
			callSafe(func(struct{}) { c.Drop() }, struct{}{})
		}
	})

	deliver = func(v T) {
		// Non-blocking send: if the dispatcher is behind, drop rather
		// than stall the inbound reader (which would starve other subs).
		select {
		case ch <- v:
		default:
			slog.Default().Warn("zenoh: closure handler queue full, dropping value")
			onOverflow(v)
		}
	}
	drop = func() {
		close(ch)
		wait()
	}
	return deliver, drop
}

// FifoChannel is a bounded channel-backed handler. Callers read from the
// channel returned by Attach's handle. When the channel is full, further
// values are dropped.
type FifoChannel[T any] struct {
	Capacity int
}

// NewFifoChannel returns a FifoChannel with the given capacity.
func NewFifoChannel[T any](capacity int) FifoChannel[T] { return FifoChannel[T]{Capacity: capacity} }

// Attach implements Handler. Its handle is the channel (<-chan T).
func (f FifoChannel[T]) Attach() (func(T), func(), any) { return f.attach(discard[T]) }

// attach is Attach with a function that is given every dropped value.
func (f FifoChannel[T]) attach(onOverflow func(T)) (func(T), func(), any) {
	cap := f.Capacity
	if cap <= 0 {
		cap = 256
	}
	ch := make(chan T, cap)
	deliver := func(v T) {
		select {
		case ch <- v:
		default:
			slog.Default().Warn("zenoh: fifo handler full, dropping value")
			onOverflow(v)
		}
	}
	drop := func() { close(ch) }
	// Expose the channel as <-chan T so callers cannot close or send to it.
	var handle <-chan T = ch
	return deliver, drop, handle
}

// RingChannel is a ring-buffer-backed handler. When full, the oldest
// pending value is dropped so the newest always makes it through.
type RingChannel[T any] struct {
	Capacity int
}

// NewRingChannel returns a RingChannel with the given capacity.
func NewRingChannel[T any](capacity int) RingChannel[T] { return RingChannel[T]{Capacity: capacity} }

// Attach implements Handler. Its handle is the channel (<-chan T).
func (r RingChannel[T]) Attach() (func(T), func(), any) { return r.attach(discard[T]) }

// attach is Attach with a function that is given every dropped value.
func (r RingChannel[T]) attach(onOverflow func(T)) (func(T), func(), any) {
	cap := r.Capacity
	if cap <= 0 {
		cap = 256
	}
	ch := make(chan T, cap)
	var mu sync.Mutex

	deliver := func(v T) {
		mu.Lock()
		defer mu.Unlock()
		for {
			select {
			case ch <- v:
				return
			default:
				// Drop one from the head and retry.
				select {
				case oldest := <-ch:
					onOverflow(oldest)
				default:
					// Channel became empty between checks; retry send.
				}
			}
		}
	}
	drop := func() { close(ch) }
	var handle <-chan T = ch
	return deliver, drop, handle
}

func discard[T any](T) {}

// goDispatcher runs f, which calls user callbacks, in a goroutine. wait
// blocks until f returns, unless it is called from that goroutine: a
// callback that drops its own entity would wait for itself.
func goDispatcher(f func()) (wait func()) {
	var id atomic.Value
	done := make(chan struct{})
	go func() {
		defer close(done)
		id.Store(goroutineID())
		f()
	}()
	return func() {
		if id.Load() != goroutineID() {
			<-done
		}
	}
}

// goroutineID returns the ID that stack traces show for the calling
// goroutine. IDs are not reused. Go has no other way to tell in which
// goroutine a function was called.
func goroutineID() string {
	var buf [64]byte
	// The trace starts with "goroutine 123 [running]:", and buf has room for
	// the longest ID.
	return string(bytes.Fields(buf[:runtime.Stack(buf[:], false)])[1])
}

func callSafe[T any](f func(T), v T) {
	defer func() {
		if r := recover(); r != nil {
			slog.Default().Error("zenoh: handler panicked",
				"panic", r, "stack", string(debug.Stack()))
		}
	}()
	if f != nil {
		f(v)
	}
}
