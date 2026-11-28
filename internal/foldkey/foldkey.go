// Package foldkey looks up case-folded keys in string-keyed maps without
// allocating the folded key.
//
// Linter rules and the formatter resolve keywords, function names, and
// rule codes in maps keyed by their lower- or upper-case form. Calling
// strings.ToLower or strings.ToUpper on every lookup allocates whenever the
// key is not already folded, once per AST node or finding. Lower and Upper
// fold short ASCII keys into a stack buffer instead and fall back to the
// strings functions otherwise, so they return exactly what
// m[strings.ToLower(key)] and m[strings.ToUpper(key)] return.
package foldkey

import (
	"strings"
	"unicode/utf8"
)

// maxStackKey is the longest key folded in a stack buffer.
const maxStackKey = 64

// Lower returns m[strings.ToLower(key)].
func Lower[V any](m map[string]V, key string) (V, bool) {
	return lookup(m, key, 'A', 'Z', strings.ToLower)
}

// Upper returns m[strings.ToUpper(key)].
func Upper[V any](m map[string]V, key string) (V, bool) {
	return lookup(m, key, 'a', 'z', strings.ToUpper)
}

func lookup[V any](m map[string]V, key string, lo, hi byte, fold func(string) string) (V, bool) {
	if len(key) > maxStackKey {
		v, ok := m[fold(key)]

		return v, ok
	}

	var buf [maxStackKey]byte
	changed := false
	for i := range len(key) {
		c := key[i]
		if c >= utf8.RuneSelf {
			v, ok := m[fold(key)]

			return v, ok
		}

		if lo <= c && c <= hi {
			c ^= 'a' - 'A' // flip the ASCII case bit
			changed = true
		}

		buf[i] = c
	}

	if !changed {
		v, ok := m[key]

		return v, ok
	}

	v, ok := m[string(buf[:len(key)])]

	return v, ok
}
