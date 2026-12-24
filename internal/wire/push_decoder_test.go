package wire

import (
	"reflect"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

// A PushDecoder must carry nothing over from one message to the next, and
// must not change what a caller took from an earlier message.
func TestPushDecoderReuse(t *testing.T) {
	qos := QoS{Priority: QoSPriorityControl, DontDrop: true}.AppendExt(nil)
	full := &PutBody{
		Timestamp: &Timestamp{NTP64: 7, ZID: ZenohID{Bytes: []byte{1}}},
		Encoding:  &Encoding{ID: 3},
		Payload:   []byte("full"),
	}
	full.SetAttachment([]byte("attached"))
	pushes := []*Push{
		{KeyExpr: WireExpr{Suffix: "a/b"}, Extensions: qos, Body: full},
		{KeyExpr: WireExpr{Suffix: "a/b"}, Body: &PutBody{Payload: []byte("bare")}},
		{KeyExpr: WireExpr{Scope: 4, Mapping: true}, Body: &DelBody{}},
		{KeyExpr: WireExpr{Suffix: "a/c"}, Extensions: append(qos[:1:1],
			codec.NewZ64Ext(5, false, 1), codec.NewZ64Ext(6, false, 2)), Body: &DelBody{}},
		{KeyExpr: WireExpr{Suffix: "a/b"}, Body: &PutBody{
			Timestamp: &Timestamp{NTP64: 9, ZID: ZenohID{Bytes: []byte{2}}},
			Payload:   []byte("last"),
		}},
	}
	var d PushDecoder
	var firstTimestamp *Timestamp
	var firstKey string
	for i, p := range pushes {
		b, err := codec.EncodeToBytes(p)
		if err != nil {
			t.Fatal(err)
		}
		decode := func(f func(*codec.Reader, codec.Header) (*Push, error)) *Push {
			r := codec.NewReader(b)
			h, err := r.DecodeHeader()
			if err != nil {
				t.Fatal(err)
			}
			m, err := f(r, h)
			if err != nil {
				t.Fatalf("message %d: %v", i, err)
			}
			return m
		}
		got, want := decode(d.Decode), decode(DecodePush)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("message %d: got %+v, want %+v", i, got, want)
		}
		if i == 0 {
			firstTimestamp, firstKey = got.Body.(*PutBody).Timestamp, got.KeyExpr.Suffix
		}
	}
	if firstTimestamp.NTP64 != 7 || firstKey != "a/b" {
		t.Errorf("the first message changed: %+v, %q", firstTimestamp, firstKey)
	}
}
