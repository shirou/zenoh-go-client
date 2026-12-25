//go:build !tinygo

package zenoh

import (
	"bytes"
	"runtime"
)

// goroutineID returns the ID that stack traces show for the calling
// goroutine. IDs are not reused. Go has no other way to tell in which
// goroutine a function was called.
func goroutineID() string {
	var buf [64]byte
	// The trace starts with "goroutine 123 [running]:", and buf has room for
	// the longest ID.
	return string(bytes.Fields(buf[:runtime.Stack(buf[:], false)])[1])
}
