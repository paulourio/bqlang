package formatter_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
)

// TestFormatKeepsLeadingBOM checks that a leading UTF-8 byte order mark does
// not reach the GoogleSQL parser and survives formatting unchanged.
func TestFormatKeepsLeadingBOM(t *testing.T) {
	t.Parallel()

	const bom = "\xef\xbb\xbf"
	bqf := formatter.NewBigQueryFormatter()

	plain, err := bqf.Format("select   1 as x\n")
	require.NoError(t, err)

	withBOM, err := bqf.Format(bom + "select   1 as x\n")
	require.NoError(t, err)
	assert.Equal(t, bom+plain, withBOM)

	again, err := bqf.Format(withBOM)
	require.NoError(t, err)
	assert.Equal(t, withBOM, again, "formatting is idempotent with a BOM")
}
