package link

import (
	"testing"
	"time"
)

// TestOpenUnicastOnly verifies a MulticastPlan with no multicast group but a
// single unicast target opens just the IPv4 send socket and resolves
// the target.
func TestOpenUnicastOnly(t *testing.T) {
	plan := MulticastPlan{Unicast: []string{"127.0.0.1:7446"}}
	s, err := OpenMulticast(plan)
	if err != nil {
		t.Fatal(err)
	}
	defer s.CloseAll()

	if s.SendV4 == nil {
		t.Error("expected SendV4 socket")
	}
	if len(s.TargetsV4) != 1 {
		t.Errorf("TargetsV4 len = %d, want 1", len(s.TargetsV4))
	}
	if s.McastV4 != nil || s.McastV6 != nil {
		t.Error("no multicast group expected")
	}
}

// TestUnblockReadersWakesPendingRead asserts UnblockReaders pushes a
// blocked ReadFromUDP out with a deadline-exceeded error so the listen
// goroutine can exit cleanly during shutdown.
func TestUnblockReadersWakesPendingRead(t *testing.T) {
	plan := MulticastPlan{
		Group:        "224.0.0.226:18876",
		EnableListen: true,
	}
	s, err := OpenMulticast(plan)
	if err != nil {
		t.Fatal(err)
	}
	defer s.CloseAll()

	if s.ListenV4 == nil {
		t.Fatal("expected ListenV4")
	}

	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 32)
		_, _, err := s.ListenV4.ReadFromUDP(buf)
		done <- err
	}()

	time.Sleep(50 * time.Millisecond)
	s.UnblockReaders()

	select {
	case err := <-done:
		// Any non-nil error is fine — the point is the read returns.
		if err == nil {
			t.Error("ReadFromUDP returned nil error after UnblockReaders")
		}
	case <-time.After(time.Second):
		t.Fatal("UnblockReaders failed to interrupt blocking read")
	}
}

// TestOpenInvalidGroup surfaces a clear error when the group string is
// malformed (no port). Uses syntactic — not DNS — failure so the test
// completes synchronously.
func TestOpenInvalidGroup(t *testing.T) {
	plan := MulticastPlan{Group: "missing-port", EnableSend: true}
	_, err := OpenMulticast(plan)
	if err == nil {
		t.Fatal("expected error from malformed group")
	}
}
