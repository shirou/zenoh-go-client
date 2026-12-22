//go:build interop

package interop

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// TestGoPayloadVariants: UTF-8 / binary / JSON / empty payload round-trip;
// an empty Put is distinguishable from a Delete.
func TestGoPayloadVariants(t *testing.T) {
	zenohtest.RequireZenohd(t)

	type emission struct {
		name     string
		doDelete bool
		encoding *zenoh.Encoding // nil -> don't set
		payload  []byte
	}
	utf8Enc := zenoh.EncodingTextPlain.WithSchema("utf-8")
	jsonEnc := zenoh.EncodingApplicationJson
	binEnc := zenoh.EncodingApplicationOctetStream
	emissions := []emission{
		{name: "utf8", encoding: &utf8Enc, payload: []byte("日本語 + ascii")},
		{name: "binary", encoding: &binEnc, payload: []byte{0x00, 0x01, 0xff, 0xfe, 0x80}},
		{name: "json", encoding: &jsonEnc, payload: []byte(`{"x":1,"y":"z"}`)},
		{name: "empty_put", payload: []byte{}},
		{name: "empty_delete", doDelete: true},
	}

	const key = "interop/payload_variants"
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

	for _, e := range emissions {
		if e.doDelete {
			if err := pub.Delete(nil); err != nil {
				t.Fatalf("Delete(%s): %v", e.name, err)
			}
			continue
		}
		var opts *zenoh.PutOptions
		if e.encoding != nil {
			opts = &zenoh.PutOptions{Encoding: *e.encoding, HasEncoding: true}
		}
		if err := pub.Put(zenoh.NewZBytes(e.payload), opts); err != nil {
			t.Fatalf("Put(%s): %v", e.name, err)
		}
	}

	for i, e := range emissions {
		line := sub.readLine(t, ioTimeout)
		if line == doneMarker {
			t.Fatalf("DONE before emission %d (%s)", i, e.name)
		}
		rec, payload := decodeRecord(t, line)

		if e.doDelete {
			if rec.SampleKind() != zenoh.SampleKindDelete {
				t.Errorf("%s: kind=%v, want Delete", e.name, rec.SampleKind())
			}
			continue
		}
		if rec.SampleKind() != zenoh.SampleKindPut {
			t.Errorf("%s: kind=%v, want Put", e.name, rec.SampleKind())
		}
		if !bytes.Equal(payload, e.payload) {
			t.Errorf("%s: payload=%x, want %x", e.name, payload, e.payload)
		}
		if e.encoding != nil {
			if want := e.encoding.String(); rec.Encoding != want {
				t.Errorf("%s: encoding=%q, want %q", e.name, rec.Encoding, want)
			}
		}
	}
	sub.waitFor(t, doneMarker, ioTimeout)
}
