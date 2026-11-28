package foldkey_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/paulourio/bqlang/internal/foldkey"
)

var keys = []string{
	"", "a", "A", "select", "SELECT", "SeLeCt", "ifnull", "IFNULL", "safe.round", "SAFE.Round",
	"bql001", "BQL001", "  bql001", "_x9", "Ä", "ä", "straße", "STRASSE", "ſelect", "K", "ǅ",
	"\xff", strings.Repeat("a", 64), strings.Repeat("A", 64), strings.Repeat("A", 65), strings.Repeat("ä", 40),
}

// TestLowerUpperMatchStrings checks Lower and Upper against indexing with
// strings.ToLower and strings.ToUpper, including non-ASCII, invalid UTF-8,
// and keys longer than the stack buffer.
func TestLowerUpperMatchStrings(t *testing.T) {
	m := make(map[string]int)
	for i, k := range keys {
		m[k] = i
		m[strings.ToLower(k)] = 1000 + i
		m[strings.ToUpper(k)] = 2000 + i
	}

	for _, k := range append(keys, "missing", "MISSING") {
		want, wantOK := m[strings.ToLower(k)]
		got, gotOK := foldkey.Lower(m, k)
		assert.Equal(t, wantOK, gotOK, "Lower(%q)", k)
		assert.Equal(t, want, got, "Lower(%q)", k)

		want, wantOK = m[strings.ToUpper(k)]
		got, gotOK = foldkey.Upper(m, k)
		assert.Equal(t, wantOK, gotOK, "Upper(%q)", k)
		assert.Equal(t, want, got, "Upper(%q)", k)
	}
}

func TestLowerUpperDoNotAllocateForShortASCII(t *testing.T) {
	m := map[string]struct{}{"coalesce": {}, "IFNULL": {}}
	allocs := testing.AllocsPerRun(100, func() {
		_, _ = foldkey.Lower(m, "COALESCE")
		_, _ = foldkey.Lower(m, "CoAlEsCe")
		_, _ = foldkey.Upper(m, "ifnull")
		_, _ = foldkey.Upper(m, "IFNULL")
	})
	assert.Zero(t, allocs)
}
