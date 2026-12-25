//go:build !tinygo

package link

import (
	"fmt"
	"net"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

func listenMulticastUDP(network string, ifi *net.Interface, group *net.UDPAddr) (*net.UDPConn, error) {
	return net.ListenMulticastUDP(network, ifi, group)
}

// applySendOpts applies TTL / outgoing-interface / loopback overrides to
// a send socket. IPv4 and IPv6 use separate x/net PacketConn types that
// share the same method shape, so one helper covers both.
func applySendOpts(c *net.UDPConn, isV6 bool, plan MulticastPlan) error {
	if isV6 {
		p := ipv6.NewPacketConn(c)
		if plan.TTL > 0 {
			if err := p.SetMulticastHopLimit(plan.TTL); err != nil {
				return fmt.Errorf("multicast: set v6 multicast hop limit: %w", err)
			}
		}
		if plan.Interface != nil {
			if err := p.SetMulticastInterface(plan.Interface); err != nil {
				return fmt.Errorf("multicast: set v6 multicast interface: %w", err)
			}
		}
		if plan.LoopbackDisabled {
			if err := p.SetMulticastLoopback(false); err != nil {
				return fmt.Errorf("multicast: set v6 multicast loopback off: %w", err)
			}
		}
		return nil
	}
	p := ipv4.NewPacketConn(c)
	if plan.TTL > 0 {
		if err := p.SetMulticastTTL(plan.TTL); err != nil {
			return fmt.Errorf("multicast: set v4 multicast TTL: %w", err)
		}
	}
	if plan.Interface != nil {
		if err := p.SetMulticastInterface(plan.Interface); err != nil {
			return fmt.Errorf("multicast: set v4 multicast interface: %w", err)
		}
	}
	if plan.LoopbackDisabled {
		if err := p.SetMulticastLoopback(false); err != nil {
			return fmt.Errorf("multicast: set v4 multicast loopback off: %w", err)
		}
	}
	return nil
}
