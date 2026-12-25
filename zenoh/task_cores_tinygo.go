//go:build tinygo && scheduler.cores

package zenoh

import "unsafe" // also for go:linkname

// With this scheduler internal/task.Current is itself an alias of this.
//
//go:linkname currentTask runtime.currentTask
func currentTask() unsafe.Pointer
