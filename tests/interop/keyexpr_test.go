//go:build interop

package interop

import (
	"testing"

	"github.com/shirou/zenoh-go-client/zenoh"
)

// TestDeclaredKeyExprPySub: zenohd resolves the alias of a declared key.
func TestDeclaredKeyExprPySub(t *testing.T) {
	const key = "interop/declared/key"
	session := openGoSession(t)
	defer session.Close()
	sub := startPython(t, "python_sub.py", "--key", key, "--count", "2")
	defer sub.close(t)
	sub.waitFor(t, readyMarker, readyTimeout)

	ke, err := zenoh.NewKeyExpr(key)
	if err != nil {
		t.Fatal(err)
	}
	awaitSubscriber(t, session, ke)
	declared, err := session.DeclareKeyExpr(ke)
	if err != nil {
		t.Fatal(err)
	}
	put := func(payload string) {
		t.Helper()
		if err := session.Put(declared, zenoh.NewZBytesFromString(payload), nil); err != nil {
			t.Fatal(err)
		}
		if _, got := decodeRecord(t, sub.readLine(t, ioTimeout)); string(got) != payload {
			t.Errorf("payload = %q, want %q", got, payload)
		}
	}
	put("declared")
	if err := session.UndeclareKeyExpr(declared); err != nil {
		t.Fatal(err)
	}
	put("undeclared")
}
