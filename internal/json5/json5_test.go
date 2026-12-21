package json5

import (
	"reflect"
	"strings"
	"testing"
)

func TestParsePrimitives(t *testing.T) {
	cases := map[string]any{
		`"abc"`:                     "abc",
		`'abc'`:                     "abc",
		`""`:                        "",
		`'\n'`:                      "\n",
		`"\t"`:                      "\t",
		`"A"`:                       "A",
		`"\x41"`:                    "A",
		`"\xe9"`:                    "é", // a code point, not a byte
		`"\ud83d\ude00"`:            "😀", // surrogate pair
		`"\ud83d!"`:                 "\uFFFD!",
		`"\ud83d\u0041"`:            "\uFFFDA",
		`"line1\` + "\n" + `line2"`: "line1line2", // line continuation
		`42`:                        int64(42),
		`-7`:                        int64(-7),
		`+5`:                        int64(5),
		`0x10`:                      int64(16),
		`0xDEADBEEF`:                int64(0xDEADBEEF),
		`3.14`:                      3.14,
		`-0.5`:                      -0.5,
		`.5`:                        0.5,
		`5.`:                        5.0,
		`1e3`:                       1000.0,
		`1.5e-2`:                    0.015,
		`true`:                      true,
		`false`:                     false,
		`null`:                      nil,
		`{}`:                        map[string]any{},
		`[]`:                        []any(nil),
		`[1, 2, 3,]`:                []any{int64(1), int64(2), int64(3)},
		`{a: 1, b: 2,}`:             map[string]any{"a": int64(1), "b": int64(2)},
		`{"quoted": 1}`:             map[string]any{"quoted": int64(1)},
		`[[1, 2], [3]]`:             []any{[]any{int64(1), int64(2)}, []any{int64(3)}},
		`{"a": {"b": 1}}`:           map[string]any{"a": map[string]any{"b": int64(1)}},

		// A line continuation inside a surrogate pair adds nothing.
		`"\ud83d\` + "\n" + `\ude00"`: "😀",
	}
	for src, want := range cases {
		t.Run(src, func(t *testing.T) {
			got, err := Parse(src)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Parse(%q) = %#v, want %#v", src, got, want)
			}
		})
	}
}

func TestParseCommentVariants(t *testing.T) {
	// Comments must be accepted between every structural token.
	src := `
		// before root
		{
			/* between fields */
			a: 1, // inline after value
			b /* between key and colon */ : /* between colon and value */ 2,
			c: [
				1, // inside array
				/* between elements */
				2,
			],
			d: { /* empty object with comment */ },
		}
		// trailing
	`
	v, err := Parse(src)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"a": int64(1),
		"b": int64(2),
		"c": []any{int64(1), int64(2)},
		"d": map[string]any{},
	}
	if !reflect.DeepEqual(v, want) {
		t.Errorf("parsed = %#v, want %#v", v, want)
	}
}

func TestParseDeeplyNested(t *testing.T) {
	// 16 levels of nesting exercises recursive descent without a stack limit.
	const depth = 16
	var b strings.Builder
	for range depth {
		b.WriteString("{ a: ")
	}
	b.WriteString("42")
	for range depth {
		b.WriteString(" }")
	}
	v, err := Parse(b.String())
	if err != nil {
		t.Fatal(err)
	}
	for i := range depth {
		m, ok := v.(map[string]any)
		if !ok {
			t.Fatalf("level %d not a map: %T", i, v)
		}
		v = m["a"]
	}
	if v != int64(42) {
		t.Errorf("leaf = %v, want 42", v)
	}
}

func TestParseErrors(t *testing.T) {
	bad := []string{
		``,                        // empty input
		`{`,                       // unterminated object
		`[1, 2`,                   // unterminated array
		`{"a"}`,                   // missing ':' and value
		`{a: 1 b: 2}`,             // missing ',' separator
		`{a: }`,                   // missing value
		`"unterminated`,           // unterminated string
		`'unterminated`,           // unterminated single-quoted string
		`"\z"`,                    // unknown escape
		`/* unterminated comment`, // unterminated block comment
		`0x`,                      // empty hex
		`0xZZ`,                    // non-hex digit
		`[1, 2] extra`,            // trailing non-whitespace content
		`{,}`,                     // bare comma
		`{a: 1,, b: 2}`,           // double comma
	}
	for _, src := range bad {
		t.Run(src, func(t *testing.T) {
			if _, err := Parse(src); err == nil {
				t.Errorf("Parse(%q) expected error", src)
			}
		})
	}
}

func TestParseErrorPosition(t *testing.T) {
	// Error messages must contain "line N col M" so they point at the
	// offending byte rather than just a vague "parse error".
	_, err := Parse("{\n  a: 1\n  b: 2\n}")
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "line ") || !strings.Contains(msg, "col ") {
		t.Errorf("error lacks line/col: %q", msg)
	}
}
