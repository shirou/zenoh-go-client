//go:build interop

package interop

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

func TestGoGetValuePyQueryable(t *testing.T) {
	zenohtest.RequireZenohd(t)
	const key = "interop/value/go2py"
	qbl := startPython(t, "python_queryable.py", "--key", key, "--echo-value")
	defer qbl.close(t)
	qbl.waitFor(t, readyMarker, readyTimeout)

	session := openGoSession(t)
	defer session.Close()
	time.Sleep(zenohtest.SubPropagationDelay)
	ke, _ := zenoh.NewKeyExpr(key)

	for _, tc := range []struct {
		opts              zenoh.GetOptions
		payload, encoding string // "" = none
	}{
		{zenoh.GetOptions{}, "", ""},
		{zenoh.GetOptions{
			Payload: zenoh.NewZBytesFromString(`{"a":1}`), HasPayload: true,
			Encoding: zenoh.EncodingApplicationJson.WithSchema("v1"), HasEncoding: true,
		}, `{"a":1}`, "application/json;v1"},
	} {
		replies, err := session.Get(ke, &tc.opts)
		if err != nil {
			t.Fatal(err)
		}
		if got := zenohtest.CollectPayloads(t, replies, ioTimeout); len(got) != 1 {
			t.Errorf("replies = %q, want one", got)
		}
		var rec struct {
			Payload  *string `json:"query_payload"`
			Encoding *string `json:"query_encoding"`
		}
		if err := json.Unmarshal([]byte(qbl.readLine(t, ioTimeout)), &rec); err != nil {
			t.Fatal(err)
		}
		if tc.payload == "" {
			if rec.Payload != nil {
				t.Errorf("python saw payload %q, want none", *rec.Payload)
			}
			continue
		}
		if rec.Payload == nil || *rec.Payload != base64.StdEncoding.EncodeToString([]byte(tc.payload)) {
			t.Errorf("python saw payload %v, want %q", rec.Payload, tc.payload)
		}
		if rec.Encoding == nil || *rec.Encoding != tc.encoding {
			t.Errorf("python saw encoding %v, want %q", rec.Encoding, tc.encoding)
		}
	}
}

func TestPyGetValueGoQueryable(t *testing.T) {
	zenohtest.RequireZenohd(t)
	const key = "interop/value/py2go"
	session := openGoSession(t)
	defer session.Close()
	ke, _ := zenoh.NewKeyExpr(key)
	// The reply returns what the queryable saw.
	qbl, err := session.DeclareQueryable(ke, func(q *zenoh.Query) {
		payload, _ := q.Payload()
		opts := &zenoh.QueryReplyOptions{}
		opts.Encoding, opts.HasEncoding = q.Encoding()
		if err := q.Reply(ke, payload, opts); err != nil {
			t.Errorf("Reply: %v", err)
		}
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer qbl.Drop()
	time.Sleep(zenohtest.SubPropagationDelay)

	get := startPython(t, "python_get.py", "--key", key, "--payload", "question", "--encoding", "text/plain;utf-8")
	defer get.close(t)
	get.waitFor(t, readyMarker, readyTimeout)
	rec, payload := decodeRecord(t, get.readLine(t, ioTimeout))
	if string(payload) != "question" || rec.Encoding != "text/plain;utf-8" {
		t.Errorf("queryable saw %q as %q", payload, rec.Encoding)
	}
	get.waitFor(t, doneMarker, ioTimeout)
}

// Python gets an answer that is sent some time after the query was received.
func TestPyGetGoDeferredReply(t *testing.T) {
	zenohtest.RequireZenohd(t)
	const key = "interop/deferred/py2go"
	session := openGoSession(t)
	defer session.Close()
	ke, _ := zenoh.NewKeyExpr(key)
	qbl, err := session.DeclareQueryableWithHandler(ke, zenoh.NewFifoChannel[*zenoh.Query](1), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer qbl.Drop()
	time.Sleep(zenohtest.SubPropagationDelay)

	get := startPython(t, "python_get.py", "--key", key)
	defer get.close(t)
	get.waitFor(t, readyMarker, readyTimeout)
	select {
	case q := <-qbl.Handler():
		time.Sleep(200 * time.Millisecond)
		if err := q.Reply(ke, zenoh.NewZBytesFromString("later"), nil); err != nil {
			t.Error(err)
		}
		q.Drop()
	case <-time.After(ioTimeout):
		t.Fatal("no query")
	}
	if _, payload := decodeRecord(t, get.readLine(t, ioTimeout)); string(payload) != "later" {
		t.Errorf("python got %q", payload)
	}
	get.waitFor(t, doneMarker, ioTimeout)
}

func requireSample(t *testing.T, ch <-chan zenoh.Sample, want string) zenoh.Sample {
	t.Helper()
	select {
	case s := <-ch:
		if got := s.Payload().String(); got != want {
			t.Fatalf("got sample %q, want %q", got, want)
		}
		return s
	case <-time.After(ioTimeout):
		t.Fatalf("no sample, want %q", want)
		panic("unreachable")
	}
}

// zenohd decides with its own matching which keys reach a "$*" subscriber.
func TestSubChunkWildcardThroughRouter(t *testing.T) {
	zenohtest.RequireZenohd(t)
	subSession, pubSession := openGoSession(t), openGoSession(t)
	defer subSession.Close()
	defer pubSession.Close()

	ke, err := zenoh.NewKeyExpr("interop/subchunk/room$*/temp")
	if err != nil {
		t.Fatal(err)
	}
	sub, err := subSession.DeclareSubscriber(ke, zenoh.NewFifoChannel[zenoh.Sample](8))
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()
	time.Sleep(zenohtest.SubPropagationDelay)
	for _, room := range []string{"hall", "room1", "aroom", "room"} {
		key, _ := zenoh.NewKeyExpr("interop/subchunk/" + room + "/temp")
		if err := pubSession.Put(key, zenoh.NewZBytesFromString(room), nil); err != nil {
			t.Fatal(err)
		}
	}
	ch := sub.Handler().(<-chan zenoh.Sample)
	requireSample(t, ch, "room1")
	requireSample(t, ch, "room")
}
