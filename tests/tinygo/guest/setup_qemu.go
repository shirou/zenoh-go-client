//go:build baremetal && virt && qemu

package main

import (
	"runtime/volatile"
	"unsafe"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// setUp returns the endpoint to connect to. TinyGo has no machine.UART for the
// virt machine of QEMU, so this brings its own.
func setUp() string {
	uartFIFO.Set(0xC1) // take 14 bytes at a time instead of one
	zenoh.RegisterSerialDevice("uart0", uart{})
	return "serial/uart0"
}

// uart is the 16550 UART of the machine.
type uart struct{}

const (
	uartDataReady = 1 << 0
	uartTxEmpty   = 1 << 5
)

var (
	uartData   = (*volatile.Register8)(unsafe.Pointer(uintptr(0x1000_0000)))
	uartFIFO   = (*volatile.Register8)(unsafe.Pointer(uintptr(0x1000_0002)))
	uartStatus = (*volatile.Register8)(unsafe.Pointer(uintptr(0x1000_0005)))
)

func (uart) Read(b []byte) (int, error) {
	n := 0
	for n < len(b) && uartStatus.HasBits(uartDataReady) {
		b[n] = uartData.Get()
		n++
	}
	return n, nil
}

func (uart) Write(b []byte) (int, error) {
	for _, c := range b {
		for !uartStatus.HasBits(uartTxEmpty) {
		}
		uartData.Set(c)
	}
	return len(b), nil
}
