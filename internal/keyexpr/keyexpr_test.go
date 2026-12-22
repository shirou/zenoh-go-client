package keyexpr

import (
	"strings"
	"testing"
)

// mustNew is the construct-or-fail helper used throughout table-driven tests.
func mustNew(t *testing.T, s string) KeyExpr {
	t.Helper()
	k, err := New(s)
	if err != nil {
		t.Fatalf("New(%q): %v", s, err)
	}
	return k
}

func TestNewCanonical(t *testing.T) {
	good := []string{
		"a",
		"a/b",
		"demo/example/*",
		"demo/**",
		"*/demo",
		"a/*/b",
		"a/*/**",
		"**",
		"sensor$*",
		"a/$*b/c",
		"a$*b$*c",
		"a/@adv/pub",
	}
	for _, s := range good {
		if _, err := New(s); err != nil {
			t.Errorf("New(%q) should succeed: %v", s, err)
		}
	}
}

func TestNewRejectsMalformed(t *testing.T) {
	bad := []string{
		"",
		"/a",
		"a/",
		"a//b",
		"a/#/b",
		"a/?/b",
		"a/$/b",
		"a/$*/b", // not canonical (need *)
		"a$*$*",  // not canonical (need a$*)
		"$$**",
		"a$**",
		"*$*",
		"a$b",
		"a**", // partial-chunk wildcard is spelled $*
		"**a", // same
		"a*b",
		"**/**", // not canonical
		"a/**/**/b",
		"**/*", // not canonical (need */**)
		"a/**/*",
	}
	for _, s := range bad {
		if _, err := New(s); err == nil {
			t.Errorf("New(%q) should fail", s)
		}
	}
}

