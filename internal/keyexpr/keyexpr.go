package keyexpr

import (
	"fmt"
	"strings"
)

// Wildcard tokens used throughout the package.
const (
	singleWild     = "*"
	doubleWild     = "**"
	subWild        = "$*" // within a chunk
	delimiter      = "/"
	verbatimPrefix = "@"
	forbiddenChars = "#?"
)

// KeyExpr is a validated, canonical-form key expression. The zero value is
// not a valid key expression — always construct through New or Autocanonize.
type KeyExpr struct {
	s string
}

// New validates that s is in canonical form and returns a KeyExpr wrapping
// it. Returns an error if s is empty, contains forbidden characters, has
// empty chunks, or is not in canonical form (e.g., `**/*` is rejected —
// Autocanonize would rewrite it to `*/**`).
func New(s string) (KeyExpr, error) {
	if err := validate(s); err != nil {
		return KeyExpr{}, err
	}
	return KeyExpr{s: s}, nil
}

// Autocanonize normalises s (collapses `**/**` → `**` and `$*$*` → `$*`,
// rewrites `**/*` as `*/**` and a `$*` chunk as `*`, strips empty chunks /
// boundary slashes) and returns the canonical KeyExpr.
func Autocanonize(s string) (KeyExpr, error) {
	canon, err := canonize(s)
	if err != nil {
		return KeyExpr{}, err
	}
	return New(canon)
}

// String returns the canonical key expression text.
func (k KeyExpr) String() string { return k.s }

// Clone returns k with a string of its own. A key cut out of a longer string,
// as StripPrefix does, keeps all of that in memory.
func (k KeyExpr) Clone() KeyExpr { return KeyExpr{s: strings.Clone(k.s)} }

// IsZero reports whether the value is the zero KeyExpr.
func (k KeyExpr) IsZero() bool { return k.s == "" }

// Equal reports whether two key expressions have identical canonical form.
// Canonicalisation guarantees set equality ↔ string equality.
func (k KeyExpr) Equal(o KeyExpr) bool { return k.s == o.s }

// isPlain reports whether s is a valid key expression without wildcards. It
// looks at each byte once, as every received message has its key validated.
// Otherwise s may still be valid, which validate finds out.
func isPlain(s string) bool {
	prev := byte('/')
	for i := range len(s) {
		c := s[i]
		switch c {
		case '*', '$', '#', '?':
			return false
		case '/':
			if prev == '/' {
				return false
			}
		}
		prev = c
	}
	return prev != '/'
}

func validate(s string) error {
	if isPlain(s) {
		return nil
	}
	if s == "" {
		return fmt.Errorf("keyexpr: empty")
	}
	if strings.HasPrefix(s, delimiter) {
		return fmt.Errorf("keyexpr: leading '/' in %q", s)
	}
	if strings.HasSuffix(s, delimiter) {
		return fmt.Errorf("keyexpr: trailing '/' in %q", s)
	}
	if strings.ContainsAny(s, forbiddenChars) {
		return fmt.Errorf("keyexpr: forbidden character in %q (%s reserved)", s, forbiddenChars)
	}

	var prev string
	for c := range strings.SplitSeq(s, delimiter) {
		if c == "" {
			return fmt.Errorf("keyexpr: empty chunk in %q", s)
		}
		if err := validateChunk(c); err != nil {
			return err
		}
		if prev == doubleWild {
			if c == doubleWild {
				return fmt.Errorf("keyexpr: `**/**` is not canonical; use `**`")
			}
			if c == singleWild {
				return fmt.Errorf("keyexpr: `**/*` is not canonical; use `*/**`")
			}
		}
		prev = c
	}
	return nil
}

// validateChunk checks the wildcards of one non-empty chunk: it is `*`,
// `**`, or text in which `$` and `*` only occur together as `$*`.
func validateChunk(c string) error {
	if c == singleWild || c == doubleWild {
		return nil
	}
	if c == subWild {
		return fmt.Errorf("keyexpr: chunk `$*` is not canonical; use `*`")
	}
	if strings.Contains(c, subWild+subWild) {
		return fmt.Errorf("keyexpr: `$*$*` in chunk %q is not canonical; use `$*`", c)
	}
	if strings.ContainsAny(strings.ReplaceAll(c, subWild, ""), "$*") {
		return fmt.Errorf("keyexpr: invalid chunk %q (`*` must be a whole chunk, `**`, or part of `$*`)", c)
	}
	return nil
}

// canonizeChunk collapses runs of `$*` and turns a chunk that is only
// `$*` into `*`.
func canonizeChunk(c string) string {
	for strings.Contains(c, subWild+subWild) {
		c = strings.ReplaceAll(c, subWild+subWild, subWild)
	}
	if c == subWild {
		return singleWild
	}
	return c
}

// canonize rewrites s to canonical form using a single pass that normalises
// each newly-appended chunk against the current tail. This handles
// arbitrarily interleaved `**,**,*` sequences correctly (two separate
// passes would miss adjacencies introduced by the `**/*` → `*/**` swap).
//
// Forbidden characters and misplaced `$` or `*` are not checked here; the
// subsequent validate step catches them.
func canonize(s string) (string, error) {
	if s == "" {
		return "", fmt.Errorf("keyexpr: empty")
	}

	compact := make([]string, 0, 8)
	for c := range strings.SplitSeq(s, delimiter) {
		if c == "" {
			continue // tolerate `//` and leading/trailing `/`
		}
		compact = append(compact, canonizeChunk(c))
		// After each append, normalise the tail until no rule fires.
		for len(compact) >= 2 {
			last := compact[len(compact)-1]
			prev := compact[len(compact)-2]
			switch {
			case last == doubleWild && prev == doubleWild:
				compact = compact[:len(compact)-1]
			case last == singleWild && prev == doubleWild:
				compact[len(compact)-2] = singleWild
				compact[len(compact)-1] = doubleWild
			default:
				goto next
			}
		}
	next:
	}

	if len(compact) == 0 {
		return "", fmt.Errorf("keyexpr: no chunks after canonisation of %q", s)
	}
	return strings.Join(compact, delimiter), nil
}
