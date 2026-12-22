package keyexpr

import "strings"

// StripPrefix returns the part of the key expression ke below prefix, which
// is canonical and has no wildcards. The part is canonical if ke is. ok is
// false when no key below prefix matches ke. Wildcards in ke can match
// chunks of prefix; a "**" that does so also stays in the result, as it can
// match further chunks.
//
// Where several results are possible the longest is returned, as
// zenoh-rust's strip_nonwild_prefix does.
func StripPrefix(ke, prefix string) (rest string, ok bool) {
	if rest, ok := strings.CutPrefix(ke, prefix); ok && len(rest) > 1 && rest[0] == '/' {
		return rest[1:], true
	}
	if !strings.Contains(ke, "*") {
		return "", false
	}
	// What makes ke invalid may be in the part that is removed.
	if _, err := New(ke); err != nil {
		return "", false
	}
	chunks, ok := stripChunks(strings.Split(ke, "/"), strings.Split(prefix, "/"))
	return strings.Join(chunks, "/"), ok
}

// stripChunks walks ke while tracking which parts of prefix the chunks so
// far can match, rather than trying each length for a "**": keys come from
// the network, and several "**" would make that exponential.
func stripChunks(ke, prefix []string) ([]string, bool) {
	// matched[n] says that the chunks before ke[i] can match prefix[:n].
	matched := make([]bool, len(prefix)+1)
	matched[0] = true
	for i, chunk := range ke {
		if chunk == "**" {
			for n, p := range prefix {
				if matched[n] && !isVerbatim(p) {
					matched[n+1] = true
				}
			}
		}
		if matched[len(prefix)] {
			return ke[i:], true
		}
		if chunk != "**" {
			for n := len(prefix); n > 0; n-- {
				matched[n] = matched[n-1] && chunkIncludes(chunk, prefix[n-1])
			}
			matched[0] = false
		}
	}
	return nil, false
}
