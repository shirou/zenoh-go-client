//go:build interop

package interop

import (
	"fmt"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// TestGoLaneMetadata covers every (Priority × CongestionControl × express)
// combination the library exposes, one Put per combination, and asserts the
// Python subscriber observes the metadata that was set.
//
// Excludes PriorityControl (wire value 0) because it is reserved for the
// library's control plane.
func TestGoLaneMetadata(t *testing.T) {
	zenohtest.RequireZenohd(t)

	priorities := []zenoh.Priority{
		zenoh.PriorityRealTime,
		zenoh.PriorityInteractiveHigh,
		zenoh.PriorityInteractiveLow,
		zenoh.PriorityDataHigh,
		zenoh.PriorityData,
		zenoh.PriorityDataLow,
		zenoh.PriorityBackground,
	}
	congestions := []zenoh.CongestionControl{
		zenoh.CongestionControlDrop,
		zenoh.CongestionControlBlock,
	}

	type combo struct {
		priority zenoh.Priority
		cc       zenoh.CongestionControl
		express  bool
	}
	emissions := make([]combo, 0, 2*len(priorities)*len(congestions))
	for _, p := range priorities {
		for _, c := range congestions {
			emissions = append(emissions, combo{p, c, false}, combo{p, c, true})
		}
	}

	const key = "interop/lane_matrix"
	sub := startPython(t, "python_sub.py",
		"--key", key, "--count", fmt.Sprint(len(emissions)))
	defer sub.close(t)
	sub.waitFor(t, readyMarker, readyTimeout)

	session := openGoSession(t)
	defer session.Close()

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatalf("NewKeyExpr: %v", err)
	}
	pub, err := session.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatalf("DeclarePublisher: %v", err)
	}
	defer pub.Drop()
	time.Sleep(zenohtest.SubPropagationDelay)

	payloadFor := func(c combo) string {
		return fmt.Sprintf("p=%d,c=%d,x=%v", int(c.priority), int(c.cc), c.express)
	}

	for _, c := range emissions {
		opts := &zenoh.PutOptions{
			// The default priority is left unset, as most callers do.
			Priority: c.priority, HasPriority: c.priority != zenoh.PriorityDefault,
			CongestionControl: c.cc, HasCongestion: true,
			IsExpress: c.express,
		}
		if err := pub.Put(zenoh.NewZBytesFromString(payloadFor(c)), opts); err != nil {
			t.Fatalf("Put(%s): %v", payloadFor(c), err)
		}
	}

	type obs struct {
		priority int
		cong     int
		express  bool
	}
	got := make(map[string]obs, len(emissions))
	for i := 0; i < len(emissions); i++ {
		line := sub.readLine(t, ioTimeout)
		if line == doneMarker {
			t.Fatalf("DONE before %d samples (got %d)", len(emissions), i)
		}
		rec, payload := decodeRecord(t, line)
		if rec.Priority == nil || rec.Congestion == nil || rec.Express == nil {
			t.Fatalf("%s: missing priority/congestion/express in JSON: %+v", string(payload), rec)
		}
		got[string(payload)] = obs{*rec.Priority, *rec.Congestion, *rec.Express}
	}
	sub.waitFor(t, doneMarker, ioTimeout)

	for _, c := range emissions {
		want := payloadFor(c)
		g, ok := got[want]
		if !ok {
			t.Errorf("missing emission %q", want)
			continue
		}
		if g.priority != int(c.priority) {
			t.Errorf("%s: priority=%d, want %d", want, g.priority, int(c.priority))
		}
		if g.cong != int(c.cc) {
			t.Errorf("%s: congestion=%d, want %d", want, g.cong, int(c.cc))
		}
		if g.express != c.express {
			t.Errorf("%s: express=%v, want %v", want, g.express, c.express)
		}
	}
}
