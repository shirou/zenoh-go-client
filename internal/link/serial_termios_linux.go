//go:build !ppc64 && !ppc64le && !baremetal && !tinygo.wasm

package link

// On ppc64, golang.org/x/sys has no TCSETS2, which sets the baud rate here.

import (
	"errors"

	"golang.org/x/sys/unix"
)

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
