package keyexpr

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.ymotongpoo.com/pbt"
)

// The properties in this file check KeyExpr against the definition in
// doc.go: a key expression denotes the set of keys it matches, where `*`
// matches exactly one non-empty chunk and `**` matches zero or more
// chunks, and neither matches a chunk that starts with `@`. The reference
// model below follows that definition and nothing else, so it shares no
// code with intersect.go or include.go.
//
// The model counts the empty key (zero chunks) as a key. Includes, like
// the zenoh-rust includer it ports, lets `**` match zero chunks even when
// it is the whole expression, so `*/**` does not include `**`. Without
// the empty key the two would denote the same set, and Equal's claim that
// set equality is string equality would not hold.

// refAlphabet is every literal chunk the generators use, plus one chunk
// ("c") that no generated expression contains. Any concrete key can be
// rewritten over this alphabet without changing which generated
// expressions match it: a literal chunk outside {a, b} only matches `*`
// or `**`, and so does "c".
var refAlphabet = []string{"a", "b", "c"}

// refMatches reports whether the concrete key (a list of literal chunks)
// belongs to the set the pattern denotes.
func refMatches(pattern, key []string) bool {
	if len(pattern) == 0 {
		return len(key) == 0
	}
	switch pattern[0] {
	case doubleWild:
		for i := 0; i <= len(key); i++ {
			if refMatches(pattern[1:], key[i:]) {
				return true
			}
			if i < len(key) && key[i][0] == '@' {
				break
			}
		}
		return false
	case singleWild:
		return len(key) > 0 && key[0][0] != '@' && refMatches(pattern[1:], key[1:])
	default:
		return len(key) > 0 && key[0] == pattern[0] && refMatches(pattern[1:], key[1:])
	}
}

// nonDoubleWild counts the chunks of a pattern that consume exactly one
// key chunk.
func nonDoubleWild(pattern []string) int {
	n := 0
	for _, c := range pattern {
		if c != doubleWild {
			n++
		}
	}
	return n
}

// forEachKey calls f with every key of 0..maxLen chunks over
// refAlphabet, stopping early when f returns false.
func forEachKey(maxLen int, f func(key []string) bool) {
	key := make([]string, 0, maxLen)
	var walk func() bool
	walk = func() bool {
		if !f(key) {
			return false
		}
		if len(key) == maxLen {
			return true
		}
		for _, c := range refAlphabet {
			key = append(key, c)
			if !walk() {
				return false
			}
			key = key[:len(key)-1]
		}
		return true
	}
	walk()
}

// refIntersects returns a key both patterns match, if any. A shortest
// common key needs at most one chunk per non-`**` chunk of the two
// patterns: a key chunk that both sides match with `**` can be dropped.
func refIntersects(a, b []string) (witness []string, ok bool) {
	bound := nonDoubleWild(a) + nonDoubleWild(b)
	forEachKey(bound, func(key []string) bool {
		if refMatches(a, key) && refMatches(b, key) {
			witness, ok = append([]string(nil), key...), true
			return false
		}
		return true
	})
	return witness, ok
}

// refIncludes returns a key b matches and a does not, if any.
func refIncludes(a, b []string) (counterexample []string, includes bool) {
	bound := nonDoubleWild(a) + nonDoubleWild(b) + 1
	includes = true
	forEachKey(bound, func(key []string) bool {
		if refMatches(b, key) && !refMatches(a, key) {
			counterexample, includes = append([]string(nil), key...), false
			return false
		}
		return true
	})
	return counterexample, includes
}

func chunks(k KeyExpr) []string { return strings.Split(k.String(), delimiter) }

// genChunk draws one chunk of a key expression. Literals come from a
// two-letter alphabet so that independently drawn expressions share
// literals often enough to intersect.
var genChunk = pbt.Frequency(
	pbt.W(3, pbt.SampledFrom([]string{"a", "b"})),
	pbt.W(1, pbt.Just(singleWild)),
	pbt.W(1, pbt.Just(doubleWild)),
)

// genRawKeyExpr draws text Autocanonize accepts but New may not: empty
// chunks, boundary slashes and `**` runs in any order.
var genRawKeyExpr = pbt.Map(
	pbt.SliceOfN(pbt.Frequency(pbt.W(6, genChunk), pbt.W(1, pbt.Just(""))), 1, 6),
	func(cs []string) string { return strings.Join(cs, delimiter) },
)

// genKeyExpr draws a canonical key expression of one to four chunks.
// Four keeps the exhaustive reference model cheap: refIncludes walks
// keys of up to nine chunks over a three-letter alphabet.
var genKeyExpr = pbt.Map(
	pbt.SliceOfN(genChunk, 1, 4),
	func(cs []string) KeyExpr {
		k, err := Autocanonize(strings.Join(cs, delimiter))
		if err != nil {
			panic(err) // non-empty chunks without forbidden characters
		}
		return k
	},
)

