package zenoh

import (
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

func requireAttachmentExt(t *testing.T, exts []codec.Extension, id byte, want string) {
	t.Helper()
	ext := codec.FindExt(exts, id)
	if ext == nil {
		t.Fatalf("no extension id=%#x in %+v", id, exts)
	}
	if ext.Header.Encoding != codec.ExtEncZBuf || ext.Header.Mandatory {
		t.Errorf("attachment header = %+v, want ZBuf with M=0", ext.Header)
	}
	if string(ext.ZBuf) != want {
		t.Errorf("attachment = %q, want %q", ext.ZBuf, want)
	}
}

func TestPutAndDeleteSendAttachment(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/att")

	if err := sess.Put(ke, NewZBytesFromString("v"), &PutOptions{
		Attachment: NewZBytesFromString("put-att"), HasAttachment: true,
	}); err != nil {
		t.Fatal(err)
	}
	p := receive(t, router.pushes, "PUSH")
	if p.isDel {
		t.Fatal("got DEL, want PUT")
	}
	requireAttachmentExt(t, p.exts, wire.PutExtIDAttachment, "put-att")

	if err := sess.Delete(ke, &PutOptions{
		Attachment: NewZBytesFromString("del-att"), HasAttachment: true,
	}); err != nil {
		t.Fatal(err)
	}
	p = receive(t, router.pushes, "PUSH")
	if !p.isDel {
		t.Fatal("got PUT, want DEL")
	}
	requireAttachmentExt(t, p.exts, wire.DelExtIDAttachment, "del-att")

	if err := sess.Put(ke, NewZBytesFromString("v"), nil); err != nil {
		t.Fatal(err)
	}
	if p = receive(t, router.pushes, "PUSH"); len(p.exts) != 0 {
		t.Errorf("PUT without attachment carried extensions %+v", p.exts)
	}

	// HasAttachment with an empty value still sends the extension, so the
	// receiver can tell "empty" from "none".
	if err := sess.Put(ke, NewZBytesFromString("v"), &PutOptions{HasAttachment: true}); err != nil {
		t.Fatal(err)
	}
	requireAttachmentExt(t, receive(t, router.pushes, "PUSH").exts, wire.PutExtIDAttachment, "")
}

func TestPublisherPerCallAttachmentOverridesDefault(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/att/pub")
	pub, err := sess.DeclarePublisher(ke, &PublisherOptions{
		Attachment: NewZBytesFromString("default"), HasAttachment: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Drop()

	if err := pub.Put(NewZBytesFromString("v"), nil); err != nil {
		t.Fatal(err)
	}
	requireAttachmentExt(t, receive(t, router.pushes, "PUSH").exts, wire.PutExtIDAttachment, "default")

	if err := pub.Put(NewZBytesFromString("v"), &PublisherOptions{
		Attachment: NewZBytesFromString("per-call"), HasAttachment: true,
	}); err != nil {
		t.Fatal(err)
	}
	requireAttachmentExt(t, receive(t, router.pushes, "PUSH").exts, wire.PutExtIDAttachment, "per-call")
}

func TestSubscriberReceivesAttachment(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/**")
	fifo := NewFifoChannel[Sample](4)
	sub, err := sess.DeclareSubscriber(ke, fifo)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()
	receive(t, router.declared, "D_SUBSCRIBER")

	router.inject(t, &wire.Push{
		KeyExpr: wire.WireExpr{Suffix: "demo/a"},
		Body: &wire.PutBody{
			Payload:    []byte("x"),
			Extensions: []codec.Extension{wire.AttachmentExt(wire.PutExtIDAttachment, []byte("remote-att"))},
		},
	})
	router.injectPush(t, "demo/b", "y")
	router.inject(t, &wire.Push{
		KeyExpr: wire.WireExpr{Suffix: "demo/c"},
		Body: &wire.DelBody{
			Extensions: []codec.Extension{wire.AttachmentExt(wire.DelExtIDAttachment, []byte("del-att"))},
		},
	})

	ch := sub.Handler().(<-chan Sample)
	var got []Sample
	for len(got) < 3 {
		got = append(got, receive(t, ch, "sample"))
	}
	if s := got[0]; s.KeyExpr().String() != "demo/a" || s.Payload().String() != "x" || s.Kind() != SampleKindPut {
		t.Errorf("first sample = %v %q %v, want demo/a, x, Put", s.KeyExpr(), s.Payload(), s.Kind())
	}
	if att, ok := got[0].Attachment(); !ok || att.String() != "remote-att" {
		t.Errorf("first sample attachment = %q, %v; want remote-att, true", att.String(), ok)
	}
	if _, ok := got[1].Attachment(); ok {
		t.Error("second sample reports an attachment it did not carry")
	}
	if got[2].Kind() != SampleKindDelete {
		t.Errorf("third sample kind = %v, want Delete", got[2].Kind())
	}
	if att, ok := got[2].Attachment(); !ok || att.String() != "del-att" {
		t.Errorf("delete sample attachment = %q, %v; want del-att, true", att.String(), ok)
	}
}

func TestLocalSelfDeliveryCarriesAttachment(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/self/**")
	fifo := NewFifoChannel[Sample](4)
	sub, err := sess.DeclareSubscriber(ke, fifo)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Drop()
	receive(t, router.declared, "D_SUBSCRIBER")

	putKE, _ := NewKeyExpr("demo/self/x")
	if err := sess.Put(putKE, NewZBytesFromString("v"), &PutOptions{
		Attachment: NewZBytesFromString("local-att"), HasAttachment: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Delete(putKE, &PutOptions{
		Attachment: NewZBytesFromString("local-del-att"), HasAttachment: true,
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		att, payload string
		kind         SampleKind
	}{{"local-att", "v", SampleKindPut}, {"local-del-att", "", SampleKindDelete}} {
		s := receive(t, sub.Handler().(<-chan Sample), "sample")
		if att, ok := s.Attachment(); !ok || att.String() != want.att {
			t.Errorf("attachment = %q, %v; want %s, true", att.String(), ok, want.att)
		}
		if s.KeyExpr().String() != "demo/self/x" || s.Payload().String() != want.payload || s.Kind() != want.kind {
			t.Errorf("sample = %v %q %v, want demo/self/x, %q, %v", s.KeyExpr(), s.Payload(), s.Kind(), want.payload, want.kind)
		}
	}
}

func TestGetSendsAttachmentAndReadsReplyAttachment(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/get")
	replies, err := sess.Get(ke, &GetOptions{
		Attachment: NewZBytesFromString("query-att"), HasAttachment: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := receive(t, router.requests, "REQUEST")
	requireAttachmentExt(t, req.bodyExts, wire.QueryExtIDAttachment, "query-att")

	router.inject(t, &wire.Response{
		RequestID: req.requestID,
		KeyExpr:   wire.WireExpr{Suffix: "demo/get"},
		Body: &wire.ReplyBody{Inner: &wire.PutBody{
			Payload:    []byte("r"),
			Extensions: []codec.Extension{wire.AttachmentExt(wire.PutExtIDAttachment, []byte("reply-att"))},
		}},
	})
	router.injectResponseFinal(t, req.requestID)

	var n int
	for r := range replies {
		n++
		s, ok := r.Sample()
		if !ok {
			t.Fatal("error reply")
		}
		if att, ok := s.Attachment(); !ok || att.String() != "reply-att" {
			t.Errorf("reply attachment = %q, %v; want reply-att, true", att.String(), ok)
		}
	}
	if n != 1 {
		t.Errorf("got %d replies, want 1", n)
	}
}

func TestGetReadsDeleteReplyAttachment(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/get/del")
	replies, err := sess.Get(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := receive(t, router.requests, "REQUEST")
	router.inject(t, &wire.Response{
		RequestID: req.requestID,
		KeyExpr:   wire.WireExpr{Suffix: "demo/get/del"},
		Body: &wire.ReplyBody{Inner: &wire.DelBody{
			Extensions: []codec.Extension{wire.AttachmentExt(wire.DelExtIDAttachment, []byte("del-reply-att"))},
		}},
	})
	router.injectResponseFinal(t, req.requestID)

	var n int
	for r := range replies {
		n++
		s, ok := r.Sample()
		if !ok || s.Kind() != SampleKindDelete {
			t.Fatalf("reply = %+v, want a Delete sample", r)
		}
		if att, ok := s.Attachment(); !ok || att.String() != "del-reply-att" {
			t.Errorf("reply attachment = %q, %v; want del-reply-att, true", att.String(), ok)
		}
	}
	if n != 1 {
		t.Errorf("got %d replies, want 1", n)
	}
}

func TestQuerierGetSendsPerCallAttachment(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/querier")
	q, err := sess.DeclareQuerier(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Drop()

	replies, err := q.Get(&QuerierGetOptions{
		Attachment: NewZBytesFromString("querier-att"), HasAttachment: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := receive(t, router.requests, "REQUEST")
	requireAttachmentExt(t, req.bodyExts, wire.QueryExtIDAttachment, "querier-att")
	router.injectResponseFinal(t, req.requestID)
	for range replies {
	}
}

func TestQueryableReadsAttachmentAndRepliesWithOne(t *testing.T) {
	router, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/**")
	gotAtt := make(chan string, 1)
	qbl, err := sess.DeclareQueryable(ke, func(q *Query) {
		att, ok := q.Attachment()
		if !ok {
			gotAtt <- "<none>"
		} else {
			gotAtt <- att.String()
		}
		_ = q.Reply(q.KeyExpr(), NewZBytesFromString("pong"), &QueryReplyOptions{
			Attachment: NewZBytesFromString("reply-att"), HasAttachment: true,
		})
		_ = q.ReplyDel(q.KeyExpr(), &QueryReplyOptions{
			Attachment: NewZBytesFromString("reply-del-att"), HasAttachment: true,
		})
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer qbl.Drop()
	receive(t, router.declaredQ, "D_QUERYABLE")

	router.inject(t, &wire.Request{
		RequestID: 7,
		KeyExpr:   wire.WireExpr{Suffix: "demo/ping"},
		Body: &wire.QueryBody{Extensions: []codec.Extension{
			wire.AttachmentExt(wire.QueryExtIDAttachment, []byte("query-att")),
		}},
	})
	a := receive(t, gotAtt, "query")
	if a != "query-att" {
		t.Errorf("Query.Attachment = %q, want query-att", a)
	}
	for _, want := range []struct {
		id  byte
		att string
	}{{wire.PutExtIDAttachment, "reply-att"}, {wire.DelExtIDAttachment, "reply-del-att"}} {
		res := receive(t, router.responses, "RESPONSE")
		requireAttachmentExt(t, res.replyExts, want.id, want.att)
	}

	router.injectRequest(t, 8, "demo/ping", "")
	a = receive(t, gotAtt, "query")
	if a != "<none>" {
		t.Errorf("Query.Attachment = %q, want none", a)
	}
}
