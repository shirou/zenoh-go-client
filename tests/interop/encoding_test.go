//go:build interop

package interop

import (
	"fmt"
	"testing"
	"time"

	"github.com/shirou/zenoh-go-client/tests/internal/zenohtest"
	"github.com/shirou/zenoh-go-client/zenoh"
)

// TestGoEncodingCatalogPySub: every predefined encoding ID surfaces on the
// Python sample as the matching string prefix, and an unrecognised prefix is
// sent as zenoh-rust's custom encoding (id 0xFFFF). zenoh-python 1.2.1,
// pinned in requirements.txt, predates the custom id and shows it as
// unknown(65535); a release that knows it shows the string unchanged.
func TestGoEncodingCatalogPySub(t *testing.T) {
	zenohtest.RequireZenohd(t)

	want := map[zenoh.Encoding]string{
		zenoh.NewEncodingFromString("custom/something-new"): "unknown(65535);custom/something-new",
	}
	for _, enc := range zenoh.AllPredefinedEncodings() {
		want[enc] = enc.String()
	}

	const key = "interop/encoding_catalog"
	sub := startPython(t, "python_sub.py",
		"--key", key, "--count", fmt.Sprint(len(want)))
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

	// The payload names the encoding, so samples can be matched to their
	// emission regardless of arrival order.
	for enc := range want {
		err := pub.Put(zenoh.NewZBytesFromString(enc.String()), &zenoh.PutOptions{
			Encoding: enc, HasEncoding: true,
		})
		if err != nil {
			t.Fatalf("Put(%s): %v", enc, err)
		}
	}

	got := make(map[string]string, len(want))
	for i := range len(want) {
		line := sub.readLine(t, ioTimeout)
		if line == doneMarker {
			t.Fatalf("DONE before %d samples (got %d)", len(want), i)
		}
		rec, payload := decodeRecord(t, line)
		got[string(payload)] = rec.Encoding
	}
	sub.waitFor(t, doneMarker, ioTimeout)

	for enc, w := range want {
		if g := got[enc.String()]; g != w {
			t.Errorf("%s: python saw %q, want %q", enc, g, w)
		}
	}
}
