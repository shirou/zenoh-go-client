//go:build tinygo

package zenoh

import "unsafe"

// goroutineID returns what tells the calling goroutine from others: the address
// of its task, as runtime.Stack returns nothing in TinyGo. The address is not
// reused while the caller holds on to the result.
func goroutineID() unsafe.Pointer { return currentTask() }
