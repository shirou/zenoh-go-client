//go:build !linux || ppc64 || ppc64le

package link

import (
	"errors"
	"os"
)

func openSerialFile(string, serialConfig) (*os.File, func(), error) {
	return nil, nil, errors.New("serial links are not supported on this platform")
}
