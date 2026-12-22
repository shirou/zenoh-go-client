package keyexpr

import "strings"

// Includes reports whether k's key set is a superset of other's — i.e.
// every concrete key matching other also matches k.
func (k KeyExpr) Includes(other KeyExpr) bool {
	if k.s == other.s {
		return true
	}
	return matchChunks(k.s, other.s, func(l, r string) bool {
		// A `**` on the right can match more chunks than any non-`**` on
		// the left.
		return r != doubleWild && chunkIncludes(l, r)
	})
}

// matchChunks reports whether the chunks of pattern match those of s, where
// a `**` in pattern absorbs any number of chunks but no verbatim one, and
// match decides about every other pair of chunks. A `**` in s is not
// special.
//
// Only the last `**` seen is ever extended. Extending an earlier one cannot
// help, as the last one can absorb whatever that would skip; it could not
// skip a verbatim chunk either. Keys come from the network, and trying every
// length for every `**` would be exponential.
func matchChunks(pattern, s string, match func(p, c string) bool) bool {
	// afterWild is what follows the last `**`. retry is the part of s that
	// afterWild was last tried on.
	var afterWild, retry string
	for s != "" {
		p, prest := splitChunk(pattern)
		c, srest := splitChunk(s)
		switch {
		case p == doubleWild:
			if prest == "" {
				return !hasVerbatim(s)
			}
			pattern, afterWild, retry = prest, prest, s
		case p != "" && match(p, c):
			pattern, s = prest, srest
		case afterWild == "" || isVerbatim(retry):
			return false
		default:
			_, retry = splitChunk(retry)
			pattern, s = afterWild, retry
		}
	}
	return pattern == "" || pattern == doubleWild
}

// chunkIncludes reports whether a non-`**` left chunk includes the
// right chunk. `*` includes everything but a verbatim chunk; a chunk with
// `$*` includes what its literal parts match in order; a literal only
// includes itself.
func chunkIncludes(lchunk, rchunk string) bool {
	switch {
	case lchunk == rchunk:
		return true
	case isVerbatim(lchunk) || isVerbatim(rchunk):
		return false
	case lchunk == singleWild:
		return true
	}
	start, left, ok := strings.Cut(lchunk, subWild)
	if !ok {
		return false
	}
	rest, ok := strings.CutPrefix(rchunk, start)
	for ok {
		part, next, more := strings.Cut(left, subWild)
		if !more {
			return strings.HasSuffix(rest, part)
		}
		_, rest, ok = strings.Cut(rest, part)
		left = next
	}
	return false
}