// TestAutocanonizeProperties checks that Autocanonize accepts every
// string made of valid chunks, returns text New accepts, is idempotent,
// and keeps the set of matching keys.
func TestAutocanonizeProperties(t *testing.T) {
	pbt.Check(t, autocanonizeProperty(Autocanonize), pbt.CheckCoverage())
}

// autocanonizeProperty takes the canonicaliser as a parameter so the
// mutant test can pass a wrong one.
func autocanonizeProperty(canonize func(string) (KeyExpr, error)) pbt.Property {
	return func(t *pbt.T) {
		raw := genRawKeyExpr.Draw(t, "raw")
		var nonEmpty []string
		for c := range strings.SplitSeq(raw, delimiter) {
			if c != "" {
				nonEmpty = append(nonEmpty, c)
			}
		}
		t.Assume(len(nonEmpty) > 0)
		rewrites := false
		for i := 1; i < len(nonEmpty); i++ {
			if nonEmpty[i-1] == doubleWild && (nonEmpty[i] == doubleWild || nonEmpty[i] == singleWild) {
				rewrites = true
			}
		}
		t.Cover(rewrites, 10, "a `**/**` or `**/*` to rewrite")
		checkAutocanonize(t, canonize, raw, nonEmpty)
	}
}

func checkAutocanonize(t pbt.TB, canonize func(string) (KeyExpr, error), raw string, rawChunks []string) {
	t.Helper()
	k, err := canonize(raw)
	if err != nil {
		t.Errorf("Autocanonize(%q): %v", raw, err)
		return
	}
	if _, err := New(k.String()); err != nil {
		t.Errorf("Autocanonize(%q) = %q, which New rejects: %v", raw, k, err)
		return
	}
	again, err := canonize(k.String())
	if err != nil || again != k {
		t.Errorf("Autocanonize(%q) = %q, %v; want %q (idempotent)", k, again, err, k)
		return
	}
	canon := chunks(k)
	bound := nonDoubleWild(rawChunks) + 1
	forEachKey(bound, func(key []string) bool {
		if refMatches(rawChunks, key) != refMatches(canon, key) {
			t.Errorf("Autocanonize(%q) = %q changes whether key %q matches",
				raw, k, strings.Join(key, delimiter))
			return false
		}
		return true
	})
}

// setRelations is the pair of methods under test. The mutant test swaps
// in deliberately wrong versions to show the oracle can fail.
type setRelations struct {
	intersects func(a, b KeyExpr) bool
	includes   func(a, b KeyExpr) bool
}

var realRelations = setRelations{
	intersects: KeyExpr.Intersects,
	includes:   KeyExpr.Includes,
}

func setRelationsProperty(rel setRelations) pbt.Property {
	return func(t *pbt.T) {
		a := genKeyExpr.Draw(t, "a")
		b := genKeyExpr.Draw(t, "b")
		_, intersects := refIntersects(chunks(a), chunks(b))
		_, includes := refIncludes(chunks(a), chunks(b))
		bHasDoubleWild := slices.Contains(chunks(b), doubleWild)
		t.Cover(intersects, 20, "intersecting")
		t.Cover(!intersects, 20, "disjoint")
		t.Cover(includes && a != b, 5, "a strictly includes b")
		t.Cover(intersects && !includes, 10, "overlap without inclusion")
		t.Cover(includes && !bHasDoubleWild, 3, "inclusion Includes must find")
		checkSetRelations(t, rel, a, b)
	}
}

// TestSetRelationsMatchReference compares Intersects and Includes with
// the exhaustive reference model.
func TestSetRelationsMatchReference(t *testing.T) {
	pbt.Check(t, setRelationsProperty(realRelations), pbt.CheckCoverage())
}

func checkSetRelations(t pbt.TB, rel setRelations, a, b KeyExpr) {
	t.Helper()
	witness, wantIntersects := refIntersects(chunks(a), chunks(b))
	if got := rel.intersects(a, b); got != wantIntersects {
		if wantIntersects {
			t.Errorf("Intersects(%q, %q) = false, but both match %q",
				a, b, strings.Join(witness, delimiter))
		} else {
			t.Errorf("Intersects(%q, %q) = true, but no key matches both", a, b)
		}
		return
	}
	if got := rel.intersects(b, a); got != wantIntersects {
		t.Errorf("Intersects(%q, %q) = %v, want %v (symmetry)", b, a, got, wantIntersects)
		return
	}
	counterexample, semanticIncludes := refIncludes(chunks(a), chunks(b))
	got := rel.includes(a, b)
	if got && !semanticIncludes {
		t.Errorf("Includes(%q, %q) = true, but %q matches only the second",
			a, b, strings.Join(counterexample, delimiter))
		return
	}
	// Includes ports zenoh-rust's left-to-right includer, which gives up
	// as soon as a `**` on the right meets a non-`**` chunk on the left.
	// It therefore misses some inclusions, such as `*/**` including
	// `**/a`, and the router makes the same call. Completeness is only
	// required when the right side has no `**`.
	if !got && semanticIncludes && !slices.Contains(chunks(b), doubleWild) {
		t.Errorf("Includes(%q, %q) = false, but every key matching %q matches %q",
			a, b, b, a)
	}
}

