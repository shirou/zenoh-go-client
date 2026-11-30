//go:build interop

package interop

import (
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// These tests pin that the attachment travels in the extension the
// reference implementation reads: a wrong extension ID is skipped
// silently by the receiver (M=0), so only a cross-implementation check
// catches it.

func requirePyAttachment(t *testing.T, att *string, want string) {
	t.Helper()
	if att == nil {
		t.Fatalf("python saw no attachment, want %q", want)
	}
	got, err := base64.StdEncoding.DecodeString(*att)
	if err != nil {
		t.Fatalf("b64 %q: %v", *att, err)
	}
	if string(got) != want {
		t.Errorf("python saw attachment %q, want %q", got, want)
	}
}

func requireGoAttachment(t *testing.T, att zenoh.ZBytes, ok bool, want string) {
	t.Helper()
	if !ok {
		t.Fatalf("go saw no attachment, want %q", want)
	}
	if att.String() != want {
		t.Errorf("go saw attachment %q, want %q", att.String(), want)
	}
}

// TestGoPutAttachmentPySub covers PUT (ext 0x3) and DEL (ext 0x2).
func TestGoPutAttachmentPySub(t *testing.T) {
	requireZenohd(t)
	const key = "interop/att/go2py"

	sub := startPython(t, "python_sub.py", "--key", key, "--count", "2")
	defer sub.close(t)
	sub.waitFor(t, readyMarker, readyTimeout)

	session := openGoSession(t)
	defer session.Close()
	ke, _ := zenoh.NewKeyExpr(key)
	time.Sleep(subPropagationDelay)

	if err := session.Put(ke, zenoh.NewZBytesFromString("v"), &zenoh.PutOptions{
		Attachment: zenoh.NewZBytesFromString("put-att"), HasAttachment: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := session.Delete(ke, &zenoh.PutOptions{
		Attachment: zenoh.NewZBytesFromString("del-att"), HasAttachment: true,
	}); err != nil {
		t.Fatal(err)
	}

	rec, _ := decodeRecord(t, sub.readLine(t, ioTimeout))
	if rec.SampleKind() != zenoh.SampleKindPut {
		t.Fatalf("first sample kind = %v, want Put", rec.SampleKind())
	}
	requirePyAttachment(t, rec.Attachment, "put-att")
	rec, _ = decodeRecord(t, sub.readLine(t, ioTimeout))
	if rec.SampleKind() != zenoh.SampleKindDelete {
		t.Fatalf("second sample kind = %v, want Delete", rec.SampleKind())
	}
	requirePyAttachment(t, rec.Attachment, "del-att")
	sub.waitFor(t, doneMarker, ioTimeout)
}

func TestPyPutAttachmentGoSub(t *testing.T) {
	requireZenohd(t)
	const key = "interop/att/py2go"

	session := openGoSession(t)
	defer session.Close()
	ke, _ := zenoh.NewKeyExpr(key)
	ch := make(chan zenoh.Sample, 2)
	sub, err := session.DeclareSubscriber(ke, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) {
			select {
			case ch <- s:
			default:
				t.Errorf("unexpected extra sample on %s", s.KeyExpr())
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()

	pub := startPython(t, "python_pub.py", "--key", key, "--attachment", "py-att")
	defer pub.close(t)
	pub.waitFor(t, readyMarker, readyTimeout)
	time.Sleep(subPropagationDelay)
	pub.signalGo(t)

	select {
	case s := <-ch:
		att, ok := s.Attachment()
		requireGoAttachment(t, att, ok, "py-att")
	case <-time.After(ioTimeout):
		t.Fatal("no sample from python")
	}
	pub.waitFor(t, doneMarker, ioTimeout)
}

// TestPyDeleteAttachmentGoSub covers decoding DEL (ext 0x2) sent by the
// reference implementation.
func TestPyDeleteAttachmentGoSub(t *testing.T) {
	requireZenohd(t)
	const key = "interop/att/py2go/del"

	session := openGoSession(t)
	defer session.Close()
	ke, _ := zenoh.NewKeyExpr(key)
	ch := make(chan zenoh.Sample, 1)
	sub, err := session.DeclareSubscriber(ke, zenoh.Closure[zenoh.Sample]{
		Call: func(s zenoh.Sample) {
			select {
			case ch <- s:
			default:
				t.Errorf("unexpected extra sample on %s", s.KeyExpr())
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()

	pub := startPython(t, "python_pub.py", "--key", key, "--delete", "--attachment", "py-del-att")
	defer pub.close(t)
	pub.waitFor(t, readyMarker, readyTimeout)
	time.Sleep(subPropagationDelay)
	pub.signalGo(t)

	select {
	case s := <-ch:
		if s.Kind() != zenoh.SampleKindDelete {
			t.Fatalf("kind = %v, want Delete", s.Kind())
		}
		att, ok := s.Attachment()
		requireGoAttachment(t, att, ok, "py-del-att")
	case <-time.After(ioTimeout):
		t.Fatal("no delete from python")
	}
	pub.waitFor(t, doneMarker, ioTimeout)
}

// TestGoGetAttachmentPyQueryable covers the QUERY attachment (ext 0x5)
// and the reply's PUT (ext 0x3) and DEL (ext 0x2) attachments. Each reply
// kind gets its own key: the default consolidation keeps one reply per key.
func TestGoGetAttachmentPyQueryable(t *testing.T) {
	requireZenohd(t)
	for _, tc := range []struct {
		name   string
		pyArgs []string
		want   zenoh.SampleKind
	}{
		{"put", nil, zenoh.SampleKindPut},
		{"del", []string{"--reply-delete"}, zenoh.SampleKindDelete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := "interop/att/g2pqbl/" + tc.name
			args := append([]string{"--key", key, "--echo-attachment", "--reply-attachment", "reply-att"}, tc.pyArgs...)
			qbl := startPython(t, "python_queryable.py", args...)
			defer qbl.close(t)
			qbl.waitFor(t, readyMarker, readyTimeout)

			session := openGoSession(t)
			defer session.Close()
			time.Sleep(subPropagationDelay)

			ke, _ := zenoh.NewKeyExpr(key)
			replies, err := session.Get(ke, &zenoh.GetOptions{
				Attachment: zenoh.NewZBytesFromString("query-att"), HasAttachment: true,
			})
			if err != nil {
				t.Fatal(err)
			}

			var echo struct {
				QueryAttachment *string `json:"query_attachment"`
			}
			if err := json.Unmarshal([]byte(qbl.readLine(t, ioTimeout)), &echo); err != nil {
				t.Fatal(err)
			}
			requirePyAttachment(t, echo.QueryAttachment, "query-att")

			if n := drainReplyAttachments(t, replies, tc.want, "reply-att"); n != 1 {
				t.Errorf("got %d replies, want 1", n)
			}
		})
	}
}

// drainReplyAttachments reads replies until the channel closes, requiring
// each to be a sample of kind carrying want, and returns how many it read.
func drainReplyAttachments(t *testing.T, replies <-chan zenoh.Reply, kind zenoh.SampleKind, want string) int {
	t.Helper()
	deadline := time.After(ioTimeout)
	n := 0
	for {
		select {
		case r, ok := <-replies:
			if !ok {
				return n
			}
			n++
			s, isSample := r.Sample()
			if !isSample {
				t.Fatal("error reply")
			}
			if s.Kind() != kind {
				t.Errorf("reply kind = %v, want %v", s.Kind(), kind)
			}
			att, has := s.Attachment()
			requireGoAttachment(t, att, has, want)
		case <-deadline:
			t.Fatal("timeout waiting for replies")
			return n
		}
	}
}

func TestPyGetAttachmentGoQueryable(t *testing.T) {
	requireZenohd(t)
	for _, tc := range []struct {
		name  string
		reply func(q *zenoh.Query, ke zenoh.KeyExpr, opts *zenoh.QueryReplyOptions) error
		want  zenoh.SampleKind
	}{
		{"put", func(q *zenoh.Query, ke zenoh.KeyExpr, o *zenoh.QueryReplyOptions) error {
			return q.Reply(ke, zenoh.NewZBytesFromString("pong"), o)
		}, zenoh.SampleKindPut},
		{"del", func(q *zenoh.Query, ke zenoh.KeyExpr, o *zenoh.QueryReplyOptions) error {
			return q.ReplyDel(ke, o)
		}, zenoh.SampleKindDelete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := "interop/att/pg2qbl/" + tc.name
			session := openGoSession(t)
			defer session.Close()
			ke, _ := zenoh.NewKeyExpr(key)
			gotAtt := make(chan string, 1)
			qbl, err := session.DeclareQueryable(ke, func(q *zenoh.Query) {
				a := "<none>"
				if att, ok := q.Attachment(); ok {
					a = att.String()
				}
				select {
				case gotAtt <- a:
				default:
					t.Errorf("unexpected extra query (attachment %q)", a)
				}
				if err := tc.reply(q, ke, &zenoh.QueryReplyOptions{
					Attachment: zenoh.NewZBytesFromString("go-reply-att"), HasAttachment: true,
				}); err != nil {
					t.Errorf("reply: %v", err)
				}
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer qbl.Drop()
			time.Sleep(subPropagationDelay)

			get := startPython(t, "python_get.py", "--key", key, "--attachment", "py-query-att")
			defer get.close(t)
			get.waitFor(t, readyMarker, readyTimeout)

			line := get.readLine(t, ioTimeout)
			if line == doneMarker {
				t.Fatal("DONE with no reply from Go queryable")
			}
			rec, _ := decodeRecord(t, line)
			if rec.ReplyKind() != "ok" {
				t.Fatalf("reply kind = %q, want ok", rec.ReplyKind())
			}
			if rec.ReplySampleKind == nil || zenoh.SampleKind(*rec.ReplySampleKind) != tc.want {
				t.Errorf("python saw a different sample kind, want %v", tc.want)
			}
			requirePyAttachment(t, rec.Attachment, "go-reply-att")
			select {
			case a := <-gotAtt:
				if a != "py-query-att" {
					t.Errorf("Query.Attachment = %q, want py-query-att", a)
				}
			case <-time.After(ioTimeout):
				t.Fatal("queryable handler not called")
			}
			// Exactly one reply: the next line must be DONE.
			if line := get.readLine(t, ioTimeout); line != doneMarker {
				t.Errorf("after the reply got %q, want %s", line, doneMarker)
			}
		})
	}
}