func TestAutocanonize(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"a", "a"},
		{"a/b/c", "a/b/c"},
		// Collapse consecutive `**`:
		{"a/**/**/b", "a/**/b"},
		{"**/**", "**"},
		// Normalise `**/*` to `*/**`:
		{"a/**/*", "a/*/**"},
		{"**/*", "*/**"},
		// Interleaved stars, which two separate passes would leave
		// uncollapsed:
		{"a/**/*/**", "a/*/**"},
		{"**/**/*", "*/**"},
		{"**/*/**/**", "*/**"},
		{"a/**/*/b", "a/*/**/b"},
		// Collapse `$*` runs, and a chunk that is only `$*`:
		{"a$*$*$*b", "a$*b"},
		{"$*/a", "*/a"},
		{"**/$*$*", "*/**"},
		// Strip empty chunks from slack paths:
		{"a//b", "a/b"},
		{"/a/b", "a/b"},
		{"a/b/", "a/b"},
	}
	for _, tt := range tests {
		got, err := Autocanonize(tt.in)
		if err != nil {
			t.Errorf("Autocanonize(%q): %v", tt.in, err)
			continue
		}
		if got.String() != tt.want {
			t.Errorf("Autocanonize(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestIntersects(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		// Literal equality
		{"a/b", "a/b", true},
		{"a/b", "a/c", false},
		// Single-chunk wildcard
		{"a/*", "a/b", true},
		{"a/*/c", "a/b/c", true},
		{"a/*/c", "a/xyz/c", true},
		{"a/*/c", "a/b/d", false},
		{"a/*/c", "a/b/d/c", false}, // too many chunks
		// Double-chunk wildcard
		{"a/**", "a", true},
		{"a/**", "a/b", true},
		{"a/**", "a/b/c", true},
		{"a/**/c", "a/c", true},
		{"a/**/c", "a/b/c", true},
		{"a/**/c", "a/b/d/c", true},
		{"a/**/c", "a/b/d", false},
		// Mutual wildcards
		{"a/*", "*/b", true}, // matches "a/b"
		{"*/a", "a/*", true}, // matches "a/a"
		{"**", "**", true},
		{"**", "a/b/c/d", true},
		// Partial-chunk wildcard
		{"sensor$*", "sensor", true},
		{"sensor$*", "sensor12", true},
		{"sensor$*", "sens", false},
		{"sensor$*", "sensor1/x", false},
		{"a$*b", "a1b", true},
		{"a$*b", "ab", true},
		{"a$*a", "a", false},
		{"a$*", "$*b", true},
		{"a$*c", "$*b$*", true},
		{"a$*c", "b$*", false},
		{"x/a$*/**", "**/ab/c", true},
		// No wildcard matches a verbatim chunk
		{"a/**", "a/@adv/pub", false},
		{"**", "@adv", false},
		{"a/*", "a/@adv", false},
		{"$*v", "@adv", false},
		{"a/**/c", "a/@x/c", false},
		{"**/@adv/**", "a/b/@adv/pub/x", true},
		{"a/**/@adv/**", "a/@adv", true},
		{"a/@adv/*", "a/@adv/pub", true},
	}
	for _, c := range cases {
		a := mustNew(t, c.a)
		b := mustNew(t, c.b)
		if got := a.Intersects(b); got != c.want {
			t.Errorf("Intersects(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
		// Intersects is symmetric.
		if got := b.Intersects(a); got != c.want {
			t.Errorf("Intersects(%q, %q) [reversed] = %v, want %v", c.b, c.a, got, c.want)
		}
	}
}

func TestIncludes(t *testing.T) {
	cases := []struct {
		bigger, smaller string
		want            bool
	}{
		// Literal
		{"a/b", "a/b", true},
		{"a/b", "a/c", false},
		// Single wild
		{"a/*", "a/b", true},
		{"a/*", "a/b/c", false},
		{"a/*/c", "a/x/c", true},
		// Double wild on bigger
		{"a/**", "a", true},
		{"a/**", "a/b", true},
		{"a/**", "a/b/c/d", true},
		{"a/**/c", "a/c", true},
		{"a/**/c", "a/b/c", true},
		{"a/**/c", "a/b/x/c", true},
		{"a/**/c", "a/c/c", true},
		// Double wild on smaller → only a double wild on bigger can include it
		{"a/*", "a/**", false},
		{"a/b", "a/**", false},
		{"**", "a/**", true},
		{"a/**", "a/b/**", true},
		{"**/a", "**/b/a", true},
		// Different heads
		{"*/b", "a/b", true},
		{"a/b", "*/b", false},
		// Partial-chunk wildcard
		{"a$*", "ab", true},
		{"a$*", "a", true},
		{"a$*a", "a", false},
		{"*", "a$*", true},
		{"a$*", "*", false},
		{"a$*", "ab$*c", true},
		{"$*b$*", "a$*b", true},
		// No wildcard matches a verbatim chunk
		{"**", "a/@adv", false},
		{"*", "@adv", false},
		{"**/@adv", "a/@adv", true},
		{"**/@adv", "@x/@adv", false},
	}
	for _, c := range cases {
		big := mustNew(t, c.bigger)
		small := mustNew(t, c.smaller)
		if got := big.Includes(small); got != c.want {
			t.Errorf("%q.Includes(%q) = %v, want %v", c.bigger, c.smaller, got, c.want)
		}
	}
}

// Trying every length for every wildcard would not end within the timeout
// of the tests.
func TestMatchManyWildcards(t *testing.T) {
	const n = 40
	chunks := strings.Repeat("**/a/", n)
	partial := strings.Repeat("$*a", n)
	for _, c := range [][2]string{
		{chunks + "x", chunks + "y"},
		{chunks + "x", strings.Repeat("a/", 2*n) + "y"},
		{partial + "x", partial + "y"},
		{partial + "x", strings.Repeat("a", 2*n) + "y"},
	} {
		a, b := mustNew(t, c[0]), mustNew(t, c[1])
		if a.Intersects(b) || b.Intersects(a) {
			t.Errorf("%q and %q intersect", a, b)
		}
		if a.Includes(b) || b.Includes(a) {
			t.Errorf("%q and %q include each other", a, b)
		}
	}
}

func TestJoin(t *testing.T) {
	k := mustNew(t, "demo")
	joined, err := k.Join("foo/*")
	if err != nil {
		t.Fatal(err)
	}
	if joined.String() != "demo/foo/*" {
		t.Errorf("Join = %q", joined)
	}

	// Join with an expression that requires autocanonisation
	k2 := mustNew(t, "a")
	joined2, err := k2.Join("**/**")
	if err != nil {
		t.Fatal(err)
	}
	if joined2.String() != "a/**" {
		t.Errorf("Join with ** collapsing: got %q, want a/**", joined2)
	}
}

func TestConcat(t *testing.T) {
	k := mustNew(t, "demo/foo")
	concat, err := k.Concat("bar")
	if err != nil {
		t.Fatal(err)
	}
	if concat.String() != "demo/foobar" {
		t.Errorf("Concat = %q, want demo/foobar", concat)
	}

	// "demo/foo" + "*" → "demo/foo*" is invalid (mixed literal+wild chunk).
	if _, err := k.Concat("*"); err == nil {
		t.Error("Concat producing invalid chunk should fail")
	}
}
