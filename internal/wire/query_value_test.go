package wire

import (
	"bytes"
	"testing"

	"github.com/shirou/zenoh-go-client/internal/codec"
)

// The bytes follow zenoh-codec's QUERY encoding: the value extension holds
// the encoding and then the raw payload, without a length of its own.
func TestQueryValueWireFormat(t *testing.T) {
	q := &QueryBody{}
	if err := q.SetValue(Encoding{ID: 1}, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	q.SetAttachment([]byte("a"))
	w := codec.NewWriter(32)
	if err := q.EncodeTo(w); err != nil {
		t.Fatal(err)
	}
	want := []byte{
		0x83,                 // QUERY, Z
		0xC3, 3, 2, 'h', 'i', // ext 0x03 ZBuf, more; encoding id 1
		0x45, 1, 'a', // ext 0x05 ZBuf
	}
	if !bytes.Equal(w.Bytes(), want) {
		t.Fatalf("encoded % x, want % x", w.Bytes(), want)
	}

	got, err := decodeQueryBody(codec.NewReader(want))
	if err != nil {
		t.Fatal(err)
	}
	enc, payload, ok := got.Value()
	if !ok || enc.ID != 1 || string(payload) != "hi" {
		t.Errorf("Value = %+v, %q, %v", enc, payload, ok)
	}
	if _, _, ok := (&QueryBody{}).Value(); ok {
		t.Error("a query without the extension reports a value")
	}
}

func TestSourceInfoWireFormat(t *testing.T) {
	si := SourceInfo{ZID: ZenohID{Bytes: []byte{0xAA, 0xBB}}, EID: 5, SN: 300}
	ext, err := si.Ext()
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{0x10, 0xAA, 0xBB, 5, 0xAC, 0x02}
	if ext.Header.ID != 1 || ext.Header.Mandatory || !bytes.Equal(ext.ZBuf, want) {
		t.Fatalf("ext = %+v, want id 1 with body % x", ext, want)
	}
	got := FindSourceInfo([]codec.Extension{ext})
	if got == nil || !got.ZID.Equal(si.ZID) || got.EID != si.EID || got.SN != si.SN {
		t.Errorf("FindSourceInfo = %+v, want %+v", got, si)
	}
	for n := range len(want) {
		short := ext
		short.ZBuf = want[:n]
		if got := FindSourceInfo([]codec.Extension{short}); got != nil {
			t.Errorf("a %d-byte body decoded as %+v", n, got)
		}
	}
	if _, err := (SourceInfo{}).Ext(); err == nil {
		t.Error("a SourceInfo without a ZenohID was encoded")
	}
}
