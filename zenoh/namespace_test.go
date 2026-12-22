package zenoh

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/wire"
)

func subscribe(t *testing.T, s *Session, key string) <-chan Sample {
	t.Helper()
	sub, err := s.DeclareSubscriber(mustKeyExpr(t, key), NewFifoChannel[Sample](16))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Drop)
	return sub.Handler().(<-chan Sample)
}

func expectSample(t *testing.T, ch <-chan Sample, key, payload string) {
	t.Helper()
	if s := receive(t, ch, "sample on "+key); s.KeyExpr().String() != key || s.Payload().String() != payload {
		t.Errorf("got %q on %s, want %q on %s", s.Payload(), s.KeyExpr(), payload, key)
	}
}

func getAll(t *testing.T, s *Session, key string) map[string]string {
	t.Helper()
	replies, err := s.Get(mustKeyExpr(t, key), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for r := range replies {
		if s, ok := r.Sample(); ok {
			got[s.KeyExpr().String()] = s.Payload().String()
		}
	}
	return got
}

// One node with a namespace and one without see the same traffic under
// different keys.
func TestNamespace(t *testing.T) {
	for _, noAlias := range []bool{false, true} {
		t.Run(fmt.Sprintf("DisableKeyAliases=%v", noAlias), func(t *testing.T) {
			inside, outside := openClientPeer(t, "tcp/"+peerListenAddr(t),
				Config{Namespace: "ns/one", DisableKeyAliases: noAlias}, Config{DisableKeyAliases: noAlias})
			in, all := subscribe(t, inside, "**"), subscribe(t, outside, "**")
			if err := waitForCondition(3*time.Second, func() bool {
				_ = inside.Put(mustKeyExpr(t, "warmup"), ZBytes{}, nil)
				select {
				case <-all:
					return true
				case <-time.After(10 * time.Millisecond):
					return false
				}
			}); err != nil {
				t.Fatal("the nodes do not see each other's subscribers")
			}
			for quiet := false; !quiet; {
				select {
				case <-in:
				case <-all:
				case <-time.After(100 * time.Millisecond):
					quiet = true
				}
			}

			// Out, by full key and by alias. The own subscriber sees it too.
			if err := inside.Put(mustKeyExpr(t, "a"), NewZBytesFromString("1"), nil); err != nil {
				t.Fatal(err)
			}
			expectSample(t, all, "ns/one/a", "1")
			expectSample(t, in, "a", "1")
			pub, err := inside.DeclarePublisher(mustKeyExpr(t, "b/c"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer pub.Drop()
			if err := pub.Put(NewZBytesFromString("2"), nil); err != nil {
				t.Fatal(err)
			}
			expectSample(t, all, "ns/one/b/c", "2")
			expectSample(t, in, "b/c", "2")

			// In: only what is below the namespace, also by alias.
			for _, key := range []string{"a", "ns/a", "ns/one", "ns/one/d"} {
				if err := outside.Put(mustKeyExpr(t, key), NewZBytesFromString(key), nil); err != nil {
					t.Fatal(err)
				}
				expectSample(t, all, key, key)
			}
			expectSample(t, in, "d", "ns/one/d")
			opub, err := outside.DeclarePublisher(mustKeyExpr(t, "ns/one/e"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer opub.Drop()
			if err := opub.Put(NewZBytesFromString("3"), nil); err != nil {
				t.Fatal(err)
			}
			expectSample(t, in, "e", "3")

			// Queries and replies, both ways.
			for _, s := range []*Session{inside, outside} {
				key := map[*Session]string{inside: "q", outside: "ns/one/r"}[s]
				ke := mustKeyExpr(t, key)
				qbl, err := s.DeclareQueryable(ke, func(q *Query) {
					if err := q.Reply(ke, NewZBytesFromString(q.KeyExpr().String()), nil); err != nil {
						t.Errorf("Reply: %v", err)
					}
				}, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer qbl.Drop()
			}
			for _, tc := range []struct {
				from *Session
				key  string
				want map[string]string
			}{
				{outside, "ns/one/q", map[string]string{"ns/one/q": "q"}},
				{outside, "ns/*/q", map[string]string{"ns/one/q": "q"}},
				{outside, "other/q", map[string]string{}},
				{inside, "r", map[string]string{"r": "ns/one/r"}},
				{inside, "ns/one/r", map[string]string{}},
			} {
				if got := getAll(t, tc.from, tc.key); fmt.Sprint(got) != fmt.Sprint(tc.want) {
					t.Errorf("Get(%s) = %v, want %v", tc.key, got, tc.want)
				}
			}
		})
	}
}

// The mock router shows the declarations' keys and sends some of its own.
func TestNamespaceDeclarations(t *testing.T) {
	router, s := openMockSession(t, fastReconnect, func(c *Config) { c.Namespace = "ns" })
	live, err := s.Liveliness().DeclareSubscriber(mustKeyExpr(t, "**"), NewFifoChannel[Sample](8), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer live.Drop()
	router.injectEntityDeclare(t, wire.IDDeclareToken, 0, 1, "elsewhere/t")
	router.injectEntityDeclare(t, wire.IDDeclareToken, 0, 2, "ns/t")
	router.injectEntityUndeclare(t, wire.IDUndeclareToken, 1, "")
	router.injectEntityUndeclare(t, wire.IDUndeclareToken, 2, "")
	ch := live.Handler().(<-chan Sample)
	for _, kind := range []SampleKind{SampleKindPut, SampleKindDelete} {
		if got := receive(t, ch, "token event"); got.KeyExpr().String() != "t" || got.Kind() != kind {
			t.Errorf("token event = %v on %s, want %v on t", got.Kind(), got.KeyExpr(), kind)
		}
	}
}

// Replies count only when their key is known to be in the namespace. An
// error needs no key, but must not be from outside either.
func TestNamespaceReplies(t *testing.T) {
	router, s := openMockSession(t, func(c *Config) { c.Namespace = "ns" })
	replies, err := s.Get(mustKeyExpr(t, "**"), &GetOptions{AcceptReplies: ReplyKeyExprAny})
	if err != nil {
		t.Fatal(err)
	}
	req := receive(t, router.requests, "REQUEST")
	for _, we := range []wire.WireExpr{{Suffix: "other/a"}, {Scope: 99, Mapping: true}, {}, {Suffix: "ns/a"}} {
		name := []byte(fmt.Sprint(we))
		for _, body := range []wire.ResponseBody{&wire.ReplyBody{Inner: &wire.PutBody{Payload: name}}, &wire.ErrBody{Payload: name}} {
			router.inject(t, &wire.Response{RequestID: req.requestID, KeyExpr: we, Body: body})
		}
	}
	router.injectResponseFinal(t, req.requestID)
	var got []string
	for r := range replies {
		if sample, ok := r.Sample(); ok {
			got = append(got, "sample on "+sample.KeyExpr().String())
		} else if payload, _, ok := r.Err(); ok {
			got = append(got, "error "+payload.String())
		}
	}
	want := []string{"error " + fmt.Sprint(wire.WireExpr{Scope: 99, Mapping: true}), "error " + fmt.Sprint(wire.WireExpr{}),
		"error " + fmt.Sprint(wire.WireExpr{Suffix: "ns/a"}), "sample on a"} // consolidation holds samples back
	if !slices.Equal(got, want) {
		t.Errorf("replies = %q, want %q", got, want)
	}
}

func TestNamespaceValidation(t *testing.T) {
	for _, ns := range []string{"*", "a/**", "a$*", "/a", "a//b", "a/"} {
		cfg := NewConfig().WithEndpoint("tcp/127.0.0.1:1")
		cfg.Namespace = ns
		// Nothing listens there, so any other error means it was accepted.
		if _, err := tryOpen(cfg); err == nil || !strings.Contains(err.Error(), "namespace") {
			t.Errorf("Open with the namespace %q = %v, want it rejected", ns, err)
		}
	}
	cfg, err := NewConfigFromString(`{namespace: "my/ns"}`)
	if err != nil || cfg.Namespace != "my/ns" {
		t.Errorf("namespace from JSON5 = %q, %v", cfg.Namespace, err)
	}
}
