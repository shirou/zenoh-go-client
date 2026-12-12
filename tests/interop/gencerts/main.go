// Command gencerts writes a throwaway CA, server and client certificate
// into the directory given as its only argument. The TLS interop tests
// mount that directory into zenohd and read the same files from Go.
//
// The server certificate covers "localhost", "127.0.0.1" and "zenohd" so
// it validates whether the router is reached from the host or from
// another container on the compose network.
package main

import (
	"fmt"
	"os"

	"github.com/shirou/zenoh-go-client/internal/testutil"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: gencerts <dir>")
		os.Exit(2)
	}
	if err := generate(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// generate replaces dir with a fresh set of files. They are written to a
// sibling directory that is renamed into place only once complete, so an
// interrupted run leaves either the old set or no directory, never a mix
// of old and new certificates that would look complete to `make`.
func generate(dir string) error {
	certs, err := testutil.GenerateTLSCerts("localhost", "127.0.0.1", "zenohd")
	if err != nil {
		return err
	}
	tmp := dir + ".tmp"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	if err := certs.WriteFiles(tmp); err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.Rename(tmp, dir)
}
