//go:build baremetal

package link

import (
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/shirou/zenoh-go-client/internal/serialpoll"
)

// A microcontroller has no device files, so the program names its UARTs.
var serialDevices = struct {
	sync.Mutex
	byName map[string]io.ReadWriter
	inUse  map[string]bool
}{byName: map[string]io.ReadWriter{}, inUse: map[string]bool{}}

// RegisterSerialDevice makes dev reachable as serial/<name>. Its Read returns
// 0, nil when nothing has arrived.
func RegisterSerialDevice(name string, dev io.ReadWriter) {
	serialDevices.Lock()
	defer serialDevices.Unlock()
	serialDevices.byName[name] = dev
}

// openSerialDevice takes a registered device. Its settings are left as the
// program made them.
func openSerialDevice(name string, _ serialConfig) (dev serialDevice, release func(), err error) {
	serialDevices.Lock()
	defer serialDevices.Unlock()
	rw, ok := serialDevices.byName[name]
	if !ok {
		return nil, nil, fmt.Errorf("no serial device is registered as %q", name)
	}
	if serialDevices.inUse[name] {
		return nil, nil, errors.New("the serial device is in use")
	}
	serialDevices.inUse[name] = true
	return serialpoll.New(rw, func() error {
		serialDevices.Lock()
		defer serialDevices.Unlock()
		delete(serialDevices.inUse, name)
		return nil
	}), func() {}, nil
}
