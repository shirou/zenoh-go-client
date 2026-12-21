package session

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"go.ymotongpoo.com/pbt"
)

// The property in this file runs random sequences of acquire, release,
// free, liveness, key lookup and replay on the local alias table and
// checks each result against a model that only tracks, for each alias,
// its key, how many holders it has and whether it was freed. The model
// never predicts an id: it names aliases by the Var of the acquire that
// created them, and checks ids only against each other.

// aliasModel is what the model knows about one alias. v is the Var of
// the acquire that created it.
type aliasModel struct {
	v     pbt.Var
	key   string
	refs  int
	freed bool
}

type acquireResult struct {
	a       *LocalAlias
	created bool
}

type keyResult struct {
	key string
	ok  bool
}

var aliasKeys = []string{"a", "b", "c/d", "e/**"}

// TestLocalAliasesFollowModel checks the local alias table against the
// model:
//   - acquiring a held key returns its alias; any other key gets a new
//     alias whose id is not 0 and not the id of an alias that is held or
//     released and not yet freed;
//   - release reports the last holder, and a released alias is no longer
//     live or replayed to new links;
//   - an id resolves to the key of the latest alias that got it, held,
//     released or freed, so a freed id keeps resolving until reused.
//
// The last id handed out starts either at 0 or near 0xFFFF, so that ids
// wrap and must skip 0. The comeRound command moves the id counter to
// just before an existing alias's id, as if it had gone round the whole
// id space, so the next new alias must skip that id if it is in use and
// may reuse it if it was freed.
func TestLocalAliasesFollowModel(t *testing.T) {
	pbt.Check(t, func(t *pbt.T) {
		var (
			aliases []*aliasModel // in creation order
			byVar   map[pbt.Var]*aliasModel
			held    map[string]*aliasModel
			s       *Session
			start   uint16
			// Seen while the program runs, for the coverage checks.
			wrapped, freedLookup, reused bool
		)
		aliasOf := func(env pbt.Env, m *aliasModel) *LocalAlias {
			return pbt.Resolve[acquireResult](env, m.v).a
		}

		acquire := pbt.Map(pbt.SampledFrom(aliasKeys), func(key string) pbt.Command {
			return pbt.Command{Name: "acquire", Args: []any{key},
				Run: func(pbt.Env) any {
					a, created := s.AcquireLocalAlias(key)
					wrapped = wrapped || (created && a != nil && a.ID < start)
					return acquireResult{a, created}
				},
				Next: func(v pbt.Var) {
					if m := held[key]; m != nil {
						m.refs++
						return
					}
					m := &aliasModel{v: v, key: key, refs: 1}
					aliases = append(aliases, m)
					byVar[v] = m
					held[key] = m
				},
				Post: func(env pbt.Env, res any) error {
					got := res.(acquireResult)
					if m := held[key]; m != nil {
						if want := aliasOf(env, m); got.a != want || got.created {
							return fmt.Errorf("got %+v created=%v, want the held alias %+v", got.a, got.created, want)
						}
						return nil
					}
					if got.a == nil || !got.created || got.a.Key != key || got.a.ID == 0 {
						return fmt.Errorf("got %+v created=%v, want a new alias for %q with a non-zero id", got.a, got.created, key)
					}
					for _, m := range aliases {
						if aliasOf(env, m).ID != got.a.ID {
							continue
						}
						if !m.freed {
							return fmt.Errorf("new alias for %q got id %d, still used by %v (%q)", key, got.a.ID, m.v, m.key)
						}
						reused = true
					}
					return nil
				}}
		})
		// onAlias picks an alias by the Var of the acquire that created it.
		// Commands look the alias up in the model when they run: pbt
		// rebuilds the model from init before executing, so a pointer
		// taken while generating would be stale.
		onAlias := func(f func(v pbt.Var, model func() *aliasModel) pbt.Command) pbt.CommandGen {
			vars := make([]pbt.Var, len(aliases))
			for i, m := range aliases {
				vars[i] = m.v
			}
			return pbt.Map(pbt.SampledFrom(vars), func(v pbt.Var) pbt.Command {
				return f(v, func() *aliasModel { return byVar[v] })
			})
		}
		release := func() pbt.CommandGen {
			return onAlias(func(v pbt.Var, model func() *aliasModel) pbt.Command {
				return pbt.Command{Name: "release", Args: []any{v},
					Run: func(env pbt.Env) any { return s.ReleaseLocalAlias(aliasOf(env, model())) },
					Next: func(pbt.Var) {
						am := model()
						if am.refs > 0 {
							am.refs--
							if am.refs == 0 {
								delete(held, am.key)
							}
						}
					},
					Post: func(_ pbt.Env, res any) error {
						refs := model().refs
						if want := refs == 1; res != want {
							return fmt.Errorf("last = %v, want %v with %d holders", res, want, refs)
						}
						return nil
					}}
			})
		}
		free := func() pbt.CommandGen {
			return onAlias(func(v pbt.Var, model func() *aliasModel) pbt.Command {
				return pbt.Command{Name: "free", Args: []any{v},
					Run: func(env pbt.Env) any { s.FreeLocalAlias(aliasOf(env, model())); return nil },
					Next: func(pbt.Var) {
						if am := model(); am.refs == 0 {
							am.freed = true
						}
					}}
			})
		}
		live := func() pbt.CommandGen {
			return onAlias(func(v pbt.Var, model func() *aliasModel) pbt.Command {
				return pbt.Command{Name: "live", Args: []any{v},
					Run: func(env pbt.Env) any { return s.LocalAliasLive(aliasOf(env, model())) },
					Post: func(_ pbt.Env, res any) error {
						if want := model().refs > 0; res != want {
							return fmt.Errorf("live = %v, want %v", res, want)
						}
						return nil
					}}
			})
		}
		keyOf := func() pbt.CommandGen {
			return onAlias(func(v pbt.Var, model func() *aliasModel) pbt.Command {
				return pbt.Command{Name: "keyOf", Args: []any{v},
					Run: func(env pbt.Env) any {
						key, ok := s.localAliasKey(aliasOf(env, model()).ID)
						return keyResult{key, ok}
					},
					Post: func(env pbt.Env, res any) error {
						id := aliasOf(env, model()).ID
						want := keyResult{}
						for _, n := range slices.Backward(aliases) {
							if aliasOf(env, n).ID == id {
								// A freed latest holder means the table
								// answers from its past entries.
								freedLookup = freedLookup || n.freed
								want = keyResult{n.key, true}
								break
							}
						}
						if res != want {
							return fmt.Errorf("key of id %d = %+v, want %+v", id, res, want)
						}
						return nil
					}}
			})
		}
		comeRound := func() pbt.CommandGen {
			return onAlias(func(v pbt.Var, model func() *aliasModel) pbt.Command {
				return pbt.Command{Name: "comeRound", Args: []any{v},
					Run: func(env pbt.Env) any {
						s.regLocalAliases().last = aliasOf(env, model()).ID - 1
						return nil
					}}
			})
		}
		replayed := pbt.Just(pbt.Command{Name: "replayed",
			// The replay hands out the aliases themselves, not copies: the
			// declare path checks them with LocalAliasLive, which compares
			// pointers.
			Run: func(pbt.Env) any {
				got := map[*LocalAlias]int{}
				s.forEachLocalAlias(func(a *LocalAlias) { got[a]++ })
				return got
			},
			Post: func(env pbt.Env, res any) error {
				want := map[*LocalAlias]int{}
				for _, m := range held {
					want[aliasOf(env, m)]++
				}
				if got := res.(map[*LocalAlias]int); !maps.Equal(got, want) {
					return fmt.Errorf("replayed %s, want the held aliases %s", aliasIDs(got), aliasIDs(want))
				}
				return nil
			}})

		commands := func() pbt.CommandGen {
			if len(aliases) == 0 {
				return acquire
			}
			return pbt.Frequency(
				pbt.W(4, acquire), pbt.W(3, release()), pbt.W(2, free()),
				pbt.W(1, live()), pbt.W(2, keyOf()), pbt.W(1, replayed),
				pbt.W(1, comeRound()),
			)
		}
		prog := pbt.Commands(func() {
			aliases = nil
			byVar = map[pbt.Var]*aliasModel{}
			held = map[string]*aliasModel{}
		}, commands).Draw(t, "cmds")

		start = pbt.SampledFrom([]uint16{0, 0xFFFD}).Draw(t, "last id")
		s = New()
		s.regLocalAliases().last = start
		prog.RunSequential(t)
		t.Cover(wrapped, 10, "ids wrap past 0xFFFF")
		t.Cover(freedLookup, 10, "lookups with a freed alias")
		t.Cover(reused, 5, "a freed id is reused")
	}, pbt.CheckCoverage())
}

// aliasIDs lists the ids of a replay, with a * on any alias seen more
// than once, for failure messages.
func aliasIDs(as map[*LocalAlias]int) string {
	var ids []string
	for a, n := range as {
		ids = append(ids, fmt.Sprintf("%d%s", a.ID, strings.Repeat("*", n-1)))
	}
	slices.Sort(ids)
	return "[" + strings.Join(ids, " ") + "]"
}
