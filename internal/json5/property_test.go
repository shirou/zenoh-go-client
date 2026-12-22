package json5

import (
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf16"

	"go.ymotongpoo.com/pbt"
)

// The property in this file draws a value tree of the Go types Parse
// returns, writes it out as JSON5 with randomly chosen spellings
// (comments, quotes, escapes, unquoted keys, hex and dotted numbers,
// trailing commas) and checks that Parse gives the value back.

// genText draws string content: mostly characters that need care in a
// JSON5 string (quotes, backslash, slash, controls, line separators),
// some Latin, CJK and astral letters and any Unicode scalar value.
var genText = pbt.StringOfN(pbt.Frequency(
	pbt.W(4, pbt.SampledFrom([]rune("ab $_9\"'\\/\n\t\r\b\f\x00\x1f\u2028\u2029"))),
	pbt.W(2, pbt.SampledFrom([]rune("éÅ名字😀𝄞"))),
	pbt.W(1, pbt.Rune()),
), 0, 6)

// genKey draws an object key; about half come from an identifier
// alphabet, so most of those may be written unquoted.
var genKey = pbt.OneOf(
	pbt.StringOfN(pbt.SampledFrom([]rune("ab_$9é名")), 1, 4),
	genText,
)

// genFloat draws a finite float64, a quarter of them whole numbers.
var genFloat = pbt.Frequency(
	pbt.W(3, pbt.Float64()),
	pbt.W(1, pbt.Map(pbt.Int64Range(-1<<20, 1<<20), func(i int64) float64 { return float64(i) })),
)

// hugeInt is a whole number outside the int64 range, which Parse reads
// as a float64 when it is written without a '.' or an exponent.
type hugeInt float64

var genHugeInt = pbt.Map(pbt.Float64Range(0x1p63, 0x1p80), func(f float64) hugeInt { return hugeInt(f) })

var genLeaf = pbt.OneOf(
	pbt.Just[any](nil),
	pbt.AsAny(pbt.Bool()),
	pbt.AsAny(pbt.Int64()),
	pbt.AsAny(genFloat),
	pbt.AsAny(genHugeInt),
	pbt.AsAny(pbt.Map(genHugeInt, func(h hugeInt) hugeInt { return -h })),
	pbt.AsAny(genText),
)

var genValue = pbt.Recursive(genLeaf, func(self pbt.Gen[any]) pbt.Gen[any] {
	return pbt.OneOf(
		pbt.AsAny(pbt.SliceOfN(self, 0, 4)),
		pbt.AsAny(pbt.MapOfN(genKey, self, 0, 4)),
	)
})

func TestParseReadsEveryJSON5Spelling(t *testing.T) {
	pbt.Check(t, pbt.ForAll(genValue, func(t *pbt.T, v any) {
		w := &writer{t: t}
		w.gap()
		w.value(v)
		w.gap()
		src := w.b.String()

		got, err := Parse(src)
		if err != nil {
			t.Fatalf("Parse(%q): %v", src, err)
		}
		if want := normalize(v); !reflect.DeepEqual(got, want) {
			t.Fatalf("Parse(%q) = %#v, want %#v", src, got, want)
		}

		t.Cover(w.has("surrogate pair"), 2, "surrogate pair")
		t.Cover(w.has(`\x escape above 0x7F`), 2, `\x escape above 0x7F`)
		t.Cover(w.has(`\0 escape`), 2, `\0 escape`)
		t.Cover(w.has("line continuation"), 10, "line continuation")
		t.Cover(w.has("unquoted key"), 20, "unquoted key")
		t.Cover(w.has("hex integer"), 10, "hex integer")
		t.Cover(w.has("leading dot"), 2, "leading dot")
		t.Cover(w.has("trailing dot"), 5, "trailing dot")
		t.Cover(w.has("exponent"), 5, "exponent")
		t.Cover(w.has("signed hex"), 5, "signed hex")
		t.Cover(w.has("integer beyond int64"), 10, "integer beyond int64")
		t.Cover(w.has("comment"), 30, "comment")
		t.Cover(w.has("trailing comma"), 20, "trailing comma")
	}), pbt.CheckCoverage())
}

