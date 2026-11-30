package foldkey_test

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/foldkey"
)

// setWords mixes words an UpperSet compares packed (eight letters or
// fewer), words it compares byte by byte (longer, or with digits and
// underscores), and words only the map can hold (lower case, non-ASCII,
// empty).
var setWords = []string{
	"SELECT", "IF", "A", "PROPERTY", "DISTINCT", "SAFE_CAST", "ASSERT_ROWS_MODIFIED", "BQL001", "_X", "0",
	"INFORMATION_SCHEMA", "TABLE", "TABLESAMPLE", "STRASSE", "Ä", "ÄB", "lower", "", "@",
}

func setKeys() []string {
	out := append([]string{}, keys...)
	for _, w := range setWords {
		out = append(out, w, strings.ToLower(w), w+"X", "X"+w)
		if w != "" {
			out = append(out, w[:len(w)-1], w[:len(w)-1]+"\x10", w[:len(w)-1]+"\x7f", w[:len(w)-1]+"\xff")
		}
	}

	return append(out, "ıf", "ſelect", "\x10", "\x01F", "s\x05lect", "SELEC\x14", "@", "`", "safe\x7fcast", "propertY")
}

// TestUpperSetMatchesMap checks Lookup against indexing a map of the words
// with strings.ToUpper.
func TestUpperSetMatchesMap(t *testing.T) {
	set := foldkey.NewUpperSet(setWords)
	m := make(map[string]struct{}, len(setWords))
	for _, w := range setWords {
		m[w] = struct{}{}
	}

	check := func(k string) {
		upper := strings.ToUpper(k)
		_, want := m[upper]
		got, ok := set.Lookup(k)
		require.Equal(t, want, ok, "Lookup(%q)", k)
		require.Equal(t, want, set.Has(k), "Has(%q)", k)
		if want {
			require.Equal(t, upper, got, "Lookup(%q)", k)
		} else {
			require.Empty(t, got, "Lookup(%q)", k)
		}
	}

	for _, k := range setKeys() {
		check(k)
	}

	rng := rand.New(rand.NewPCG(1, 2))
	for range 100000 {
		b := []byte(setWords[rng.IntN(len(setWords))])
		for range rng.IntN(3) {
			if len(b) > 0 {
				b[rng.IntN(len(b))] = byte(rng.IntN(256))
			}
		}
		if rng.IntN(2) == 0 {
			for i, c := range b {
				if 'A' <= c && c <= 'Z' && rng.IntN(2) == 0 {
					b[i] = c + 'a' - 'A'
				}
			}
		}
		check(string(b))
	}
}

func TestUpperSetDoesNotAllocateForASCII(t *testing.T) {
	set := foldkey.NewUpperSet(setWords)
	allocs := testing.AllocsPerRun(100, func() {
		_ = set.Has("select")
		_ = set.Has("Assert_Rows_Modified")
		_ = set.Has("missing")
		_ = set.Has("a_much_longer_identifier_than_any_word")
	})
	assert.Zero(t, allocs)
}

func FuzzUpperSetMatchesMap(f *testing.F) {
	for _, k := range setKeys() {
		f.Add(k)
	}

	set := foldkey.NewUpperSet(setWords)
	m := make(map[string]struct{}, len(setWords))
	for _, w := range setWords {
		m[w] = struct{}{}
	}

	f.Fuzz(func(t *testing.T, k string) {
		_, want := m[strings.ToUpper(k)]
		require.Equal(t, want, set.Has(k), "Has(%q)", k)
	})
}
