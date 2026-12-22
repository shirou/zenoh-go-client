package session

import (
	"testing"
)

func TestIDAllocators(t *testing.T) {
	s := New()
	defer s.Close()

	// Entities of every kind share one sequence, since SourceInfo names
	// them by number alone. Requests have their own.
	if got := s.IDs().AllocSubsID(); got != 1 {
		t.Errorf("first SubsID = %d, want 1", got)
	}
	if got := s.IDs().AllocQblsID(); got != 2 {
		t.Errorf("QblsID after one SubsID = %d, want 2", got)
	}
	if got := s.IDs().AllocRequestID(); got != 1 {
		t.Errorf("first RequestID = %d, want 1", got)
	}
}

func TestIDAllocatorsConcurrent(t *testing.T) {
	s := New()
	defer s.Close()

	const N = 1000
	const G = 8
	ch := make(chan uint32, N*G)
	done := make(chan struct{})
	for range G {
		go func() {
			for range N {
				ch <- s.IDs().AllocSubsID()
			}
			done <- struct{}{}
		}()
	}
	for range G {
		<-done
	}
	close(ch)

	seen := make(map[uint32]struct{}, N*G)
	for id := range ch {
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate SubsID: %d", id)
		}
		seen[id] = struct{}{}
	}
	if len(seen) != N*G {
		t.Errorf("got %d IDs, want %d", len(seen), N*G)
	}
}
