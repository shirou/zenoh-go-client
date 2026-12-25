//go:build !ppc64 && !ppc64le && !tinygo

package link

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// openSerialDevice opens a serial device in raw mode, 8N1 without flow control,
// and discards what it had buffered. release undoes what outlives the file.
func openSerialDevice(path string, cfg serialConfig) (dev serialDevice, release func(), err error) {
	// Not blocking, so that the runtime polls it and deadlines work.
	f, err := os.OpenFile(path, os.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	fail := func(err error) (serialDevice, func(), error) {
		_ = f.Close()
		return nil, nil, err
	}
	conn, err := f.SyscallConn()
	if err != nil {
		return fail(err)
	}
	var ioctlErr error
	if err := conn.Control(func(fd uintptr) { ioctlErr = setUpSerial(int(fd), cfg) }); err != nil {
		return fail(err)
	}
	if ioctlErr != nil {
		return fail(&os.PathError{Op: "set up", Path: path, Err: ioctlErr})
	}
	if err := f.SetDeadline(time.Time{}); err != nil {
		return fail(err)
	}
	return f, func() {
		if cfg.exclusive {
			_ = conn.Control(func(fd uintptr) { _ = unix.IoctlSetInt(int(fd), unix.TIOCNXCL, 0) })
		}
	}, nil
}
