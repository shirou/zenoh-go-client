package zenohext

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// samplesOf returns samples numbered first, first+1, ... from one source.
// A sample can only come from a subscriber, so they pass through one that
// takes this session's own traffic.
func samplesOf(t *testing.T, s *zenoh.Session, id zenoh.EntityGlobalId, first uint32, n int) []zenoh.Sample {
	t.Helper()
	ke := mustKeyExpr(t, "demo/x")
	sub, err := s.DeclareSubscriber(ke, zenoh.NewFifoChannel[zenoh.Sample](n), &zenoh.SubscriberOptions{AllowedOrigin: zenoh.LocalitySessionLocal})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()
	var out []zenoh.Sample
	for i := range n {
		if err := s.Put(ke, zenoh.ZBytes{}, &zenoh.PutOptions{
			AllowedDestination: zenoh.LocalitySessionLocal,
			SourceInfo:         zenoh.NewSourceInfo(id, first+uint32(i)), HasSourceInfo: true,
		}); err != nil {
			t.Fatal(err)
		}
		out = append(out, receive(t, sub.Handler().(<-chan zenoh.Sample), "sample"))
	}
	return out
}

// Whatever order live samples and replies come in, the output is in order,
// has no duplicates, and accounts for every sample after the first one,
// across the wrap-around of the numbers.
func TestReordererOutput(t *testing.T) {
	s := open(t, zenoh.Config{Mode: zenoh.ModePeer, ListenEndpoints: []string{freeEndpoint(t)}})
	const n = 12
	first := uint32(0xFFFF_FFFF - n/2)
	id := zenoh.NewEntityGlobalId(s.ZId(), 1)
	samples := samplesOf(t, s, id, first, n)

	for seed := range uint64(3000) {
		rng := rand.New(rand.NewPCG(seed, 0))
		var got []uint32
		missed, last := 0, uint32(0)
		history := rng.IntN(2) == 0
		r := newReorderer(true, rng.IntN(4), func(smp zenoh.Sample) {
			si, _ := smp.SourceInfo()
			got = append(got, si.Sn())
			last = si.Sn()
		}, func(m Miss) { missed += int(m.Nb) })
		if history {
			r.globalQueries++
		}
		log := []string{fmt.Sprintf("history=%v max=%d", history, r.maxHistory)}

		// Live samples keep their order but some are lost.
		var queued []int // replies of the recovery query in flight
		for i := range n {
			if rng.IntN(4) > 0 {
				log = append(log, fmt.Sprint("live ", i))
				st, _ := r.add(samples[i], time.Time{})
				if st.delivered && st.queries == 0 && len(st.held) > 0 {
					st.queries++
					for j := range i {
						if rng.IntN(4) > 0 {
							queued = append(queued, j)
						}
					}
				}
			}
			for len(queued) > 0 && rng.IntN(2) == 0 {
				log = append(log, fmt.Sprint("reply ", queued[0]))
				r.add(samples[queued[0]], time.Time{})
				if queued = queued[1:]; len(queued) == 0 {
					r.sourceQueryDone(numberedSource(id))
				}
			}
			if history && rng.IntN(3) == 0 {
				history = false
				r.globalQueryDone()
			}
		}
		for _, j := range queued {
			r.add(samples[j], time.Time{})
		}
		for _, st := range r.sources {
			for st.queries > 0 {
				r.sourceQueryDone(numberedSource(id))
			}
		}
		if history {
			r.globalQueryDone()
		}

		if !slices.IsSortedFunc(got, snCompare) || len(slices.Compact(slices.Clone(got))) != len(got) {
			t.Fatalf("seed %d: delivered %v out of order\n%v", seed, got, log)
		}
		if len(got) > 0 {
			if total := int(last-got[0]) + 1; len(got)+missed != total {
				t.Fatalf("seed %d: delivered %v and reported %d missing of %d\n%v", seed, got, missed, total, log)
			}
		}
		for _, st := range r.sources {
			if len(st.held) > 0 {
				t.Fatalf("seed %d: %d samples were never delivered\n%v", seed, len(st.held), log)
			}
		}
	}
}

func TestReordererExpire(t *testing.T) {
	s := open(t, zenoh.Config{Mode: zenoh.ModePeer, ListenEndpoints: []string{freeEndpoint(t)}})
	r := newReorderer(true, 0, func(zenoh.Sample) {}, func(Miss) {})
	start := time.Now()
	stopped := false
	for eid := range uint32(4) {
		id := zenoh.NewEntityGlobalId(s.ZId(), eid)
		st, _ := r.add(samplesOf(t, s, id, 0, 1)[0], start)
		switch eid {
		case 0:
			st.stopPoll = func() { stopped = true }
		case 1:
			st.alive = true
		case 2:
			st.queries = 1
		case 3:
			st.lastUsed = start.Add(time.Minute)
		}
	}
	r.expire(start.Add(time.Second))
	if len(r.sources) != 3 || !stopped {
		t.Errorf("%d sources left (want 3), periodic queries stopped = %v", len(r.sources), stopped)
	}
	if _, ok := r.sources[numberedSource(zenoh.NewEntityGlobalId(s.ZId(), 0))]; ok {
		t.Error("the silent source is still there")
	}
}
