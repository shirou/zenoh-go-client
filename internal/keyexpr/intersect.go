package keyexpr

import "strings"

// Intersects reports whether the two key expressions share at least one
// concrete key in common.
func (k KeyExpr) Intersects(other KeyExpr) bool {
	// Most subscribers do not match a given key, and most of those differ
	// from it in a literal chunk before any wildcard.
	if k.s == other.s {
		return true
	}
	if literalsDiffer(k.s, other.s) {
		return false
	}
	switch {
	case !strings.Contains(other.s, doubleWild):
		return matchChunks(k.s, other.s, singleChunkIntersect)
	case !strings.Contains(k.s, doubleWild):
		return matchChunks(other.s, k.s, singleChunkIntersect)
	}
	return intersectChunks(strings.Split(k.s, delimiter), strings.Split(other.s, delimiter))
}

// literalsDiffer reports whether a and b differ in a chunk that has no
// wildcard in either and comes before every wildcard of both. They have no
// common key then. If it returns false they still may have none.
func literalsDiffer(a, b string) bool {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		if a[i] == '*' {
			return false
		}
		i++
	}
	// The chunks that contain position i start alike. If both end there, a
	// whole key is the start of the other, which can go on with `**`.
	if chunkEndsAt(a, i) && chunkEndsAt(b, i) {
		return false
	}
	return !wildInChunk(a[i:]) && !wildInChunk(b[i:])
}

// chunkEndsAt reports whether a chunk of s ends before position i.
func chunkEndsAt(s string, i int) bool { return i == len(s) || s[i] == '/' }

// wildInChunk reports whether the first chunk of s has a wildcard. Chunks
// are short, so a loop is faster than two calls of strings.IndexByte.
func wildInChunk(s string) bool {
	for i := range len(s) {
		switch s[i] {
		case '*':
			return true
		case '/':
			return false
		}
	}
	return false
}

// intersectChunks reports whether a and b, which can both contain `**`,
// match a common key. It takes time proportional to len(a)*len(b).
func intersectChunks(a, b []string) bool {
	// reach[j] says that the chunks of a seen so far and b[:j] match a
	// common key.
	reach := make([]bool, len(b)+1)
	reach[0] = true
	for j, cb := range b {
		reach[j+1] = reach[j] && cb == doubleWild
	}
	for _, ca := range a {
		before := reach[0] // reach[j] without ca
		reach[0] = before && ca == doubleWild
		possible := reach[0]
		for j, cb := range b {
			withoutCA := reach[j+1]
			switch {
			case ca == doubleWild:
				reach[j+1] = withoutCA || reach[j] && !isVerbatim(cb)
			case cb == doubleWild:
				reach[j+1] = reach[j] || withoutCA && !isVerbatim(ca)
			default:
				reach[j+1] = before && singleChunkIntersect(ca, cb)
			}
			before = withoutCA
			possible = possible || reach[j+1]
		}
		if !possible {
			return false
		}
	}
	return reach[len(b)]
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
	if !strings.Contains(a, subWild) {
		return chunkIncludes(b, a)
	}
	if !strings.Contains(b, subWild) {
		return chunkIncludes(a, b)
	}
	// Each side can absorb what the other has between its first and last
	// `$*`, so only the text before and after those can conflict.
	aStart, bStart := a[:strings.Index(a, subWild)], b[:strings.Index(b, subWild)]
	aEnd, bEnd := a[strings.LastIndex(a, subWild)+len(subWild):], b[strings.LastIndex(b, subWild)+len(subWild):]
	return (strings.HasPrefix(aStart, bStart) || strings.HasPrefix(bStart, aStart)) &&
		(strings.HasSuffix(aEnd, bEnd) || strings.HasSuffix(bEnd, aEnd))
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
