//go:build tinygo

package link

import (
	"errors"
	"net"
)

// The net package of TinyGo cannot join a group or set socket options.
var errNoMulticast = errors.New("multicast: not supported in TinyGo builds")

func listenMulticastUDP(string, *net.Interface, *net.UDPAddr) (*net.UDPConn, error) {
	return nil, errNoMulticast
}

func applySendOpts(*net.UDPConn, bool, MulticastPlan) error { return errNoMulticast }