// recorder is a pbt.TB that keeps the failure messages, so a test can
// check that the property fails for a mutant.
type recorder struct {
	name string
	errs []string
}

func (r *recorder) Helper()             {}
func (r *recorder) Name() string        { return r.name }
func (r *recorder) Logf(string, ...any) {}
func (r *recorder) Errorf(format string, args ...any) {
	r.errs = append(r.errs, fmt.Sprintf(format, args...))
}

// TestSetRelationsSavedCounterexamples pins the inputs that shaped the
// oracle. The first showed the model must count the empty key, which
// `**` matches and `*/**` does not. The second is an inclusion Includes
// misses by design, as zenoh-rust does.
func TestSetRelationsSavedCounterexamples(t *testing.T) {
	// The oracle below passes these only because of the model's verdicts,
	// so pin those first: a model that stopped counting the empty key
	// would say `*/**` includes `**` and the check would pass vacuously.
	if cx, includes := refIncludes([]string{"*", "**"}, []string{"**"}); includes || len(cx) != 0 {
		t.Errorf(`refIncludes("*/**", "**") = %q, %v; want the empty key as counterexample`, cx, includes)
	}
	if _, includes := refIncludes([]string{"*", "**"}, []string{"**", "a"}); !includes {
		t.Error(`refIncludes("*/**", "**/a") = false; want true`)
	}
	checkSetRelations(t, realRelations, mustNew(t, "*/**"), mustNew(t, "**"))
	checkSetRelations(t, realRelations, mustNew(t, "*/**"), mustNew(t, "**/a"))
	if mustNew(t, "*/**").Includes(mustNew(t, "**/a")) {
		t.Error(`Includes("*/**", "**/a") = true; zenoh-rust returns false, update the comment in checkSetRelations`)
	}
}

// TestSetRelationsOracleCatchesMutants checks that the property fails
// for two plausible wrong implementations, so a passing run means
// something.
func TestSetRelationsOracleCatchesMutants(t *testing.T) {
	mutants := []struct {
		name string
		rel  setRelations
		want string
	}{
		{
			// Treats two expressions as intersecting only when one
			// contains the other; misses partial overlaps such as
			// "a/*" and "*/b".
			name: "intersects via inclusion",
			rel: setRelations{
				intersects: func(a, b KeyExpr) bool { return a.Includes(b) || b.Includes(a) },
				includes:   KeyExpr.Includes,
			},
			want: "Intersects(",
		},
		{
			// Confuses inclusion with intersection.
			name: "includes via intersects",
			rel: setRelations{
				intersects: KeyExpr.Intersects,
				includes:   KeyExpr.Intersects,
			},
			want: "Includes(",
		},
	}
	for _, m := range mutants {
		t.Run(m.name, func(t *testing.T) {
			rec := &recorder{name: t.Name()}
			pbt.Check(rec, setRelationsProperty(m.rel),
				pbt.Seed(1), pbt.NoSave(), pbt.NoReplay())
			if len(rec.errs) == 0 || !strings.Contains(rec.errs[0], m.want) {
				t.Fatalf("expected a failure mentioning %q, got %q", m.want, rec.errs)
			}
		})
	}
}

// TestAutocanonizeOracleCatchesMutant checks that the property fails for
// a canonicaliser that rewrites `**/*` to `**`. The output is canonical
// and the rewrite is idempotent, so only the set comparison catches it;
// for example `**` matches the empty key and `**/*` does not.
func TestAutocanonizeOracleCatchesMutant(t *testing.T) {
	dropStar := func(s string) (KeyExpr, error) {
		var out []string
		for c := range strings.SplitSeq(s, delimiter) {
			if c == singleWild && len(out) > 0 && out[len(out)-1] == doubleWild {
				continue
			}
			out = append(out, c)
		}
		return Autocanonize(strings.Join(out, delimiter))
	}
	rec := &recorder{name: t.Name()}
	pbt.Check(rec, autocanonizeProperty(dropStar), pbt.Seed(1), pbt.NoSave(), pbt.NoReplay())
	want := "changes whether key"
	if len(rec.errs) == 0 || !strings.Contains(rec.errs[0], want) {
		t.Fatalf("expected a failure mentioning %q, got %q", want, rec.errs)
	}
}

