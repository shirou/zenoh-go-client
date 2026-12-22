package keyexpr

import "strings"

// Intersects reports whether the two key expressions share at least one
// concrete key in common.
func (k KeyExpr) Intersects(other KeyExpr) bool {
	// Fast path: two wildcard-free KEs intersect iff they are equal.
	// Router forwarding for concrete PUSH keys against concrete subscriber
	// keys lands here most often.
	if !hasWildcard(k.s) && !hasWildcard(other.s) {
		return k.s == other.s
	}
	return chunkIntersect(k.s, other.s)
}

func hasWildcard(s string) bool { return strings.IndexByte(s, '*') >= 0 }

// chunkIntersect runs the recursive algorithm. a and b are raw canonical
// key-expression strings; both are assumed well-formed.
func chunkIntersect(a, b string) bool {
	for a != "" && b != "" {
		ca, ra := splitChunk(a)
		cb, rb := splitChunk(b)

		switch {
		case ca == doubleWild:
			// a has `**` here. Either it absorbs the current chunk of b
			// (stay on **), or it stops absorbing (advance past **).
			if ra == "" {
				// `**` at end of a matches anything remaining in b,
				// except verbatim chunks.
				return !hasVerbatim(b)
			}
			if chunkIntersect(ra, b) {
				return true
			}
			if isVerbatim(cb) {
				return false
			}
			// ** absorbs cb and we retry with (a, rb).
			b = rb
		case cb == doubleWild:
			if rb == "" {
				return !hasVerbatim(a)
			}
			if chunkIntersect(a, rb) {
				return true
			}
			if isVerbatim(ca) {
				return false
			}
			a = ra
		case singleChunkIntersect(ca, cb):
			a, b = ra, rb
		default:
			return false
		}
	}
	// Both empty → match. `**` alone still matches an empty tail.
	return (a == "" || a == doubleWild) && (b == "" || b == doubleWild)
}

// singleChunkIntersect reports whether two non-`**` chunks can match the
// same literal chunk value.
func singleChunkIntersect(a, b string) bool {
	if a == b {
		return true
	}
	if isVerbatim(a) || isVerbatim(b) {
		return false
	}
	// `*` matches any non-empty literal; the other side could be `*` too
	// or any literal chunk.
	return a == singleWild || b == singleWild || subWildIntersect(a, b)
}

// subWildIntersect reports whether two chunks that may contain `$*` match
// a common text.
func subWildIntersect(a, b string) bool {
	for {
		// A chunk that starts with `$*` either ends it here or absorbs one
		// character of the other side.
		if rest, ok := strings.CutPrefix(a, subWild); ok {
			if rest == "" || subWildIntersect(rest, b) {
				return true
			}
			if b, ok = strings.CutPrefix(b, subWild); ok {
				// Both sides start with `$*`: end b's instead.
				if b == "" {
					return true
				}
				continue
			}
			if b == "" {
				return false
			}
			b = b[1:]
			continue
		}
		if strings.HasPrefix(b, subWild) {
			a, b = b, a
			continue
		}
		if a == "" || b == "" {
			return a == b
		}
		if a[0] != b[0] {
			return false
		}
		a, b = a[1:], b[1:]
	}
}

// isVerbatim reports whether the first chunk of s is verbatim.
func isVerbatim(s string) bool { return strings.HasPrefix(s, verbatimPrefix) }

// hasVerbatim reports whether any chunk of s is verbatim.
func hasVerbatim(s string) bool {
	return isVerbatim(s) || strings.Contains(s, delimiter+verbatimPrefix)
}

// splitChunk returns (first chunk, rest-after-slash). When there is no
// slash, rest is "".
func splitChunk(s string) (string, string) {
	first, rest, _ := strings.Cut(s, delimiter)
	return first, rest
}
