package formatter_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/benchdata"
)

// TestFormatScalesWithCallNesting asserts formatting allocations grow about
// linearly with call-pyramid depth. Without the isSimpleFunctionCall memo,
// every nesting level re-walked the chain below it, so doubling the depth
// multiplied allocations by about 3.6.
func TestFormatScalesWithCallNesting(t *testing.T) {
	bqf := formatter.NewBigQueryFormatter()
	measure := func(depth int) float64 {
		src := benchdata.DeepNesting(depth)
		_, err := bqf.Format(src)
		require.NoError(t, err)

		return testing.AllocsPerRun(3, func() { _, _ = bqf.Format(src) })
	}

	small, large := measure(75), measure(150)
	ratio := large / small
	t.Logf("allocs depth75=%.0f depth150=%.0f ratio=%.2f", small, large, ratio)
	assert.Less(t, ratio, 2.8, "linear growth is about 2x for 2x depth; quadratic is about 4x")
}
