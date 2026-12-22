// Package keyexpr implements zenoh key-expression validation, canonical-form
// enforcement, and the set relations (intersects, includes) that routers
// use to decide whether a PUSH or a subscriber declaration reach each other.
//
// A key expression is a `/`-separated list of chunks where each chunk is
// either a literal string or one of the wildcards `*` (matches any single
// non-empty chunk) or `**` (matches zero or more chunks). Within a chunk,
// `$*` matches any run of characters, including none, so `sensor$*`
// matches `sensor` and `sensor12`. `#` and `?` are forbidden, and `$` is
// only valid as part of `$*`.
//
// A chunk that starts with `@` is verbatim: no wildcard matches it, only
// the same chunk does. zenoh uses such chunks to keep its own keys, such
// as `@adv/...`, away from subscribers on `**`.
//
// Spec: `repo/zenoh-spec/docs/modules/concepts/pages/key-expressions.adoc`.
package keyexpr
