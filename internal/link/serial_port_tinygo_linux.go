//go:build tinygo && !baremetal && !tinygo.wasm

package link

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"

	"github.com/shirou/zenoh-go-client/internal/serialpoll"
)

// openSerialDevice opens a serial device in raw mode, 8N1 without flow
// control, and discards what it had buffered. release undoes what outlives the
// device. An os.File of TinyGo has neither deadlines nor SyscallConn, so this
// works on the file descriptor.
func openSerialDevice(path string, cfg serialConfig) (dev serialDevice, release func(), err error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	if err := setUpSerial(fd, cfg); err != nil {
		_ = unix.Close(fd)
		return nil, nil, &os.PathError{Op: "set up", Path: path, Err: err}
	}
	return serialpoll.New(ttyFD(fd), func() error { return unix.Close(fd) }), func() {
		if cfg.exclusive {
			_ = unix.IoctlSetInt(fd, unix.TIOCNXCL, 0)
		}
	}, nil
}

// ttyFD is a non-blocking file descriptor of a terminal.
type ttyFD int

func (fd ttyFD) Read(b []byte) (int, error) {
	n, err := unix.Read(int(fd), b)
	if err == nil && n == 0 {
		return 0, unix.EIO // the device is gone
	}
	return ttyResult(n, err)
}

func (fd ttyFD) Write(b []byte) (int, error) { return ttyResult(unix.Write(int(fd), b)) }

func ttyResult(n int, err error) (int, error) {
	if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
		return 0, nil
	}
	return max(n, 0), err
}
