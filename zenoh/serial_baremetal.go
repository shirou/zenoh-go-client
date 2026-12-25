//go:build baremetal

package zenoh

import (
	"io"

	"github.com/shirou/zenoh-go-client/internal/link"
)

// RegisterSerialDevice makes dev reachable through the locator serial/<name>,
// for dialing and for listening. It exists only in TinyGo builds for
// microcontrollers, which have no device files. Call it before Open.
//
// dev is typically a *machine.UART that the program has configured: the
// baudrate in the locator is not applied. Its Read must return 0, nil at once
// when nothing has arrived. Register a device under one name only: two links on
// the same line would take each other's data.
func RegisterSerialDevice(name string, dev io.ReadWriter) {
	link.RegisterSerialDevice(name, dev)
}
