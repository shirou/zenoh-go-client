//go:build interop

package interop

import (
	"fmt"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
	"github.com/shirou/zenoh-go-client/zenoh/zenohext"
)

const advancedHeartbeat = 200 * time.Millisecond

// Each case subscribes after the samples were published, so they can only
// come from the publisher's cache: asked for as history, or because a
// heartbeat gave the number of the last sample.
var advancedCases = []struct {
	name     string
	history  bool
	recovery bool
}{
	{name: "history", history: true},
	{name: "recovery", recovery: true},
}

// observe subscribes to key in a session of its own, and returns a function
// that waits until zenohd has routed the sample with the given payload. An
// advanced subscriber declared before that could get the samples live; neither
// a Put nor READY of the Python publisher waits for it.
func observe(t *testing.T, session *zenoh.Session, key string) func(last string) {
	t.Helper()
	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatal(err)
	}
	observer := openGoSession(t)
	t.Cleanup(func() { observer.Close() })
	sub, err := observer.DeclareSubscriber(ke, zenoh.NewFifoChannel[zenoh.Sample](16))
	if err != nil {
		t.Fatal(err)
	}
	awaitSubscriber(t, session, ke)
	return func(last string) {
		t.Helper()
		samples := sub.Handler().(<-chan zenoh.Sample)
		deadline := time.After(ioTimeout)
		for {
			select {
			case s := <-samples:
				if s.Payload().String() == last {
					return
				}
			case <-deadline:
				t.Fatalf("zenohd did not route %q within %v", last, ioTimeout)
			}
		}
	}
}

func TestPyAdvancedPubGoSub(t *testing.T) {
	zenohtest.RequireZenohd(t)
	for _, tc := range advancedCases {
		t.Run(tc.name, func(t *testing.T) {
			key := "interop/adv/py2go/" + tc.name
			session := openGoSession(t)
			defer session.Close()
			awaitPublished := observe(t, session, key)

			pub := startPython(t, "python_advanced_pub.py", "--key", key, "--count", "5", "--cache", "3")
			defer pub.close(t)
			pub.waitFor(t, readyMarker, readyTimeout)
			awaitPublished("msg-4")

			opts := &zenohext.AdvancedSubscriberOptions{}
			if tc.history {
				opts.History = &zenohext.AdvancedSubscriberHistoryOptions{DetectLatePublishers: true}
			}
			if tc.recovery {
				opts.Recovery = &zenohext.AdvancedSubscriberRecoveryOptions{
					LastSampleMissDetection: zenohext.LastSampleMissDetectionModeHeartbeat(),
				}
			}
			ke, err := zenoh.NewKeyExpr("interop/adv/py2go/*")
			if err != nil {
				t.Fatal(err)
			}
			sub, err := zenohext.Ext(session).DeclareAdvancedSubscriber(ke, zenoh.NewFifoChannel[zenoh.Sample](16), opts)
			if err != nil {
				t.Fatal(err)
			}
			defer sub.Drop()
			for i := 2; i < 5; i++ {
				s := requireSample(t, sub.Handler().(<-chan zenoh.Sample), fmt.Sprintf("msg-%d", i))
				if si, ok := s.SourceInfo(); !ok || si.Sn() != uint32(i) {
					t.Errorf("sample %d has source info %+v, %v", i, si, ok)
				}
			}
		})
	}
}

func TestGoAdvancedPubPySub(t *testing.T) {
	zenohtest.RequireZenohd(t)
	for _, tc := range advancedCases {
		t.Run(tc.name, func(t *testing.T) {
			session := openGoSession(t)
			defer session.Close()
			key := "interop/adv/go2py/" + tc.name
			ke, err := zenoh.NewKeyExpr(key)
			if err != nil {
				t.Fatal(err)
			}
			pub, err := zenohext.Ext(session).DeclareAdvancedPublisher(ke, &zenohext.AdvancedPublisherOptions{
				Cache: &zenohext.AdvancedPublisherCacheOptions{MaxSamples: 3},
				SampleMissDetection: &zenohext.AdvancedPublisherSampleMissDetectionOptions{
					HeartbeatMode: zenohext.HeartbeatModePeriodic(advancedHeartbeat),
				},
				PublisherDetection: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer pub.Drop()
			awaitPublished := observe(t, session, key)
			put := func(i int) {
				t.Helper()
				if err := pub.Put(zenoh.NewZBytesFromString(fmt.Sprintf("msg-%d", i)), nil); err != nil {
					t.Fatal(err)
				}
			}
			for i := range 5 {
				put(i)
			}
			awaitPublished("msg-4")

			sub := startPython(t, "python_advanced_sub.py", "--key", key, "--count", "4", "--"+tc.name)
			defer sub.close(t)
			sub.waitFor(t, readyMarker, readyTimeout)
			for i := 2; i < 6; i++ {
				if i == 5 {
					put(i) // continues live
				}
				rec, payload := decodeRecord(t, sub.readLine(t, ioTimeout))
				if want := fmt.Sprintf("msg-%d", i); string(payload) != want {
					t.Fatalf("python got %q, want %q", payload, want)
				}
				if rec.Timestamp == nil || rec.Timestamp.ZID != session.ZId().String() {
					t.Errorf("sample %d has timestamp %+v, want one of %s", i, rec.Timestamp, session.ZId())
				}
			}
			sub.waitFor(t, doneMarker, ioTimeout)
		})
	}
}
