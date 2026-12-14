package formatter

import (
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

	state := formatterState{opts: &PrintOptions{Indentation: MaxIndentation}, depth: maxOutputBytes / MaxIndentation}
	require.Equal(t, maxOutputBytes, state.indentSpaces())
	state.depth++
	require.PanicsWithValue(t, outputLimitExceeded{}, state.writeIndent)
}