// normalize turns a drawn value into what Parse returns for it: Parse
// gives an empty array as a nil slice and a huge integer as a float64.
func normalize(v any) any {
	switch v := v.(type) {
	case hugeInt:
		return float64(v)
	case []any:
		if len(v) == 0 {
			return []any(nil)
		}
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = normalize(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = normalize(e)
		}
		return out
	}
	return v
}

// writer writes a value as JSON5, drawing each spelling choice from t
// and recording which features it used.
type writer struct {
	t    *pbt.T
	b    strings.Builder
	used []string
}

func (w *writer) use(feature string) {
	if !w.has(feature) {
		w.used = append(w.used, feature)
	}
}

func (w *writer) has(feature string) bool { return slices.Contains(w.used, feature) }

// gap writes nothing, whitespace or a comment between tokens.
func (w *writer) gap() {
	g := pbt.SampledFrom([]string{"", "", " ", "\n\t", "// c\n", "/* c */", "/**/ "}).Draw(w.t, "gap")
	if strings.Contains(g, "/") {
		w.use("comment")
	}
	w.b.WriteString(g)
}

func (w *writer) value(v any) {
	switch v := v.(type) {
	case nil:
		w.b.WriteString("null")
	case bool:
		w.b.WriteString(strconv.FormatBool(v))
	case int64:
		w.int(v)
	case float64:
		w.float(v)
	case hugeInt:
		w.use("integer beyond int64")
		w.b.WriteString(strconv.FormatFloat(float64(v), 'f', -1, 64))
	case string:
		w.string(v)
	case []any:
		w.b.WriteByte('[')
		for i, e := range v {
			if i > 0 {
				w.b.WriteByte(',')
			}
			w.gap()
			w.value(e)
			w.gap()
		}
		w.close(len(v), ']')
	case map[string]any:
		w.b.WriteByte('{')
		// Sorted, so that the same choices write the same text.
		for i, k := range slices.Sorted(maps.Keys(v)) {
			if i > 0 {
				w.b.WriteByte(',')
			}
			w.gap()
			w.key(k)
			w.gap()
			w.b.WriteByte(':')
			w.gap()
			w.value(v[k])
			w.gap()
		}
		w.close(len(v), '}')
	default:
		panic(fmt.Sprintf("unexpected %T", v))
	}
}

// close ends an array or object, sometimes after a trailing comma.
func (w *writer) close(n int, end byte) {
	if n > 0 && pbt.Bool().Draw(w.t, "trailing comma") {
		w.use("trailing comma")
		w.b.WriteByte(',')
		w.gap()
	}
	w.b.WriteByte(end)
}

func (w *writer) int(v int64) {
	if pbt.Bool().Draw(w.t, "hex") {
		w.use("hex integer")
		mag := uint64(v)
		if v < 0 {
			w.b.WriteByte('-')
			mag = -mag
		} else if pbt.Bool().Draw(w.t, "plus") {
			w.use("signed hex")
			w.b.WriteByte('+')
		}
		w.b.WriteString(pbt.SampledFrom([]string{"0x", "0X"}).Draw(w.t, "hex prefix"))
		digits := strconv.FormatUint(mag, 16)
		if pbt.Bool().Draw(w.t, "upper hex") {
			digits = strings.ToUpper(digits)
		}
		w.b.WriteString(digits)
		return
	}
	if v >= 0 && pbt.Bool().Draw(w.t, "plus") {
		w.b.WriteByte('+')
	}
	w.b.WriteString(strconv.FormatInt(v, 10))
}

