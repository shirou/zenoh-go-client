//go:build interop && stress

package stress

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// TestScaleCrossPublish spins up 100 publishers on distinct keys and 100
// subscribers, each subscribing to the common wildcard. Every publish
// should fan out to all subscribers, so expected deliveries =
// nPublishers × nMessagesPerPub × nSubscribers. Loss rate is logged and
// a regression-catching upper bound (10 %) is enforced — local zenohd
// under CongestionControl=Block is expected to deliver all samples, but
// the loose bound accommodates GitHub runner variance.
func TestScaleCrossPublish(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const (
		nPublishers     = 100
		nSubscribers    = 100
		nMessagesPerPub = 10
	)

	subSession := openSession(t)
	defer subSession.Close()
	pubSession := openSession(t)
	defer pubSession.Close()

	wildKE, err := zenoh.NewKeyExpr("scale/cross/**")
	if err != nil {
		t.Fatalf("NewKeyExpr wild: %v", err)
	}

	expected := int64(nPublishers * nSubscribers * nMessagesPerPub)
	var received atomic.Int64
	done := make(chan struct{})
	var doneOnce sync.Once
	subs := make([]*zenoh.Subscriber, nSubscribers)
	for i := range nSubscribers {
		sub, err := subSession.DeclareSubscriber(wildKE, zenoh.Closure[zenoh.Sample]{
			Call: func(zenoh.Sample) {
				if received.Add(1) == expected {
					doneOnce.Do(func() { close(done) })
				}
			},
		})
		if err != nil {
			t.Fatalf("DeclareSubscriber[%d]: %v", i, err)
		}
		subs[i] = sub
	}
	t.Cleanup(func() {
		for _, s := range subs {
			s.Drop()
		}
	})

	// 100 D_SUBSCRIBER messages need a longer breather than the single-sub case.
	time.Sleep(zenohtest.SubPropagationDelay * 5)

	pubs := make([]*zenoh.Publisher, nPublishers)
	for i := range nPublishers {
		ke, err := zenoh.NewKeyExpr(fmt.Sprintf("scale/cross/%d", i))
		if err != nil {
			t.Fatalf("NewKeyExpr[%d]: %v", i, err)
		}
		p, err := pubSession.DeclarePublisher(ke, nil)
		if err != nil {
			t.Fatalf("DeclarePublisher[%d]: %v", i, err)
		}
		pubs[i] = p
	}
	t.Cleanup(func() {
		for _, p := range pubs {
			p.Drop()
		}
	})

	time.Sleep(zenohtest.SubPropagationDelay)

	block := &zenoh.PutOptions{
		CongestionControl: zenoh.CongestionControlBlock,
		HasCongestion:     true,
	}
	payload := zenoh.NewZBytesFromString("cross")

	var putErrs atomic.Int64
	var wg sync.WaitGroup
	wg.Add(nPublishers)
	start := time.Now()
	for _, p := range pubs {
		go func(p *zenoh.Publisher) {
			defer wg.Done()
			for range nMessagesPerPub {
				if err := p.Put(payload, block); err != nil {
					putErrs.Add(1)
					return
				}
			}
		}(p)
	}
	wg.Wait()
	sendDur := time.Since(start)
	if n := putErrs.Load(); n > 0 {
		t.Errorf("%d publisher Put errors (see warn log)", n)
	}

	select {
	case <-done:
	case <-time.After(60 * time.Second):
	}
	got := received.Load()
	loss := float64(expected-got) / float64(expected)
	t.Logf("cross publish: sent %d msgs in %v, received %d/%d deliveries, loss=%.4f",
		nPublishers*nMessagesPerPub, sendDur, got, expected, loss)
	if loss > 0.10 {
		t.Errorf("loss rate %.4f exceeds 10%% (missing %d of %d)", loss, expected-got, expected)
	}
}

