package orchestrator

import (
	"net"
	"slices"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

func TestHelloLocators(t *testing.T) {
	var ifaceAddrs []net.Addr
	for _, cidr := range []string{
		"127.0.0.1/8", "::1/128", "172.17.0.1/16", "192.0.2.1/24", "2001:db8::1/64", "fe80::1/64",
	} {
		ip, ipNet, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		ifaceAddrs = append(ifaceAddrs, &net.IPNet{IP: ip, Mask: ipNet.Mask})
	}

	for _, tc := range []struct {
		name  string
		src   string
		bound []string
		want  []string
	}{
		{"no listener", "192.0.2.7", nil, nil},
		{"specific address", "192.0.2.7", []string{"tcp/198.51.100.1:7447"}, []string{"tcp/198.51.100.1:7447"}},
		{"loopback address, scouter elsewhere", "192.0.2.7", []string{"tcp/127.0.0.1:7447"}, nil},
		{"loopback address, scouter on this host", "192.0.2.1", []string{"tcp/127.0.0.1:7447"}, []string{"tcp/127.0.0.1:7447"}},
		{"paths on this host", "192.0.2.7", []string{"unixsock-stream//tmp/z.sock", "serial//dev/ttyS0", "ws/192.0.2.1:80"}, []string{"ws/192.0.2.1:80"}},
		{"IPv4 wildcard, nearest first", "192.0.2.7", []string{"tcp/0.0.0.0:7447"},
			[]string{"tcp/192.0.2.1:7447", "tcp/172.17.0.1:7447"}},
		{"dual-stack wildcard", "2001:db8::7", []string{"tls/[::]:7447"},
			[]string{"tls/[2001:db8::1]:7447", "tls/172.17.0.1:7447", "tls/192.0.2.1:7447"}},
		{"scouter on loopback", "127.0.0.1", []string{"tcp/0.0.0.0:7447"},
			[]string{"tcp/127.0.0.1:7447", "tcp/172.17.0.1:7447", "tcp/192.0.2.1:7447"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bound []locator.Locator
			for _, s := range tc.bound {
				loc, err := locator.Parse(s)
				if err != nil {
					t.Fatal(err)
				}
				bound = append(bound, loc)
			}
			if got := helloLocators(bound, ifaceAddrs, net.ParseIP(tc.src)); !slices.Equal(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