// float writes v with a '.' or an exponent, as Parse reads anything
// without one as an integer.
func (w *writer) float(v float64) {
	s := strconv.FormatFloat(v, pbt.SampledFrom([]byte("efg")).Draw(w.t, "float format"), -1, 64)
	if !strings.ContainsAny(s, ".e") {
		s += "."
		w.use("trailing dot")
	}
	if strings.Contains(s, "e") {
		w.use("exponent")
	}
	if rest, ok := strings.CutPrefix(s, "0."); ok && rest != "" && pbt.Bool().Draw(w.t, "leading dot") {
		s = "." + rest
		w.use("leading dot")
	} else if rest, ok := strings.CutPrefix(s, "-0."); ok && rest != "" && pbt.Bool().Draw(w.t, "leading dot") {
		s = "-." + rest
		w.use("leading dot")
	}
	if pbt.Bool().Draw(w.t, "upper E") {
		s = strings.ToUpper(s)
	}
	if v >= 0 && !math.Signbit(v) && pbt.Bool().Draw(w.t, "plus") {
		s = "+" + s
	}
	w.b.WriteString(s)
}

func (w *writer) key(k string) {
	if isIdentifier(k) && pbt.Bool().Draw(w.t, "unquoted") {
		w.use("unquoted key")
		w.b.WriteString(k)
		return
	}
	w.string(k)
}

// isIdentifier reports whether k can be written as an unquoted key, by
// the narrower of the JSON5 rule and the one Parse implements.
func isIdentifier(k string) bool {
	for i, r := range k {
		if !unicode.IsLetter(r) && r != '_' && r != '$' && (i == 0 || !unicode.IsDigit(r)) {
			return false
		}
	}
	return k != ""
}

var namedEscapes = map[rune]string{
	'"': `\"`, '\'': `\'`, '\\': `\\`, '/': `\/`,
	'\n': `\n`, '\t': `\t`, '\r': `\r`, '\b': `\b`, '\f': `\f`,
}

func (w *writer) string(s string) {
	quote := pbt.SampledFrom([]rune(`"'`)).Draw(w.t, "quote")
	w.b.WriteRune(quote)
	rs := []rune(s)
	for i, r := range rs {
		if pbt.IntRange(0, 9).Draw(w.t, "continuation") == 0 {
			w.use("line continuation")
			w.b.WriteString("\\\n")
		}
		mustEscape := r == quote || r == '\\' || r < 0x20 || r == '\u2028' || r == '\u2029'
		if !mustEscape && pbt.IntRange(0, 2).Draw(w.t, "escape") > 0 {
			w.b.WriteRune(r)
			continue
		}
		var forms []string
		if e, ok := namedEscapes[r]; ok {
			forms = append(forms, e)
		}
		if r < 0x100 {
			forms = append(forms, fmt.Sprintf(`\x%02x`, r))
		}
		// \0 may not be followed by a digit.
		if r == 0 && (i+1 == len(rs) || rs[i+1] < '0' || rs[i+1] > '9') {
			forms = append(forms, `\0`)
		}
		if r1, r2 := utf16.EncodeRune(r); r1 != unicode.ReplacementChar {
			forms = append(forms, fmt.Sprintf(`\u%04x\u%04X`, r1, r2), fmt.Sprintf("\\u%04x\\\n\\u%04x", r1, r2))
		} else {
			forms = append(forms, fmt.Sprintf(`\u%04x`, r))
		}
		e := pbt.SampledFrom(forms).Draw(w.t, "escape form")
		switch {
		case strings.HasPrefix(e, `\x`) && r > 0x7F:
			w.use(`\x escape above 0x7F`)
		case strings.Count(e, `\u`) == 2:
			w.use("surrogate pair")
			if strings.Contains(e, "\n") {
				w.use("line continuation")
			}
		case e == `\0`:
			w.use(`\0 escape`)
		}
		w.b.WriteString(e)
	}
	w.b.WriteRune(quote)
}
