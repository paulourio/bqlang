package formatter

import (
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOutputLimit(t *testing.T) {
	t.Parallel()

	// Compressed padding occupies only a few KiB. Check the expanded size
	// before allocating a large result.
	codec := newIndentCodec(string(sentinelLead), 1)
	var encoded strings.Builder
	codec.writeSpaces(&encoded, maxOutputBytes-1)
	require.Equal(t, maxOutputBytes-1, codec.width(encoded.String()))
	checkOutputSize(codec.width(encoded.String()), 1)
	require.PanicsWithValue(t, outputLimitExceeded{}, func() {
		codec.expand(encoded.String() + "xx")
	})

	for _, width := range []int{1, MaxIndentation} {
		state := formatterState{opts: &PrintOptions{Indentation: width}, depth: maxOutputBytes / width}
		require.Equal(t, maxOutputBytes, state.indentSpaces())
		state.depth++
		require.PanicsWithValue(t, outputLimitExceeded{}, state.writeIndent)
		state.depth = math.MaxInt
		require.PanicsWithValue(t, outputLimitExceeded{}, state.writeIndent)
	}
}

func TestFormatOutputLimit(t *testing.T) {
	// One long WHEN operand forces the printer to pad each subsequent
	// arm to align THEN, expanding a small input across the output limit.
	const width = 64 << 10
	const arms = maxOutputBytes / width
	sql := func(n int) string {
		return "SELECT CASE 'x' WHEN '" + strings.Repeat("a", width) + "' THEN 1" + strings.Repeat(" WHEN 'x' THEN 1", n) + " END"
	}
	got, err := Format(sql(arms-2), nil)
	require.NoError(t, err)
	require.Greater(t, len(got), maxOutputBytes-2*width)
	got, err = Format(sql(arms), nil)
	require.ErrorContains(t, err, "output exceeds")
	require.Empty(t, got)
	got, err = Format("SELECT 1", nil)
	require.NoError(t, err)
	require.Equal(t, "SELECT 1\n", got)
}
