package syntax_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/syntax"
)

func TestUnescapeGoogleSQLNewlineNormalizationAndUTF8(t *testing.T) {
	t.Parallel()

	t.Run("normalizes raw CR and CRLF to LF", func(t *testing.T) {
		t.Parallel()

		// Without backslashes (fast path must not skip \r normalization).
		got, ok := syntax.UnescapeGoogleSQL("a\r\nb\rc\n")
		require.True(t, ok)
		assert.Equal(t, "a\nb\nc\n", got)

		// With backslashes: raw \r\n becomes \n, while escaped \r stays \r.
		got, ok = syntax.UnescapeGoogleSQL("a\r\n\\rb\r\\tc")
		require.True(t, ok)
		assert.Equal(t, "a\n\rb\n\tc", got)

		// Bytes literal also normalizes raw \r/\r\n to \n.
		got, ok = syntax.UnescapeGoogleSQLBytes("a\r\nb\r\\r")
		require.True(t, ok)
		assert.Equal(t, "a\nb\n\r", got)
	})

	t.Run("rejects invalid UTF-8 in non-bytes literals", func(t *testing.T) {
		t.Parallel()

		invalid := "bad\xffutf8"
		_, ok := syntax.UnescapeGoogleSQL(invalid)
		assert.False(t, ok)

		_, ok = syntax.UnescapeGoogleSQL("bad\\n\xfeutf8")
		assert.False(t, ok)

		// Bytes literals permit arbitrary non-UTF-8 bytes.
		got, ok := syntax.UnescapeGoogleSQLBytes(invalid)
		require.True(t, ok)
		assert.Equal(t, invalid, got)
	})
}

func TestQuoteBacktickAndQuoteIdentIfNeeded(t *testing.T) {
	t.Parallel()

	t.Run("QuoteBacktick round-trips escapes and control bytes", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			ident string
			want  string
		}{
			{ident: "plain", want: "`plain`"},
			{ident: `a\n`, want: "`a\\\\n`"},
			{ident: "a\nb", want: "`a\\nb`"},
			{ident: "a\rb", want: "`a\\rb`"},
			{ident: "a\tb", want: "`a\\tb`"},
			{ident: "a`b", want: "`a\\`b`"},
			{ident: "a\\`b", want: "`a\\\\\\`b`"},
			{ident: "a\x00b\x1fc\x7fd", want: "`a\\x00b\\x1fc\\x7fd`"},
			{ident: "café", want: "`café`"},
		}

		for _, tc := range cases {
			quoted := syntax.QuoteBacktick(tc.ident)
			assert.Equal(t, tc.want, quoted, "ident=%q", tc.ident)

			decoded, ok := syntax.UnquoteBacktick(quoted)
			require.True(t, ok, "quoted=%q", quoted)
			assert.Equal(t, tc.ident, decoded, "round-trip ident=%q", tc.ident)
		}
	})

	t.Run("QuoteIdentIfNeeded handles simple, reserved, niladic, and escaped identifiers", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, "user_id", syntax.QuoteIdentIfNeeded("user_id"))
		assert.Equal(t, "_col1", syntax.QuoteIdentIfNeeded("_col1"))
		assert.Equal(t, "date", syntax.QuoteIdentIfNeeded("date"))
		assert.Equal(t, "`select`", syntax.QuoteIdentIfNeeded("select"))
		assert.Equal(t, "`SELECT`", syntax.QuoteIdentIfNeeded("SELECT"))
		assert.Equal(t, "`qualify`", syntax.QuoteIdentIfNeeded("qualify"))
		assert.Equal(t, "`current_date`", syntax.QuoteIdentIfNeeded("current_date"))
		assert.Equal(t, "`SESSION_USER`", syntax.QuoteIdentIfNeeded("SESSION_USER"))
		assert.Equal(t, "`1abc`", syntax.QuoteIdentIfNeeded("1abc"))
		assert.Equal(t, "`a-b`", syntax.QuoteIdentIfNeeded("a-b"))
		assert.Equal(t, "`a\\\\n`", syntax.QuoteIdentIfNeeded(`a\n`))
	})
}
