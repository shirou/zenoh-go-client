package session

import (
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// encodeToBuffer encodes msg and decodes the header back from a buffer the caller can
// later overwrite (standing in for the reader's reused batch buffer).
func encodeToBuffer(t *testing.T, msg codec.Encoder) (buf []byte, r *codec.Reader, h codec.Header) {
	t.Helper()
	w := codec.NewWriter(64)
	if err := msg.EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	buf = append([]byte(nil), w.Bytes()...)
	r = codec.NewReader(buf)
	h, err := r.DecodeHeader()
	if err != nil {
		t.Fatal(err)
	}
	return buf, r, h
}

func scribble(buf []byte) {
	for i := range buf {
		buf[i] = 0xFF
	}
}

// Queries reach the queryable on another goroutine after the reader has
// reused its buffer, so the attachment must be an owned copy.
func TestOnRequestCopiesAttachment(t *testing.T) {
	s := New()
	got := make(chan QueryReceived, 1)
	s.RegisterQueryable(1, mustKE(t, "demo/**"), func(q QueryReceived) { got <- q }, false)

	buf, r, h := encodeToBuffer(t, &wire.Request{
		RequestID: 3,
		KeyExpr:   wire.WireExpr{Suffix: "demo/q"},
		Body: &wire.QueryBody{Extensions: []codec.Extension{
			wire.AttachmentExt(wire.QueryExtIDAttachment, []byte("query-att")),
		}},
	})
	req, err := wire.DecodeRequest(r, h)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.onRequest(req); err != nil {
		t.Fatal(err)
	}
	scribble(buf)

	q := <-got
	if !q.HasAttachment || string(q.Attachment) != "query-att" {
		t.Errorf("attachment = %q (has=%v), want query-att", q.Attachment, q.HasAttachment)
	}
}

// Replies cross to the Get translator goroutine, so the reply sample's
// extensions (holding the attachment) must be owned copies.
func TestOnResponseCopiesAttachment(t *testing.T) {
	for _, tc := range []struct {
		name  string
		inner wire.PushBody
		id    byte
		body  func(InboundReply) []codec.Extension
	}{
		{"put", &wire.PutBody{Payload: []byte("p"), Extensions: []codec.Extension{
			wire.AttachmentExt(wire.PutExtIDAttachment, []byte("reply-att"))}},
			wire.PutExtIDAttachment, func(r InboundReply) []codec.Extension { return r.Put.Extensions }},
		{"del", &wire.DelBody{Extensions: []codec.Extension{
			wire.AttachmentExt(wire.DelExtIDAttachment, []byte("reply-att"))}},
			wire.DelExtIDAttachment, func(r InboundReply) []codec.Extension { return r.Del.Extensions }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New()
			replies := s.RegisterGet(5, 1)

			buf, r, h := encodeToBuffer(t, &wire.Response{
				RequestID: 5,
				KeyExpr:   wire.WireExpr{Suffix: "demo/r"},
				Body:      &wire.ReplyBody{Inner: tc.inner},
			})
			res, err := wire.DecodeResponse(r, h)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.onResponse(res); err != nil {
				t.Fatal(err)
			}
			scribble(buf)

			att, ok := wire.FindAttachment(tc.body(<-replies), tc.id)
			if !ok || string(att) != "reply-att" {
				t.Errorf("attachment = %q (ok=%v), want reply-att", att, ok)
			}
		})
	}
}

// An extension sharing the attachment's ID but not ZBuf-encoded is an
// unknown extension; it must not hide the attachment that follows it.
func TestFindAttachmentSkipsSameIDOtherEncoding(t *testing.T) {
	exts := []codec.Extension{
		{Header: codec.ExtHeader{ID: wire.QueryExtIDAttachment, Encoding: codec.ExtEncUnit}},
		wire.AttachmentExt(wire.QueryExtIDAttachment, []byte("att")),
	}
	if att, ok := wire.FindAttachment(exts, wire.QueryExtIDAttachment); !ok || string(att) != "att" {
		t.Errorf("FindAttachment = %q, %v; want att, true", att, ok)
	}
}
