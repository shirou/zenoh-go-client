package keyexpr

import "strings"

// Includes reports whether k's key set is a superset of other's — i.e.
// every concrete key matching other also matches k.
//
// Port of zenoh-rust LTRIncluder (io/zenoh-keyexpr/src/key_expr/include.rs):
// left-to-right scan; a `**` on the left can either end absorption (and
// match what's left on the right) or keep absorbing (consume one right
// chunk).
func (k KeyExpr) Includes(other KeyExpr) bool {
	if k.s == other.s {
		return true
	}
	return ltrIncludes(k.s, other.s)
}

func ltrIncludes(left, right string) bool {
	for {
		lchunk, lrest := splitChunk(left)
		lempty := lrest == ""

		if lchunk == doubleWild {
			// `**` can stop absorbing: match whatever is left on the
			// right against the rest of left.
			// It never absorbs a verbatim chunk.
			if lempty && !hasVerbatim(right) || !lempty && ltrIncludes(lrest, right) {
				return true
			}
			if isVerbatim(right) {
				return false
			}
			// Otherwise consume one chunk from the right and try again.
			_, rrest := splitChunk(right)
			if rrest == "" {
				return false
			}
			right = rrest
			continue
		}

		rchunk, rrest := splitChunk(right)
		if rchunk == "" || rchunk == doubleWild {
			// A `**` on the right can match more chunks than any non-`**`
			// on the left — so left cannot include right.
			return false
		}
		if !chunkIncludes(lchunk, rchunk) {
			return false
		}
		rempty := rrest == ""
		if lempty {
			return rempty
		}
		left, right = lrest, rrest
	}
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
	case !strings.Contains(lchunk, subWild):
		return false
	}
	parts := strings.Split(lchunk, subWild)
	rest, ok := strings.CutPrefix(rchunk, parts[0])
	if !ok {
		return false
	}
	rest, ok = strings.CutSuffix(rest, parts[len(parts)-1])
	if !ok {
		return false
	}
	for _, part := range parts[1 : len(parts)-1] {
		if _, rest, ok = strings.Cut(rest, part); !ok {
			return false
		}
	}
	return true
}
