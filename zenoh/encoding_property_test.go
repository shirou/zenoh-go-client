package zenoh

import (
	"slices"
	"strings"
	"testing"

	"go.ymotongpoo.com/pbt"
)

// The properties in this file pin down how an Encoding and its string
// form relate, following zenoh-rust's Encoding: a string parses to a
// predefined id when its prefix is in the catalogue and to a custom
// encoding holding the whole string otherwise, and String gives the
// string back. Two inputs do not come back as they went in: a
// separator before an empty schema is dropped, because an empty schema
// is the same as none, and the empty string is the default encoding,
// "zenoh/bytes".

// predefinedPrefixes lists the catalogue's prefixes in a fixed order, so
// a seed always draws the same one.
var predefinedPrefixes = func() []string {
	out := make([]string, 0, len(encodingPrefixToID))
	for p := range encodingPrefixToID {
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}()

// genEncodingText draws text over a small alphabet that includes the
// schema separator, so that a schema or a custom name often holds one.
// The alphabet cannot spell a catalogue prefix.
var genEncodingText = pbt.StringOfN(pbt.SampledFrom([]rune("ab/;<>09-+.")), 0, 10)

// genEncodingString draws "<prefix>[;schema]" where the prefix is a
// catalogue prefix, arbitrary text, or a catalogue prefix in upper case,
// which must not match: the catalogue is case-sensitive.
var genEncodingString = pbt.Custom("encoding string", func(t *pbt.T) string {
	prefix := pbt.OneOf(
		pbt.SampledFrom(predefinedPrefixes),
		genEncodingText,
		pbt.Map(pbt.SampledFrom(predefinedPrefixes), strings.ToUpper),
	).Draw(t, "prefix")
	if !pbt.Bool().Draw(t, "has schema") {
		return prefix
	}
	return prefix + schemaSep + genEncodingText.Draw(t, "schema")
})

// TestEncodingFromStringProperties checks that parsing any string gives
// a predefined id when its prefix is in the catalogue and a custom
// encoding holding the whole string otherwise, that String gives the
// string back but for the two exceptions above, and that the parsed
// form is stable after one more String and parse.
func TestEncodingFromStringProperties(t *testing.T) {
	pbt.Check(t, func(t *pbt.T) {
		s := genEncodingString.Draw(t, "s")
		e := NewEncodingFromString(s)
		prefix, schema, hasSep := strings.Cut(s, schemaSep)
		id, known := encodingPrefixToID[prefix]
		t.Cover(known, 25, "known prefix")
		t.Cover(!known, 25, "custom")
		t.Cover(known && hasSep && schema == "", 0.2, "known prefix with an empty schema")
		t.Cover(!known && strings.Contains(s, schemaSep), 10, "custom holding a separator")

		want := s
		switch {
		case s == "":
			if e != NewEncodingDefault() {
				t.Fatalf("empty string -> %+v, want the default", e)
			}
			want = "zenoh/bytes"
		case known:
			if e.ID() != id || e.Schema() != schema {
				t.Fatalf("%q -> %+v, want id %d with schema %q", s, e, id, schema)
			}
			if schema == "" {
				want = prefix
			}
		default:
			if e.ID() != customEncodingID || e.Schema() != s {
				t.Fatalf("%q -> %+v, want the custom id with the whole string as schema", s, e)
			}
		}
		if got := e.String(); got != want {
			t.Fatalf("%q -> %+v -> %q, want %q", s, e, got, want)
		}
		if again := NewEncodingFromString(e.String()); again != e {
			t.Fatalf("%q -> %+v -> %q -> %+v, not stable", s, e, e.String(), again)
		}
	}, pbt.CheckCoverage())
}

// TestEncodingWithSchemaProperties checks that WithSchema keeps an
// encoding's name, the part of its string before the first separator,
// and puts the new schema after it. A custom encoding with an empty name
// has nothing to keep, so it becomes the schema alone, as in zenoh-rust.
func TestEncodingWithSchemaProperties(t *testing.T) {
	pbt.Check(t, func(t *pbt.T) {
		e := NewEncodingFromString(genEncodingString.Draw(t, "s"))
		schema := genEncodingText.Draw(t, "new schema")
		name, _, _ := strings.Cut(e.String(), schemaSep)
		t.Cover(e.ID() == customEncodingID && name != "", 20, "named custom encoding")

		want := name
		switch {
		case e.ID() == customEncodingID && name == "":
			want = schema
		case schema != "":
			want = name + schemaSep + schema
		}
		if got := e.WithSchema(schema).String(); got != want {
			t.Fatalf("%q.WithSchema(%q) = %q, want %q", e, schema, got, want)
		}
	}, pbt.CheckCoverage())
}

// TestEncodingEmptySchemaLiteral keeps the counterexample that showed an
// empty schema is dropped, saved under testdata/pbt as well.
func TestEncodingEmptySchemaLiteral(t *testing.T) {
	e := NewEncodingFromString("application/cbor;")
	if e != EncodingApplicationCbor {
		t.Fatalf("parse %q = %+v, want %+v", "application/cbor;", e, EncodingApplicationCbor)
	}
	if got := e.String(); got != "application/cbor" {
		t.Fatalf("String = %q, want %q", got, "application/cbor")
	}
}
