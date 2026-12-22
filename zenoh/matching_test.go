package zenoh

import (
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/internal/wire"
)

// waitMatching receives the next MatchingStatus on ch or fails the test.
func waitMatching(t *testing.T, ch <-chan MatchingStatus, want bool) {
	t.Helper()
	got := receive(t, ch, "MatchingStatus")
	if got.Matching != want {
		t.Fatalf("MatchingStatus = %v, want Matching=%v", got, want)
	}
}

func TestPublisherInterestSentOnDeclare(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/foo")
	pub, err := sess.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Drop()

	obs := receive(t, router.interests, "INTEREST")
	if obs.mode != wire.InterestModeCurrentFuture {
		t.Errorf("mode = %v, want CurrentFuture", obs.mode)
	}
	if !obs.filter.Subscribers || !obs.filter.KeyExprs {
		t.Errorf("filter = %+v, want K+S", obs.filter)
	}
	if obs.key != "demo/foo" {
		t.Errorf("restricted key = %q, want demo/foo", obs.key)
	}
}

func TestPublisherInterestFinalOnDrop(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/foo")
	pub, _ := sess.DeclarePublisher(ke, nil)

	// Drain the CurrentFuture interest.
	receive(t, router.interests, "INTEREST")
	pub.Drop()

	obs := receive(t, router.interests, "INTEREST")
	if !obs.final {
		t.Errorf("expected INTEREST Final, got %+v", obs)
	}
}

func TestMatchingListener_InitialSnapshotDelivery(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/foo")
	pub, err := sess.DeclarePublisher(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Drop()

	obs := receive(t, router.interests, "INTEREST")
	fifo := NewFifoChannel[MatchingStatus](8)
	listener, err := pub.DeclareMatchingListener(fifo)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Drop()

	// Inject a current subscriber then DeclareFinal. The listener should
	// receive exactly one delivery with Matching=true.
	router.injectEntityDeclare(t, wire.IDDeclareSubscriber, obs.id, 11, "demo/foo")
	router.injectDeclareFinal(t, obs.id)

	waitMatching(t, listener.Handler(), true)

	// Passive undeclare → 1→0 transition fires Matching=false.
	router.injectEntityUndeclare(t, wire.IDUndeclareSubscriber, 11, "demo/foo")
	waitMatching(t, listener.Handler(), false)
}

func TestMatchingListener_NoCurrentThenArrival(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/foo")
	pub, _ := sess.DeclarePublisher(ke, nil)
	defer pub.Drop()
	obs := receive(t, router.interests, "INTEREST")

	listener, _ := pub.DeclareMatchingListener(NewFifoChannel[MatchingStatus](8))
	defer listener.Drop()

	// Empty snapshot → first delivery is Matching=false.
	router.injectDeclareFinal(t, obs.id)
	waitMatching(t, listener.Handler(), false)

	// Fresh D_SUBSCRIBER arrives → 0→1 fires Matching=true.
	router.injectEntityDeclare(t, wire.IDDeclareSubscriber, 0, 77, "demo/foo")
	waitMatching(t, listener.Handler(), true)
}

func TestMatchingListener_MultiplePerPublisher(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/foo")
	pub, _ := sess.DeclarePublisher(ke, nil)
	defer pub.Drop()
	obs := receive(t, router.interests, "INTEREST")

	a, _ := pub.DeclareMatchingListener(NewFifoChannel[MatchingStatus](4))
	defer a.Drop()
	b, _ := pub.DeclareMatchingListener(NewFifoChannel[MatchingStatus](4))
	defer b.Drop()

	router.injectEntityDeclare(t, wire.IDDeclareSubscriber, obs.id, 11, "demo/foo")
	router.injectDeclareFinal(t, obs.id)

	waitMatching(t, a.Handler(), true)
	waitMatching(t, b.Handler(), true)
}

func TestQuerierMatchingListener(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/bar")
	q, err := sess.DeclareQuerier(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Drop()

	obs := receive(t, router.interests, "INTEREST")
	if !obs.filter.Queryables {
		t.Fatalf("querier interest filter = %+v, want Queryables", obs.filter)
	}

	listener, _ := q.DeclareMatchingListener(NewFifoChannel[MatchingStatus](4))
	defer listener.Drop()

	router.injectEntityDeclare(t, wire.IDDeclareQueryable, obs.id, 99, "demo/bar")
	router.injectDeclareFinal(t, obs.id)
	waitMatching(t, listener.Handler(), true)
}

func TestMatchingListener_GetMatchingStatus(t *testing.T) {
	router, sess := openMockSession(t)

	ke, _ := NewKeyExpr("demo/foo")
	pub, _ := sess.DeclarePublisher(ke, nil)
	defer pub.Drop()
	obs := receive(t, router.interests, "INTEREST")

	got, err := pub.GetMatchingStatus()
	if err != nil || got.Matching {
		t.Fatalf("pre-snapshot: %+v err=%v, want {false}", got, err)
	}

	router.injectEntityDeclare(t, wire.IDDeclareSubscriber, obs.id, 1, "demo/foo")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		got, _ = pub.GetMatchingStatus()
		if got.Matching {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !got.Matching {
		t.Fatal("after declare: expected Matching=true")
	}

	pub.Drop()
	if _, err := pub.GetMatchingStatus(); err == nil {
		t.Fatal("GetMatchingStatus on dropped publisher should error")
	}
}
