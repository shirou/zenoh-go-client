//go:build !ppc64 && !ppc64le

package link

// On ppc64, golang.org/x/sys has no TCSETS2, which sets the baud rate here.

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// openSerialFile opens a serial device in raw mode, 8N1 without flow control,
// and discards what it had buffered. release undoes what outlives the file.
func openSerialFile(path string, cfg serialConfig) (f *os.File, release func(), err error) {
	// Not blocking, so that the runtime polls it and deadlines work.
	f, err = os.OpenFile(path, os.O_RDWR|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	fail := func(err error) (*os.File, func(), error) {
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

func setUpSerial(fd int, cfg serialConfig) error {
	t, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		if errors.Is(err, unix.ENOTTY) {
			return errors.New("not a serial device")
		}
		return err
	}
	t.Iflag, t.Oflag, t.Lflag = 0, 0, 0
	// BOTHER takes the baud rate as a number, so any will do.
	t.Cflag = t.Cflag&unix.HUPCL | unix.CS8 | unix.CREAD | unix.CLOCAL | unix.BOTHER
	t.Ispeed, t.Ospeed = cfg.baudRate, cfg.baudRate
	t.Cc[unix.VMIN], t.Cc[unix.VTIME] = 1, 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS2, t); err != nil {
		return err
	}
	if cfg.exclusive {
		if err := unix.IoctlSetInt(fd, unix.TIOCEXCL, 0); err != nil {
			return err
		}
	}
	return unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIOFLUSH)
}
