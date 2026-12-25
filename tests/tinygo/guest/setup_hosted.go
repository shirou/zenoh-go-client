//go:build !baremetal

package main

import "os"

// setUp returns the endpoint to connect to.
func setUp() string { return os.Args[1] }
