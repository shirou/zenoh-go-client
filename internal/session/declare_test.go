package session

import (
	"testing"

	"github.com/shirou/zenoh-go-client/internal/wire"
)

// The order guarantees rest on these flags: D_KEYEXPR is written before
// any later message, U_KEYEXPR after every lane's pending batch.
func TestAliasDeclareItemFlags(t *testing.T) {
	for _, tc := range []struct {
		body     wire.DeclareBody
		flushAll bool
	}{
		{&wire.DeclareKeyExpr{ExprID: 1, Suffix: "k"}, false},
		{&wire.UndeclareKeyExpr{ExprID: 1}, true},
	} {
		item, err := aliasDeclareItem(tc.body)
		if err != nil {
			t.Fatal(err)
		}
		m := item.NetworkMsg
		if !m.Express || m.FlushAll != tc.flushAll || !m.Reliable {
			t.Errorf("%T: express=%v flushAll=%v reliable=%v", tc.body, m.Express, m.FlushAll, m.Reliable)
		}
	}
}
