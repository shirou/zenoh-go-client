package link

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/shirou/zenoh-go-client/internal/locator"
	"github.com/shirou/zenoh-go-client/internal/testutil"
)

// connectUDP dials ln and returns both ends. The listener learns of a link
// only from its first datagram, which connectUDP sends and reads.
func connectUDP(t *testing.T, ln Listener) (dialed, accepted Link) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	dialed, err := DialerFor(locator.SchemeUDP).Dial(ctx, ln.Addr(), LinkConfig{})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = dialed.Close() })
	if err := dialed.WriteBatch([]byte("hi")); err != nil {
		t.Fatal(err)
	}
	accepted, err = ln.Accept(ctx)
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	t.Cleanup(func() { _ = accepted.Close() })
	if n, err := accepted.ReadBatch(make([]byte, 16)); err != nil || n != 2 {
		t.Fatalf("first ReadBatch = %d, %v; want 2 bytes", n, err)
	}
	return dialed, accepted
}

// TestUDPLinksShareListener: links accepted by one listener get only the
// datagrams of their own peer, and outlive the listener.
func TestUDPLinksShareListener(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	ln := mustListen(t, locator.SchemeUDP, testutil.UDPLoopback()+":0")
	d1, a1 := connectUDP(t, ln)
	d2, a2 := connectUDP(t, ln)
	if got := a1.RemoteLocator().Address; got != d1.LocalAddress() {
		t.Errorf("accepted link is to %s, want %s", got, d1.LocalAddress())
	}

	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ln.Accept(context.Background()); !errors.Is(err, ErrListenerClosed) {
		t.Errorf("Accept after Close = %v, want ErrListenerClosed", err)
	}
	exchangeBatches(t, d1, a1)
	exchangeBatches(t, d2, a2)
	// A larger one than the system passes would block ReadBatch forever.
	guard := time.AfterFunc(3*time.Second, func() { _ = a1.Close() })
	sendBatch(t, d1, a1, bytes.Repeat([]byte{7}, int(MaxBatchSize(d1))))
	guard.Stop()

	_ = a1.Close()
	if _, err := a1.ReadBatch(make([]byte, 16)); !errors.Is(err, net.ErrClosed) {
		t.Errorf("ReadBatch after Close = %v, want net.ErrClosed", err)
	}
	exchangeBatches(t, d2, a2)

	// The last link closes the socket, so the address is free again.
	_ = a2.Close()
	mustListen(t, locator.SchemeUDP, ln.Addr().Address).Close()
	_ = d1.Close()
	_ = d2.Close()
}

// TestUDPDualStack: a listener on [::] serves IPv4 peers and names them by
// their IPv4 address.
func TestUDPDualStack(t *testing.T) {
	ln, err := listen(t, locator.SchemeUDP, "[::]:0")
	if err != nil {
		t.Skipf("no IPv6: %v", err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().Address)
	c, err := net.Dial("udp4", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	lnk, err := ln.Accept(ctx)
	if err != nil {
		t.Skipf("[::] does not take IPv4 here: %v", err)
	}
	defer lnk.Close()
	if got, want := lnk.RemoteLocator().String(), "udp/"+c.LocalAddr().String(); got != want {
		t.Errorf("RemoteLocator = %s, want %s", got, want)
	}
	if err := lnk.WriteBatch([]byte("back")); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 16)
	if n, err := c.Read(buf); err != nil || string(buf[:n]) != "back" {
		t.Errorf("reply = %q, %v", buf[:n], err)
	}
}

func TestUDPRejectsLocators(t *testing.T) {
	for _, ep := range []string{"udp/224.0.0.224:7447", "udp/127.0.0.1:7447?rel=1"} {
		loc, err := locator.Parse(ep)
		if err != nil {
			t.Fatal(err)
		}
		if l, err := DialerFor(locator.SchemeUDP).Dial(context.Background(), loc, LinkConfig{}); err == nil {
			_ = l.Close()
			t.Errorf("Dial(%s) succeeded", ep)
		}
		if l, err := ListenerFactoryFor(locator.SchemeUDP).Listen(context.Background(), loc, LinkConfig{}); err == nil {
			_ = l.Close()
			t.Errorf("Listen(%s) succeeded", ep)
		}
	}
}
