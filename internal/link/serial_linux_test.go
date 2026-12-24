//go:build !ppc64 && !ppc64le

package link

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/testutil"
)

func serialLocator(path string) locator.Locator {
	return locator.Locator{Scheme: locator.SchemeSerial, Address: path, Config: map[string]string{"baudrate": "115200"}}
}

func listenSerial(t *testing.T, path string) *serialListener {
	t.Helper()
	ln, err := serialListenerFactory{}.Listen(t.Context(), serialLocator(path), LinkConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln.(*serialListener)
}

type linkResult struct {
	lnk Link
	err error
}

func async(f func() (Link, error)) <-chan linkResult {
	ch := make(chan linkResult, 1)
	go func() {
		lnk, err := f()
		ch <- linkResult{lnk, err}
	}()
	return ch
}

func waitLink(t *testing.T, ch <-chan linkResult) Link {
	t.Helper()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatal(r.err)
		}
		t.Cleanup(func() { _ = r.lnk.Close() })
		return r.lnk
	case <-time.After(10 * time.Second):
		t.Fatal("no link")
		return nil
	}
}

func dialSerial(t *testing.T, path string) <-chan linkResult {
	return async(func() (Link, error) {
		return serialDialer{}.Dial(t.Context(), serialLocator(path), LinkConfig{})
	})
}

func acceptSerial(t *testing.T, ln Listener) <-chan linkResult {
	return async(func() (Link, error) { return ln.Accept(t.Context()) })
}

func checkBatch(t *testing.T, from, to Link, batch []byte) {
	t.Helper()
	if err := from.WriteBatch(batch); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 65535)
	n, err := to.ReadBatch(buf)
	if err != nil || !bytes.Equal(buf[:n], batch) {
		t.Fatalf("ReadBatch = %d bytes, %v, want the %d sent", n, err, len(batch))
	}
}

func TestSerialExchangesBatches(t *testing.T) {
	line := testutil.NewSerialLine(t)
	accepted := acceptSerial(t, listenSerial(t, line.A))
	dialer := waitLink(t, dialSerial(t, line.B))
	listener := waitLink(t, accepted)
	all := make([]byte, serialMTU)
	for i := range all {
		all[i] = byte(i)
	}
	checkBatch(t, dialer, listener, all)
	checkBatch(t, listener, dialer, all)
}

// TestSerialDialerRepeatsInit: the other side misses what is sent before it
// opened the port.
func TestSerialDialerRepeatsInit(t *testing.T) {
	line := testutil.NewSerialLine(t)
	accepted := acceptSerial(t, listenSerial(t, line.A))
	lost := false
	line.SetMangle(func(b []byte) []byte {
		if !lost {
			lost = true
			return nil
		}
		return b
	})
	checkBatch(t, waitLink(t, dialSerial(t, line.B)), waitLink(t, accepted), []byte("hello"))
}

