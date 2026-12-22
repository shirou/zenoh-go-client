package testutil

import (
	"errors"
	"net"
	"sync"
	"testing"
	"time"
)

// RequireMulticastLoopback skips the test on a host that does not deliver
// multicast datagrams to itself, such as some containers. It uses only plain
// sockets, so that a defect in this module's multicast code fails the test
// instead of skipping it.
func RequireMulticastLoopback(t *testing.T) {
	t.Helper()
	if err := probeMulticastLoopback(); err != nil {
		t.Skipf("multicast loopback unavailable: %v", err)
	}
}

var probeMulticastLoopback = sync.OnceValue(func() error {
	group := net.IPv4(224, 0, 0, 229)
	listen, err := net.ListenMulticastUDP("udp4", nil, &net.UDPAddr{IP: group})
	if err != nil {
		return err
	}
	defer listen.Close()
	port := listen.LocalAddr().(*net.UDPAddr).Port
	send, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: group, Port: port})
	if err != nil {
		return err
	}
	defer send.Close()

	// Several attempts, as a datagram may get lost.
	buf := make([]byte, 16)
	for range 10 {
		if _, err = send.Write([]byte("probe")); err != nil {
			return err
		}
		if err = listen.SetReadDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
			return err
		}
		if _, _, err = listen.ReadFromUDP(buf); err == nil {
			return nil
		}
	}
	return errors.Join(errors.New("no datagram received"), err)
})
