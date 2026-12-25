//go:build tinygo && !scheduler.cores

package zenoh

import "unsafe" // also for go:linkname

//go:linkname currentTask internal/task.Current
func currentTask() unsafe.Pointer
