//go:build (!linux && !baremetal) || ppc64 || ppc64le || tinygo.wasm

package link

import "errors"

func openSerialDevice(string, serialConfig) (serialDevice, func(), error) {
	return nil, nil, errors.New("serial links are not supported on this platform")
}
