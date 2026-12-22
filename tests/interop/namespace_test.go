//go:build interop

package interop

import (
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// zenohd replaces keys by ids of its own or of ours, in both of which the
// namespace has to be found.
func TestNamespaceThroughRouter(t *testing.T) {
	zenohtest.RequireZenohd(t)
	inside := openGoSession(t, func(c *zenoh.Config) { c.Namespace = "interop/ns" })
	defer inside.Close()
	outside := openGoSession(t)
	defer outside.Close()

	ke := func(s string) zenoh.KeyExpr {
		t.Helper()
		k, err := zenoh.NewKeyExpr(s)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	type side struct {
		name    string
		session *zenoh.Session
		prefix  string // of the keys as this session names them
		ch      <-chan zenoh.Sample
		live    <-chan zenoh.Sample
	}
	sides := []*side{{name: "inside", session: inside}, {name: "outside", session: outside, prefix: "interop/ns/"}}
	for _, s := range sides {
		sub, err := s.session.DeclareSubscriber(ke(s.prefix+"data/**"), zenoh.NewFifoChannel[zenoh.Sample](16),
			&zenoh.SubscriberOptions{AllowedOrigin: zenoh.LocalityRemote})
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Drop()
		s.ch = sub.Handler().(<-chan zenoh.Sample)
		live, err := s.session.Liveliness().DeclareSubscriber(ke(s.prefix+"live/*"), zenoh.NewFifoChannel[zenoh.Sample](4), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer live.Drop()
		s.live = live.Handler().(<-chan zenoh.Sample)
		qbl, err := s.session.DeclareQueryable(ke(s.prefix+"query/"+s.name), func(q *zenoh.Query) {
			if err := q.Reply(ke(s.prefix+"query/"+s.name), zenoh.NewZBytesFromString(s.name), nil); err != nil {
				t.Errorf("Reply: %v", err)
			}
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer qbl.Drop()
	}
	time.Sleep(zenohtest.SubPropagationDelay)

	for i, from := range sides {
		to := sides[1-i]
		check := func(s zenoh.Sample, key string) {
			t.Helper()
			if got := s.KeyExpr().String(); got != to.prefix+key {
				t.Errorf("from %s: %s got key %s, want %s", from.name, to.name, got, to.prefix+key)
			}
		}
		if err := from.session.Put(ke(from.prefix+"data/put"), zenoh.NewZBytesFromString("put"), nil); err != nil {
			t.Fatal(err)
		}
		check(requireSample(t, to.ch, "put"), "data/put")

		pub, err := from.session.DeclarePublisher(ke(from.prefix+"data/pub/"+from.name), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer pub.Drop()
		time.Sleep(zenohtest.SubPropagationDelay)
		if st, err := pub.GetMatchingStatus(); err != nil || !st.Matching {
			t.Errorf("%s: matching status = %+v, %v", from.name, st, err)
		}
		for range 2 {
			if err := pub.Put(zenoh.NewZBytesFromString("pub"), nil); err != nil {
				t.Fatal(err)
			}
			check(requireSample(t, to.ch, "pub"), "data/pub/"+from.name)
		}

		token, err := from.session.Liveliness().DeclareToken(ke(from.prefix+"live/"+from.name), nil)
		if err != nil {
			t.Fatal(err)
		}
		// Recent zenohd versions also report a session's own tokens to it.
		nextToken := func() zenoh.Sample {
			t.Helper()
			for {
				if s := requireSample(t, to.live, ""); s.KeyExpr().String() != to.prefix+"live/"+to.name {
					return s
				}
			}
		}
		check(nextToken(), "live/"+from.name)
		token.Drop()
		s := nextToken()
		check(s, "live/"+from.name)
		if s.Kind() != zenoh.SampleKindDelete {
			t.Errorf("second token event is %v, want Delete", s.Kind())
		}

		replies, err := to.session.Get(ke(to.prefix+"query/*"), &zenoh.GetOptions{
			AllowedDestination: zenoh.LocalityRemote, Target: zenoh.QueryTargetAll, HasTarget: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for r := range replies {
			if s, ok := r.Sample(); ok {
				n++
				check(s, "query/"+from.name)
			}
		}
		if n != 1 {
			t.Errorf("%s got %d replies from %s, want 1", to.name, n, from.name)
		}
	}
}
