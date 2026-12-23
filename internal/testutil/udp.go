package testutil

import "runtime"

// UDPLoopback returns the loopback address for UDP tests. WSL2 with mirrored
// networking drops datagrams to 127.0.0.1 that are larger than an Ethernet
// frame, but not those to other addresses of 127.0.0.0/8, which only Linux
// has without further setup.
func UDPLoopback() string {
	if runtime.GOOS == "linux" {
		return "127.0.0.2"
	}
	return "127.0.0.1"
}
