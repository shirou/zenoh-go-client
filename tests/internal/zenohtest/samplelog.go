package zenohtest

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// SampleLog records the payloads a subscriber receives. Its Add method is
// the subscriber callback, which runs on another goroutine.
type SampleLog struct {
	mu       sync.Mutex
	payloads []string
}

// Add records the payload of s.
func (l *SampleLog) Add(s zenoh.Sample) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.payloads = append(l.payloads, string(s.Payload().Bytes()))
}

// Snapshot returns the payloads received so far, in arrival order.
func (l *SampleLog) Snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.payloads)
}

// WaitFor blocks until payload has been received.
func (l *SampleLog) WaitFor(t *testing.T, payload string, timeout time.Duration) {
	t.Helper()
	Await(t, fmt.Sprintf("sample %q", payload), timeout, func() bool {
		return slices.Contains(l.Snapshot(), payload)
	})
}

// WaitCount blocks until at least n samples have been received.
func (l *SampleLog) WaitCount(t *testing.T, n int, timeout time.Duration) {
	t.Helper()
	Await(t, fmt.Sprintf("%d samples", n), timeout, func() bool {
		return len(l.Snapshot()) >= n
	})
}
