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
			_, err := d.Dial(context.Background(), locator.Locator{Scheme: s, Address: "example.com:7447"}, LinkConfig{})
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
	for _, s := range []locator.Scheme{locator.SchemeQUIC} {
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
}
