package json5

import (
	"reflect"
	"strings"
	"testing"
)

// Lone surrogates, which TestParseReadsEveryJSON5Spelling does not generate.
func TestParseLoneSurrogates(t *testing.T) {
	cases := map[string]any{
		`"\ud83d!"`:      "\uFFFD!",
		`"\ud83d\u0041"`: "\uFFFDA",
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
		`{a: 1, "\u0061": 2}`,     // duplicate key, spelt differently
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
