package session

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"

	"github.com/shirou/zenoh-go-client/internal/wire"
)

// A key that was received before must still reach exactly the subscribers
// there are when it is received again.
func TestRoutesFollowSubscribers(t *testing.T) {
	long := "a/" + strings.Repeat("x", maxRouteKeyLen)
	for _, key := range []string{"a/b", long} {
		s := New()
		d := s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, nil)
		got := map[uint32]int{}
		register := func(id uint32, ke string, origin Locality) {
			s.RegisterSubscriber(id, mustKE(t, ke), func(PushSample) { got[id]++ }, origin)
		}
		expect := func(step string, want ...uint32) {
			t.Helper()
			clear(got)
			feed(t, d, putTo(wire.WireExpr{Suffix: key}))
			if len(got) != len(want) {
				t.Errorf("%s: delivered to %v, want %v", step, got, want)
			}
			for _, id := range want {
				if got[id] != 1 {
					t.Errorf("%s: subscriber %d got %d samples, want 1", step, id, got[id])
				}
			}
		}
		expect("no subscriber")
		register(1, "a/**", LocalityAny)
		register(2, "other/**", LocalityAny)
		register(3, "a/**", LocalitySessionLocal)
		expect("first subscriber", 1)
		expect("same subscribers", 1)
		register(4, "a/*", LocalityAny)
		expect("second subscriber", 1, 4)
		s.UnregisterSubscriber(1)
		expect("first one gone", 4)
		register(4, "other/*", LocalityAny)
		expect("second one replaced")
	}
}

// A full cache keeps its routes until enough other keys came, then starts
// over. Keys that it does not remember get a correct route all the same.
func TestRouteCacheIsBounded(t *testing.T) {
	c := newRouteCache()
	get := func(key string) *route {
		t.Helper()
		rt, err := c.get(key)
		if err != nil {
			t.Fatal(err)
		}
		if rt.ke.String() != key {
			t.Fatalf("route of %q is for %q", key, rt.ke)
		}
		return rt
	}
	use := func(rt *route) { rt.subIDs, rt.gen = append(rt.subIDs[:0], 1), 1 } // as dispatchRoute does

	for i := range maxRoutes {
		use(get(fmt.Sprintf("known/%d", i)))
	}
	known := get("known/0")
	for i := range missesToRefill - 1 {
		rt := get(fmt.Sprintf("other/%d", i))
		if len(rt.subIDs) != 0 || rt.gen != 0 {
			t.Fatalf("miss %d has the matches of another key", i)
		}
		use(rt)
		if get("known/0") != known || len(c.byKey) != maxRoutes {
			t.Fatalf("miss %d changed what the cache remembers", i)
		}
	}
	last := get("other/last")
	if get("known/1") == nil || get("other/last") != last {
		t.Error("the cache did not start over with the last key")
	}
	if len(c.byKey) != 2 {
		t.Errorf("%d routes after starting over, want 2", len(c.byKey))
	}
	if _, err := c.get("a//b"); err == nil {
		t.Error("an invalid key got a route")
	}
}

// Without its namespace a key is part of a longer string, which the cache
// must not keep in memory.
func TestRouteCacheOwnsItsKeys(t *testing.T) {
	c := newRouteCache()
	key := strings.Repeat("n", maxRouteKeyLen) + "/a"
	key = key[len(key)-1:]
	rt, err := c.get(key)
	if err != nil {
		t.Fatal(err)
	}
	for k := range c.byKey {
		if unsafe.StringData(k) == unsafe.StringData(key) || unsafe.StringData(rt.ke.String()) == unsafe.StringData(key) {
			t.Error("the cache refers to the string it was given")
		}
	}
}

// An ExprId that gets another key must not lead to the old key's route.
func TestRoutesFollowAliases(t *testing.T) {
	s := New()
	got := subscribeAll(t, s)
	d := s.networkDispatcher(wire.ZenohID{Bytes: []byte{1}}, nil)
	put := putTo(wire.WireExpr{Scope: 1, Mapping: true})
	for _, key := range []string{"a", "b"} {
		feed(t, d, &wire.Declare{Body: &wire.DeclareKeyExpr{ExprID: 1, Suffix: key}})
		feed(t, d, put)
		feed(t, d, put)
	}
	expectKeys(t, got, "a", "a", "b", "b")
}