// TestSerialRepeatedInitKeepsLink: an Init that arrives twice before any data
// belongs to the same dialer, which gets its answer again.
func TestSerialRepeatedInitKeepsLink(t *testing.T) {
	line := testutil.NewSerialLine(t)
	accepted := acceptSerial(t, listenSerial(t, line.A))
	dialer := waitLink(t, dialSerial(t, line.B)).(*serialLink)
	listener := waitLink(t, accepted)
	if err := dialer.port.writeFrame(serialFlagInit, nil); err != nil {
		t.Fatal(err)
	}
	received := make(chan string, 1)
	go func() {
		buf := make([]byte, 100)
		n, err := listener.ReadBatch(buf)
		received <- fmt.Sprint(string(buf[:n]), err)
	}()
	_ = dialer.port.file.SetReadDeadline(time.Now().Add(5 * time.Second))
	if flags, _, err := dialer.port.readFrame(); err != nil || flags != serialFlagInit|serialFlagAck {
		t.Fatalf("answer to the second Init: flags %#x, %v", flags, err)
	}
	if err := dialer.WriteBatch([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if got := <-received; got != fmt.Sprint("hello", error(nil)) {
		t.Errorf("received %s", got)
	}
}

// TestSerialDialerRestart: a dialer that starts again without having closed
// its link gets a new one, and the listener learns that the old one is over.
func TestSerialDialerRestart(t *testing.T) {
	line := testutil.NewSerialLine(t)
	ln := listenSerial(t, line.A)
	accepted := acceptSerial(t, ln)
	dialer := waitLink(t, dialSerial(t, line.B))
	old := waitLink(t, accepted)
	checkBatch(t, dialer, old, []byte("before"))
	_ = dialer.Close()

	dialed := dialSerial(t, line.B)
	if _, err := old.ReadBatch(make([]byte, 100)); !errors.Is(err, errSerialReset) {
		t.Fatalf("ReadBatch on the old link: %v, want %v", err, errSerialReset)
	}
	if err := old.WriteBatch([]byte("late")); err == nil {
		t.Error("the old link still sends")
	}
	_ = old.Close()
	accepted = acceptSerial(t, ln)
	renewed := waitLink(t, accepted)
	checkBatch(t, waitLink(t, dialed), renewed, []byte("after"))
	if renewed.(*serialLink).port != old.(*serialLink).port {
		t.Error("the listener opened the port again, which restarts some boards")
	}
}

// TestSerialSkipsDamagedFrames: noise costs the frames it hits, not the link.
func TestSerialSkipsDamagedFrames(t *testing.T) {
	line := testutil.NewSerialLine(t)
	accepted := acceptSerial(t, listenSerial(t, line.A))
	dialer := waitLink(t, dialSerial(t, line.B))
	listener := waitLink(t, accepted)

	mangled := make(chan struct{}, 100)
	write := func(what string, mangle func([]byte) []byte) {
		line.SetMangle(func(b []byte) []byte {
			mangled <- struct{}{}
			return mangle(b)
		})
		if err := dialer.WriteBatch([]byte(what)); err != nil {
			t.Fatal(err)
		}
		<-mangled
		line.SetMangle(nil)
	}
	write("flipped", func(b []byte) []byte { b[len(b)/2] ^= 0x10; return b })
	write("without its end", func(b []byte) []byte { return b[:len(b)-1] })
	write("after a long noise", func([]byte) []byte { return bytes.Repeat([]byte{0x55}, 3*serialMaxEncoded) })
	write("cut short", func(b []byte) []byte { return b[3:] })
	checkBatch(t, dialer, listener, []byte("intact"))
}

func TestSerialCloseUnblocksReader(t *testing.T) {
	line := testutil.NewSerialLine(t)
	ln := listenSerial(t, line.A)
	accepted := acceptSerial(t, ln)
	dialer := waitLink(t, dialSerial(t, line.B))
	listener := waitLink(t, accepted)
	for _, l := range []Link{dialer, listener} {
		done := make(chan error, 1)
		go func() {
			_, err := l.ReadBatch(make([]byte, 100))
			done <- err
		}()
		time.Sleep(20 * time.Millisecond)
		_ = l.Close()
		select {
		case err := <-done:
			if err == nil {
				t.Error("ReadBatch succeeded after Close")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ReadBatch still blocked after Close")
		}
	}
}

func TestSerialAcceptEnds(t *testing.T) {
	ln := listenSerial(t, testutil.NewSerialLine(t).A)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := ln.Accept(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Accept with an expired context: %v", err)
	}
	accepted := acceptSerial(t, ln)
	time.Sleep(20 * time.Millisecond)
	_ = ln.Close()
	if r := <-accepted; !errors.Is(r.err, ErrListenerClosed) {
		t.Errorf("Accept after Close: %v", r.err)
	}
}

// TestSerialListenerReopensPort: the port fails when a USB adapter is
// unplugged and works again once it is back.
func TestSerialListenerReopensPort(t *testing.T) {
	line := testutil.NewSerialLine(t)
	ln := listenSerial(t, line.A)
	port := <-ln.idle
	port.close()
	ln.idle <- port
	if _, err := ln.Accept(t.Context()); err == nil {
		t.Fatal("Accept succeeded on a dead port")
	}
	accepted := acceptSerial(t, ln)
	checkBatch(t, waitLink(t, dialSerial(t, line.B)), waitLink(t, accepted), []byte("hello"))
}

// TestSerialExclusive also checks that a closed port can be opened again.
func TestSerialExclusive(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may open an exclusive device")
	}
	line := testutil.NewSerialLine(t)
	ln := listenSerial(t, line.A)
	if _, err := (serialListenerFactory{}).Listen(t.Context(), serialLocator(line.A), LinkConfig{}); err == nil {
		t.Error("a second listener opened the same device")
	}
	_ = ln.Close()
	listenSerial(t, line.A)
}

// TestSerialSharedDevice also checks that the settings of zenoh-rust that have
// no effect are accepted.
func TestSerialSharedDevice(t *testing.T) {
	loc := serialLocator(testutil.NewSerialLine(t).A)
	loc.Config["exclusive"], loc.Config["tout"], loc.Config["release_on_close"] = "false", "50000", "true"
	for range 2 {
		ln, err := serialListenerFactory{}.Listen(t.Context(), loc, LinkConfig{})
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
	}
}

func TestSerialConfig(t *testing.T) {
	line := testutil.NewSerialLine(t)
	for _, tc := range []struct {
		name, address, key, value string
	}{
		{"baud rate", line.A, "baudrate", "fast"},
		{"no baud rate", line.A, "baudrate", "0"},
		{"exclusive", line.A, "exclusive", "maybe"},
		{"unknown setting", line.A, "baud", "9600"},
		{"not a serial device", "/dev/null", "baudrate", "9600"},
	} {
		loc := locator.Locator{Scheme: locator.SchemeSerial, Address: tc.address, Config: map[string]string{tc.key: tc.value}}
		if _, err := (serialListenerFactory{}).Listen(t.Context(), loc, LinkConfig{}); err == nil {
			t.Errorf("%s: Listen succeeded", tc.name)
		}
	}
}
