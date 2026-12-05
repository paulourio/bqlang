package rules

import (
	"regexp"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

func TestReviewMinor02CV07DeleteTokenPreservesLineComment(t *testing.T) {
	t.Parallel()

	sql := "SELECT (\n  a -- keep this comment\n) FROM t"
	tokens := syntax.Scan(sql)
	var closeTok syntax.Token
	for _, tok := range tokens {
		if tok.Mode == syntax.ModeSQL && tok.Kind == syntax.TokenPunct && tok.Text(sql) == ")" {
			closeTok = tok

			break
		}
	}
	require.NotZero(t, int(closeTok.End))

	edit := sfaDeleteTokenEdit(tokens, sql, closeTok, false)
	patched := sql[:edit.Start] + edit.NewText + sql[edit.End:]
	assert.Contains(t, patched, "-- keep this comment\n", "newline after line comment must be preserved")
	assert.NotContains(t, patched, "-- keep this comment FROM t", "following SQL must not merge into line comment")
}

func TestReviewMinor08AbbreviateSQLUTF8Safe(t *testing.T) {
	t.Parallel()

	// Multi-byte runes straddling maxLen-3.
	s := "SELECT 'café_日本語_🚀_end'"
	for maxLen := 4; maxLen <= 20; maxLen++ {
		got := abbreviateSQL(s, maxLen)
		assert.True(t, utf8.ValidString(got), "abbreviateSQL(%d) produced invalid UTF-8: %q", maxLen, got)
	}
}

func TestReviewMinor12DefaultDatasetPatternEmptyAndUnderscore(t *testing.T) {
	t.Parallel()

	for _, layers := range [][]string{nil, {}, {""}, {"_"}, {"  ", "_"}} {
		pat := defaultDatasetPattern(layers)
		re, err := regexp.Compile(pat)
		require.NoError(t, err)
		assert.False(t, re.MatchString("sales_orders_"), "pattern %q must not match trailing underscore", pat)
		assert.False(t, re.MatchString("sales_orders_raw"), "pattern %q must not match arbitrary dataset", pat)
	}
}
