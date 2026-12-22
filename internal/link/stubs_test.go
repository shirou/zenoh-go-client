package link

import (
	"context"
	"strings"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/locator"
)

func TestStubDialers(t *testing.T) {
	for _, s := range stubSchemes {
		t.Run(string(s), func(t *testing.T) {
			d := DialerFor(s)
			if d == nil {
				t.Fatalf("no dialer for %q", s)
			}
			var addr string
			switch s {
			case locator.SchemeSerial:
				addr = "/dev/null"
			default:
				addr = "example.com:7447"
			}
			_, err := d.Dial(context.Background(), locator.Locator{Scheme: s, Address: addr}, LinkConfig{})
			if err == nil {
				t.Fatalf("%q stub dial should fail", s)
			}
			if !strings.Contains(err.Error(), string(s)) {
				t.Errorf("stub error for %q should mention scheme name; got %q", s, err)
			}
		})
	}
}

func TestStubListenerFactoryFails(t *testing.T) {
	for _, s := range []locator.Scheme{locator.SchemeUDP, locator.SchemeQUIC, locator.SchemeWSS} {
		f := ListenerFactoryFor(s)
		if f == nil {
			t.Errorf("scheme %q has no listener factory", s)
			continue
		}
		_, err := f.Listen(context.Background(), locator.Locator{Scheme: s, Address: "127.0.0.1:0"}, LinkConfig{})
		if err == nil {
			t.Errorf("stub scheme %q.Listen should fail", s)
		}
	}
	// Serial intentionally has no listener factory.
	if f := ListenerFactoryFor(locator.SchemeSerial); f != nil {
		t.Errorf("serial should have no listener factory, got %T", f)
	}
}
