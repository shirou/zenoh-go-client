package keyexpr

import (
	"strings"
	"testing"
)

func TestStripPrefix(t *testing.T) {
	for _, tc := range []struct{ ke, prefix, want string }{ // want "" = no match
		{"a/b/c", "a/b", "c"},
		{"a/b/c", "a", "b/c"},
		{"a/b", "a/b", ""},
		{"ab/c", "a", ""},
		{"a/c", "a/b", ""},
		{"a/*/c", "a/b", "c"},
		{"*/b/**", "a/b", "**"},
		{"*/*", "a/b", ""},
		{"a$*/c", "ab", "c"},
		{"b$*/c", "ab", ""},
		{"$*/c", "ab", ""},     // not canonical
		{"a$*b/c", "acb", "c"}, // zenoh-rust misses this match
		{"**", "a/b", "**"},
		{"a/**/c", "a/b", "**/c"},
		{"**/c", "a/b", "**/c"},
		{"@x/a", "@x", "a"},
		{"*/a", "@x", ""},
		{"**", "@x", ""},
		{"**", "a/@x", ""},
		{"**/@x/b", "a/@x", "b"},
		{"**/@x/**", "a/@x/b", "**"},
		{"**/@x/*/c", "a/a/@x/b", "c"},
	} {
		got, ok := StripPrefix(tc.ke, tc.prefix)
		if ok != (tc.want != "") || got != tc.want {
			t.Errorf("StripPrefix(%q, %q) = %q, %v, want %q", tc.ke, tc.prefix, got, ok, tc.want)
		}
	}
}

// A key from the network must not keep the session busy: trying every way
// to divide the prefix among these "**" takes minutes.
func TestStripPrefixManyWildcards(t *testing.T) {
	ke, prefix := strings.Repeat("**/a/", 15)+"@y/z", strings.Repeat("a/", 40)+"@x"
	if rest, ok := StripPrefix(ke, prefix); ok {
		t.Errorf("StripPrefix = %q", rest)
	}
}

// Compares StripPrefix with what it means: the result matches a key exactly
// when the argument matches it below the prefix. With "**" the result may
// match less, since it is a single key expression.
func TestStripPrefixMeaning(t *testing.T) {
	sequences := func(alphabet []string, maxLen int) []string {
		var all []string
		last := alphabet
		for range maxLen {
			all = append(all, last...)
			var next []string
			for _, s := range last {
				for _, c := range alphabet {
					next = append(next, s+"/"+c)
				}
			}
			last = next
		}
		return all
	}
	var exprs []KeyExpr
	for _, s := range sequences([]string{"a", "@a", "*", "**", "a$*"}, 4) {
		if ke, err := New(s); err == nil {
			exprs = append(exprs, ke)
		}
	}
	var keys []KeyExpr
	for _, s := range sequences([]string{"a", "@a", "ab"}, 3) {
		ke, err := New(s)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, ke)
	}
	for _, prefix := range []string{"a", "@a", "ab/a", "a/@a", "@a/a"} {
		below := make([]KeyExpr, len(keys))
		for i, k := range keys {
			var err error
			if below[i], err = New(prefix + "/" + k.String()); err != nil {
				t.Fatal(err)
			}
		}
		for _, ke := range exprs {
			rest, ok := StripPrefix(ke.String(), prefix)
			var restKE KeyExpr
			if ok {
				var err error
				if restKE, err = New(rest); err != nil {
					t.Fatalf("StripPrefix(%q, %q) = %q, not canonical: %v", ke, prefix, rest, err)
				}
			}
			for i, k := range keys {
				want, got := ke.Intersects(below[i]), ok && restKE.Intersects(k)
				mayMiss := ok && strings.Contains(ke.String(), "**")
				if got && !want || want && !got && !mayMiss {
					t.Fatalf("StripPrefix(%q, %q) = %q, %v: matches %q = %v, want %v", ke, prefix, rest, ok, k, got, want)
				}
			}
		}
	}
}
