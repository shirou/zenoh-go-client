package orchestrator

import (
	"net"
	"net/netip"
	"slices"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

// helloLocators returns the locators under which the scouter at src can
// reach the listeners bound at the given addresses. ifaceAddrs are the
// addresses of this host's interfaces.
//
// A listener on the unspecified address is reachable on every interface, so
// it yields one locator per interface address: first those on a network that
// src is on too, since the scouter tries them in order. Loopback addresses
// are left out unless src is one. IPv6 link-local addresses are left out
// too, as they need a zone that only the scouter knows.
//
// A listener on a specific loopback address is left out unless the scouter is
// on this host. Its SCOUT then usually comes from one of ifaceAddrs, not from
// a loopback address. Unix sockets are always left out.
func helloLocators(bound []locator.Locator, ifaceAddrs []net.Addr, src net.IP) []string {
	srcAddr, _ := netip.AddrFromSlice(src)
	srcAddr = srcAddr.Unmap()

	sameHost := srcAddr.IsLoopback()
	var near, far []netip.Addr
	for _, a := range ifaceAddrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		addr, ok := netip.AddrFromSlice(ipNet.IP)
		if !ok {
			continue
		}
		addr = addr.Unmap()
		sameHost = sameHost || addr == srcAddr
		if addr.IsLoopback() && !srcAddr.IsLoopback() || addr.Is6() && addr.IsLinkLocalUnicast() {
			continue
		}
		if ipNet.Contains(src) {
			near = append(near, addr)
		} else {
			far = append(far, addr)
		}
	}
	reachable := slices.Concat(near, far)

	var out []string
	for _, loc := range bound {
		if loc.Scheme == locator.SchemeUnix || loc.Scheme == locator.SchemeSerial {
			continue // a path on this host
		}
		ap, err := netip.ParseAddrPort(loc.Address)
		if err != nil || !ap.Addr().IsUnspecified() {
			if sameHost || !ap.Addr().IsLoopback() {
				out = append(out, loc.String())
			}
			continue
		}
		for _, addr := range reachable {
			// A listener on [::] accepts IPv4 connections as well.
			if ap.Addr().Is4() && !addr.Is4() {
				continue
			}
			out = append(out, locator.Locator{
				Scheme:  loc.Scheme,
				Address: netip.AddrPortFrom(addr, ap.Port()).String(),
			}.String())
		}
	}
	return out
}