// TestVerbatimMatchesReference compares Intersects and Includes with the
// model on every pair of short expressions with a verbatim chunk, which the
// generators above leave out.
func TestVerbatimMatchesReference(t *testing.T) {
	sequences := func(alphabet []string, maxLen int) [][]string {
		all := [][]string{nil}
		for last := all; maxLen > 0; maxLen-- {
			var next [][]string
			for _, s := range last {
				for _, c := range alphabet {
					next = append(next, append(slices.Clone(s), c))
				}
			}
			all, last = append(all, next...), next
		}
		return all
	}
	// Two expressions of up to 4 chunks that both contain `**` have up to 6
	// others, which bounds the length of a shortest common key. A key that
	// only one of them matches need not be longer either.
	keys := sequences([]string{"a", "b", "@a"}, 6)
	type expr struct {
		ke      KeyExpr
		matches []bool // by index in keys
	}
	var exprs []expr
	for _, s := range sequences([]string{"a", "@a", "*", "**"}, 4) {
		ke, err := New(strings.Join(s, delimiter))
		if err != nil {
			continue // not canonical
		}
		e := expr{ke: ke}
		for _, k := range keys {
			e.matches = append(e.matches, refMatches(s, k))
		}
		exprs = append(exprs, e)
	}
	for _, a := range exprs {
		for _, b := range exprs {
			intersects, includes := false, true
			for i := range keys {
				intersects = intersects || a.matches[i] && b.matches[i]
				includes = includes && (a.matches[i] || !b.matches[i])
			}
			if got := a.ke.Intersects(b.ke); got != intersects {
				t.Errorf("Intersects(%q, %q) = %v, want %v", a.ke, b.ke, got, intersects)
			}
			// Includes may miss an inclusion when b contains `**`.
			mayMiss := strings.Contains(b.ke.String(), doubleWild)
			if got := a.ke.Includes(b.ke); got != includes && (got || !mayMiss) {
				t.Errorf("Includes(%q, %q) = %v, want %v", a.ke, b.ke, got, includes)
			}
		}
	}
}

// The generators above leave `$*` out: its reference model needs concrete
// chunks of several characters, which would make the walk over whole keys
// too large. The property below covers it one chunk at a time.

// refChunkMatches reports whether the concrete text belongs to the set
// the chunk pattern denotes.
func refChunkMatches(pattern, text string) bool {
	if rest, ok := strings.CutPrefix(pattern, subWild); ok {
		for i := 0; i <= len(text); i++ {
			if refChunkMatches(rest, text[i:]) {
				return true
			}
		}
		return false
	}
	if pattern == "" || text == "" {
		return pattern == text
	}
	return pattern[0] == text[0] && refChunkMatches(pattern[1:], text[1:])
}

// genSubWildChunk draws a chunk with at least one literal character.
var genSubWildChunk = pbt.Map(
	pbt.SliceOfN(pbt.SampledFrom([]string{"a", "b", subWild}), 1, 5),
	func(atoms []string) KeyExpr {
		s := strings.Join(atoms, "")
		if strings.Trim(s, subWild) == "" {
			s += "a"
		}
		k, err := Autocanonize(s)
		if err != nil {
			panic(err)
		}
		return k
	},
)

func TestSubChunkWildcardMatchesReference(t *testing.T) {
	pbt.Check(t, func(t *pbt.T) {
		a := genSubWildChunk.Draw(t, "a")
		b := genSubWildChunk.Draw(t, "b")
		literals := func(k KeyExpr) int {
			return len(strings.ReplaceAll(k.String(), subWild, ""))
		}
		// A text longer than this repeats a character both sides match
		// with `$*`. "c" stands for every character no pattern has.
		bound := literals(a) + literals(b) + 1
		intersects, includes := false, true
		level := []string{""}
		for range bound {
			next := make([]string, 0, 3*len(level))
			for _, prefix := range level {
				for _, c := range refAlphabet {
					text := prefix + c
					next = append(next, text)
					inA, inB := refChunkMatches(a.String(), text), refChunkMatches(b.String(), text)
					intersects = intersects || inA && inB
					includes = includes && (inA || !inB)
				}
			}
			level = next
			if len(level) > 3000 { // enough for patterns this short
				break
			}
		}
		t.Cover(intersects && a != b, 10, "intersecting")
		t.Cover(!intersects, 10, "disjoint")
		if got := a.Intersects(b); got != intersects {
			t.Errorf("Intersects(%q, %q) = %v, want %v", a, b, got, intersects)
		}
		if got := b.Intersects(a); got != intersects {
			t.Errorf("Intersects(%q, %q) = %v, want %v", b, a, got, intersects)
		}
		if got := a.Includes(b); got != includes {
			t.Errorf("Includes(%q, %q) = %v, want %v", a, b, got, includes)
		}
	}, pbt.CheckCoverage())
}
