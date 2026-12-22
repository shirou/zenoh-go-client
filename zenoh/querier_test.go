package zenoh

import (
	"errors"
	"testing"
	"time"
)

// TestQuerierGetOptionsOverrideDefaults: a Get takes the querier's options
// except where its own say otherwise.
func TestQuerierGetOptionsOverrideDefaults(t *testing.T) {
	q := &Querier{opts: QuerierOptions{
		Target: QueryTargetAll, HasTarget: true,
		Consolidation: ConsolidationNone, HasConsolidation: true,
		Timeout: time.Second,
	}}
	for _, tc := range []struct {
		name string
		call *QuerierGetOptions
		want GetOptions
	}{
		{"no options", nil, GetOptions{
			Target: QueryTargetAll, HasTarget: true,
			Consolidation: ConsolidationNone, HasConsolidation: true,
			Timeout: time.Second,
		}},
		{"nothing overridden", &QuerierGetOptions{Parameters: "a=1"}, GetOptions{
			Target: QueryTargetAll, HasTarget: true,
			Consolidation: ConsolidationNone, HasConsolidation: true,
			Timeout: time.Second, Parameters: "a=1",
		}},
		{"all overridden", &QuerierGetOptions{
			Target: QueryTargetAllComplete, HasTarget: true,
			Consolidation: ConsolidationLatest, HasConsolidation: true,
			Timeout: 2 * time.Second, Budget: 3, Buffer: 4,
		}, GetOptions{
			Target: QueryTargetAllComplete, HasTarget: true,
			Consolidation: ConsolidationLatest, HasConsolidation: true,
			Timeout: 2 * time.Second, Budget: 3, Buffer: 4,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := q.mergeGetOptions(tc.call, nil)
			if got.Target != tc.want.Target || got.HasTarget != tc.want.HasTarget ||
				got.Consolidation != tc.want.Consolidation || got.HasConsolidation != tc.want.HasConsolidation ||
				got.Timeout != tc.want.Timeout || got.Budget != tc.want.Budget ||
				got.Buffer != tc.want.Buffer || got.Parameters != tc.want.Parameters {
				t.Errorf("merged options = %+v, want %+v", *got, tc.want)
			}
		})
	}
}

func TestQuerierGetAfterDrop(t *testing.T) {
	_, sess := openMockSession(t)
	ke, _ := NewKeyExpr("demo/querier")
	q, err := sess.DeclareQuerier(ke, nil)
	if err != nil {
		t.Fatal(err)
	}
	q.Drop()
	if _, err := q.Get(nil); !errors.Is(err, ErrAlreadyDropped) {
		t.Errorf("Get after Drop = %v, want ErrAlreadyDropped", err)
	}
}
