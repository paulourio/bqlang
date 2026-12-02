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