// TestScaleSparseSubscription verifies that the router filters
// non-matching pushes before they reach the Go session, even under a
// sustained noise load. The session drops such pushes itself, so the
// subscriber could not tell; the session's receive counters can.
//
// Ordering matters: we send the target batch first so the assertion
// signal is captured on a healthy link. The noise burst follows; noise
// Puts tolerate ErrConnectionLost because zenohd 1.0.0's routing-thread
// panic on certain teardown patterns can drop the link mid-burst. The
// filter-correctness check still holds even if the router survives only
// long enough to process part of the noise.
func TestScaleSparseSubscription(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const (
		targetKey    = "scale/sparse/target"
		noiseKeyFmt  = "scale/sparse/noise/%d"
		nNoisePubs   = 10
		nNoisePerPub = 100
		nTargetPuts  = 5
		targetWindow = 5 * time.Second
		noiseSettle  = 500 * time.Millisecond
	)

	subSession := openSession(t)
	defer subSession.Close()
	pubSession := openSession(t)
	defer pubSession.Close()

	targetKE, err := zenoh.NewKeyExpr(targetKey)
	if err != nil {
		t.Fatalf("NewKeyExpr target: %v", err)
	}

	var targetHits atomic.Int64
	sub, err := subSession.DeclareSubscriber(targetKE, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) {
			if s.KeyExpr().String() == targetKey {
				targetHits.Add(1)
			}
		},
	})
	if err != nil {
		t.Fatalf("DeclareSubscriber: %v", err)
	}
	defer sub.Drop()

	time.Sleep(zenohtest.SubPropagationDelay)

	block := &zenoh.PutOptions{
		CongestionControl: zenoh.CongestionControlBlock,
		HasCongestion:     true,
	}
	payload := zenoh.NewZBytesFromString("x")

	received := func() uint64 { return subSession.Stats().Priorities[zenoh.PriorityData].RxMessages }
	before := received()
	for m := range nTargetPuts {
		if err := pubSession.Put(targetKE, payload, block); err != nil {
			t.Fatalf("target Put[%d] on healthy link: %v", m, err)
		}
	}

	// The counter must see the target samples, or it could not tell whether
	// noise arrived either.
	zenohtest.Await(t, "the target samples", targetWindow, func() bool {
		return targetHits.Load() >= nTargetPuts && received()-before >= nTargetPuts
	})

	before = received()
	var noiseSent atomic.Int64
	var wg sync.WaitGroup
	wg.Add(nNoisePubs)
	for i := range nNoisePubs {
		go func(i int) {
			defer wg.Done()
			ke, err := zenoh.NewKeyExpr(fmt.Sprintf(noiseKeyFmt, i))
			if err != nil {
				return
			}
			for range nNoisePerPub {
				if err := pubSession.Put(ke, payload, block); err == nil {
					noiseSent.Add(1)
				}
			}
		}(i)
	}
	wg.Wait()

	// Let any in-flight noise sample finish its routing round-trip before
	// we read the counter.
	time.Sleep(noiseSettle)

	leaked := received() - before
	sent := noiseSent.Load()
	t.Logf("sparse: noise leaks=%d (noise accepted=%d of %d)",
		leaked, sent, nNoisePubs*nNoisePerPub)
	if sent == 0 {
		t.Error("no noise was sent, so the filter was not exercised")
	}
	if leaked != 0 {
		t.Errorf("router delivered %d non-matching messages to the session", leaked)
	}
}

// TestScaleHighFrequencyThroughput drives a tight single-pub / single-sub
// loop with 10k messages to log the observed send + end-to-end throughput.
// Baseline measurement only — no pass/fail threshold beyond "all messages
// arrive within the grace period".
func TestScaleHighFrequencyThroughput(t *testing.T) {
	zenohtest.RequireZenohd(t)

	const (
		key       = "scale/highfreq"
		nMessages = 10_000
	)

	subSession := openSession(t)
	defer subSession.Close()
	pubSession := openSession(t)
	defer pubSession.Close()

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}

	var received atomic.Int64
	done := make(chan struct{})
	var once sync.Once
	sub, err := subSession.DeclareSubscriber(ke, zenoh.Closure[zenoh.Sample]{
		Call: func(zenoh.Sample) {
			if received.Add(1) == nMessages {
				once.Do(func() { close(done) })
			}
		},
	})
	if err != nil {
		t.Fatalf("DeclareSubscriber: %v", err)
	}
	defer sub.Drop()

	pub, err := pubSession.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatalf("DeclarePublisher: %v", err)
	}
	defer pub.Drop()

	time.Sleep(zenohtest.SubPropagationDelay)

	block := &zenoh.PutOptions{
		CongestionControl: zenoh.CongestionControlBlock,
		HasCongestion:     true,
	}
	payload := zenoh.NewZBytesFromString("msg")

	start := time.Now()
	for i := range nMessages {
		if err := pub.Put(payload, block); err != nil {
			t.Fatalf("Put[%d]: %v", i, err)
		}
	}
	sendDur := time.Since(start)

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("received %d/%d within 30s", received.Load(), nMessages)
	}
	e2eDur := time.Since(start)

	t.Logf("high-frequency: n=%d send=%v (%.0f msg/s) e2e=%v (%.0f msg/s)",
		nMessages,
		sendDur, float64(nMessages)/sendDur.Seconds(),
		e2eDur, float64(nMessages)/e2eDur.Seconds())
}
