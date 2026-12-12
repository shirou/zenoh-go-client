package session

import (
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
	"github.com/shirou/zenoh-go-client/internal/keyexpr"
	"github.com/shirou/zenoh-go-client/internal/transport"
	"github.com/shirou/zenoh-go-client/internal/wire"
)

// oamTestBatch builds one batch in which each kind of OAM body is
// followed by a PUSH, the way a rust router or peer puts link-state OAM
// next to other messages on the Control lane.
func oamTestBatch(t *testing.T, key string) []byte {
	t.Helper()
	w := codec.NewWriter(256)
	if err := (&wire.Frame{Reliable: true, SeqNum: 1}).EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	oams := []*wire.OAM{
		{ID: 1, Encoding: codec.ExtEncZBuf, ZBuf: []byte{0x01, 0x02, 0x1f, 0x80, 0x55}},
		{ID: 2, Encoding: codec.ExtEncZ64, Z64: 1 << 40,
			Extensions: []codec.Extension{codec.NewZ64Ext(wire.ExtIDQoS, false, 0)}},
		{ID: 3, Encoding: codec.ExtEncUnit},
	}
	for i, oam := range oams {
		if err := oam.EncodeTo(w); err != nil {
			t.Fatal(err)
		}
		push := &wire.Push{
			KeyExpr: wire.WireExpr{Suffix: key},
			Body:    &wire.PutBody{Payload: []byte{byte('a' + i)}},
		}
		if err := push.EncodeTo(w); err != nil {
			t.Fatal(err)
		}
	}
	return w.Bytes()
}

func registerRecorder(t *testing.T, s *Session, key string) *[]string {
	t.Helper()
	ke, err := keyexpr.New(key)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	s.RegisterSubscriber(1, ke, func(ps PushSample) { got = append(got, string(ps.Payload)) })
	return &got
}

// TestUnicastDispatchOAMKeepsFollowingMessages: an OAM must consume only
// its own bytes, so the PUSHes after it in the same batch are delivered.
func TestUnicastDispatchOAMKeepsFollowingMessages(t *testing.T) {
	const key = "demo/oam"
	s := New()
	got := registerRecorder(t, s, key)
	cfg := ReaderConfig{
		Reassembler:    transport.NewReassembler(1<<20, 0),
		Logger:         slog.Default(),
		LastRecvUnixMs: &atomic.Int64{},
		Dispatch:       s.NetworkDispatcherForPeer(wire.ZenohID{Bytes: []byte{9}}),
	}
	if err := processBatch(cfg, oamTestBatch(t, key)); err != nil {
		t.Fatalf("processBatch: %v", err)
	}
	if len(*got) != 3 || (*got)[0] != "a" || (*got)[1] != "b" || (*got)[2] != "c" {
		t.Errorf("delivered payloads = %q, want [a b c]", *got)
	}
}

// TestMulticastDispatchSkipsOneMessage: on multicast, OAM and the
// unsupported query/interest messages are each decoded and dropped, and
// the PUSH that follows is still delivered.
func TestMulticastDispatchSkipsOneMessage(t *testing.T) {
	const key = "demo/mcast"
	dropped := []interface {
		EncodeTo(*codec.Writer) error
	}{
		&wire.OAM{ID: 1, Encoding: codec.ExtEncZBuf, ZBuf: []byte{1, 2, 3}},
		&wire.Request{RequestID: 6, KeyExpr: wire.WireExpr{Suffix: key}, Body: &wire.QueryBody{Parameters: "a=b"}},
		&wire.Response{RequestID: 6, KeyExpr: wire.WireExpr{Suffix: key},
			Body: &wire.ReplyBody{Inner: &wire.PutBody{Payload: []byte("reply")}}},
		&wire.ResponseFinal{RequestID: 7},
		&wire.Interest{InterestID: 4, Mode: wire.InterestModeFinal},
	}
	for _, msg := range dropped {
		s := New()
		got := registerRecorder(t, s, key)
		w := codec.NewWriter(128)
		if err := msg.EncodeTo(w); err != nil {
			t.Fatal(err)
		}
		if err := (&wire.Push{
			KeyExpr: wire.WireExpr{Suffix: key},
			Body:    &wire.PutBody{Payload: []byte("x")},
		}).EncodeTo(w); err != nil {
			t.Fatal(err)
		}
		dispatch := s.MulticastDispatcher()
		src := &MulticastPeerEntry{ZID: wire.ZenohID{Bytes: []byte{5}}, aliases: newRemoteAliases()}
		r := codec.NewReader(w.Bytes())
		for r.Len() > 0 {
			h, err := r.DecodeHeader()
			if err != nil {
				t.Fatal(err)
			}
			if err := dispatch(src, h, r); err != nil {
				t.Fatalf("%T: dispatch: %v", msg, err)
			}
		}
		if len(*got) != 1 || (*got)[0] != "x" {
			t.Errorf("%T: delivered payloads = %q, want [x]", msg, *got)
		}
	}
}
