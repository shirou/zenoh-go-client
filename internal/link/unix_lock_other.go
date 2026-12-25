//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly || tinygo)

package link

// lockSocketPath is a no-op where flock is unavailable; the connect probe
// in removeStaleSocket is the only guard against taking over a live
// socket there.
func lockSocketPath(string) (release func(), err error) {
	return func() {}, nil
}
