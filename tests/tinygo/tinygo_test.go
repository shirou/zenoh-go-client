//go:build tinygo_guest && linux

// Package tinygo tests programs built with TinyGo against a peer of this
// client. "make test-tinygo" builds them first.
package tinygo

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/testutil"
	"github.com/shirou/zenoh-go-client/zenoh"
)

const timeout = 20 * time.Second

func TestHostedTCP(t *testing.T) {
	const endpoint = "tcp/127.0.0.1:17457"
	exchange(t, endpoint, exec.Command(guest(t, "hosted"), endpoint))
}

func TestHostedSerial(t *testing.T) {
	line := testutil.NewSerialLine(t)
	const baud = "#baudrate=115200"
	exchange(t, "serial/"+line.A+baud, exec.Command(guest(t, "hosted"), "serial/"+line.B+baud))
}

// TestHostedUnsupported checks that what TinyGo cannot do fails instead of, for
// example, connecting without encryption.
func TestHostedUnsupported(t *testing.T) {
	for _, endpoint := range []string{
		"tls/127.0.0.1:1", "ws/127.0.0.1:1", "wss/127.0.0.1:1", "unixsock-stream//nonexistent",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		out, err := exec.CommandContext(ctx, guest(t, "hosted"), endpoint).CombinedOutput()
		cancel()
		if err == nil || !strings.Contains(string(out), "not supported in") {
			t.Errorf("%s: %v, output %q", endpoint, err, out)
		}
	}
}

// TestBaremetalSerial runs the program without an operating system, on an
// emulated RISC-V machine whose UART is the serial line.
func TestBaremetalSerial(t *testing.T) {
	qemu, err := exec.LookPath("qemu-system-riscv32")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	line := testutil.NewSerialLine(t)
	exchange(t, "serial/"+line.A, exec.Command(qemu,
		"-machine", "virt,aclint=on", "-smp", "4", "-bios", "none", "-display", "none", "-monitor", "none",
		"-device", "virtio-rng-device",
		"-chardev", "serial,id=line,path="+line.B, "-serial", "chardev:line",
		"-kernel", guest(t, "riscv-qemu")))
}

func guest(t *testing.T, name string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("bin", name))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("%v; run make test-tinygo", err)
	}
	return path
}

// exchange listens on endpoint, starts the guest, and checks that samples and
// a query cross the link both ways.
func exchange(t *testing.T, endpoint string, cmd *exec.Cmd) {
	cfg := zenoh.Config{Mode: zenoh.ModePeer, ListenEndpoints: []string{endpoint}}
	cfg.Scouting.MulticastMode = zenoh.MulticastOff
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	peer, err := zenoh.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	received := make(chan string, 16)
	sub, err := peer.DeclareSubscriber(key(t, "tinygo/out"), zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) { received <- s.Payload().String() },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()

	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	ended := false
	defer func() {
		if !ended {
			_ = cmd.Process.Kill()
			<-exited
		}
		if t.Failed() {
			t.Logf("output of the guest:\n%s", output.String())
		}
	}()

	put := func(s string) {
		t.Helper()
		// Wait for the serial line instead of dropping a large message.
		opts := &zenoh.PutOptions{CongestionControl: zenoh.CongestionControlBlock, HasCongestion: true}
		if err := peer.Put(key(t, "tinygo/in"), zenoh.NewZBytesFromString(s), opts); err != nil {
			t.Fatal(err)
		}
	}
	// The guest is ready once it answers the first of these.
	for ready := false; !ready; {
		put("hello")
		select {
		case <-received:
			ready = true
		case err := <-exited:
			ended = true
			t.Fatalf("the guest ended early: %v", err)
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal("no answer from the guest")
		}
	}
	expect := func(want string) {
		t.Helper()
		for {
			select {
			case got := <-received:
				if got == want {
					return
				}
				if got != "hello" {
					t.Fatalf("received %d bytes %.40q, want %.40q", len(got), got, want)
				}
			case <-ctx.Done():
				t.Fatalf("did not receive %.40q", want)
			}
		}
	}
	put("one")
	expect("one")
	// Larger than a frame on the serial line, so it crosses in fragments.
	large := strings.Repeat("0123456789", 500)
	put(large)
	expect(large)
	if filepath.Base(cmd.Path) != "hosted" {
		// Over the size limit there. It has to drop this and carry on.
		put(strings.Repeat("0123456789", 2000))
		put("after")
		expect("after")
	}

	// Without a timeout the channel only closes when the guest ends the query.
	replies, err := peer.Get(key(t, "tinygo/query"), &zenoh.GetOptions{Timeout: -1})
	if err != nil {
		t.Fatal(err)
	}
	answered := false
	for open := true; open; {
		var r zenoh.Reply
		select {
		case r, open = <-replies:
			if s, ok := r.Sample(); open && ok && s.Payload().String() == "answer" {
				answered = true
			}
		case <-ctx.Done():
			t.Fatal("the query did not end")
		}
	}
	if !answered {
		t.Error("the query was not answered")
	}

	put("quit")
	expect("bye")
	// QEMU keeps running after the program has ended.
	if filepath.Base(cmd.Path) == "hosted" {
		select {
		case err := <-exited:
			ended = true
			if err != nil {
				t.Errorf("the guest failed: %v", err)
			}
		case <-ctx.Done():
			t.Error("the guest did not end")
		}
	}
}

func key(t *testing.T, s string) zenoh.KeyExpr {
	t.Helper()
	k, err := zenoh.NewKeyExpr(s)
	if err != nil {
		t.Fatal(err)
	}
	return k
}
