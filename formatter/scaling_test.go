package formatter_test

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/benchdata"
)

// assertLinearAllocs asserts that formatting allocations grow about linearly
// with nesting depth: doubling the depth from 75 to 150 must stay below a
// 2.5x allocation ratio (linear growth is about 2x; quadratic about 4x).
func assertLinearAllocs(t *testing.T, gen func(depth int) string) {
	t.Helper()

	bqf := formatter.NewBigQueryFormatter()
	measure := func(depth int) float64 {
		src := gen(depth)
		_, err := bqf.Format(src)
		require.NoError(t, err)

		return testing.AllocsPerRun(3, func() { _, _ = bqf.Format(src) })
	}

	small, large := measure(75), measure(150)
	ratio := large / small
	t.Logf("allocs depth75=%.0f depth150=%.0f ratio=%.2f", small, large, ratio)
	assert.Less(t, ratio, 2.5, "linear growth is about 2x for 2x depth; quadratic is about 4x")
}

// TestFormatScalesWithCallNesting asserts formatting allocations grow about
// linearly with call-pyramid depth. Without the isSimpleFunctionCall memo,
// every nesting level re-walked the chain below it, so doubling the depth
// multiplied allocations by about 3.6.
func TestFormatScalesWithCallNesting(t *testing.T) {
	assertLinearAllocs(t, benchdata.DeepNesting)
}

// nestedSelect returns "SELECT <open>^depth <leaf> <close>^depth AS c FROM t".
func nestedSelect(open, leaf, closing string) func(depth int) string {
	return func(depth int) string {
		return "SELECT " + strings.Repeat(open, depth) + leaf + strings.Repeat(closing, depth) + " AS c FROM t\n"
	}
}

// TestFormatScalesWithExpressionNesting covers nested CASE expressions,
// scalar subqueries, and parenthesized AND/OR. Every nesting level realigns
// the text of its whole subtree; with text/tabwriter, which allocates per
// line, doubling the depth multiplied allocations by 2.6 to 3.2 here, and by
// 3.2 to 3.5 from depth 160 to 320. Each AND/OR level also walked all its
// AND/OR ancestors to find an enclosing WHERE or ON clause (ratio 3.3).
func TestFormatScalesWithExpressionNesting(t *testing.T) {
	cases := map[string]func(int) string{
		"searched case in else": nestedSelect("CASE WHEN x = 1 THEN 1 ELSE ", "0", " END"),
		"searched case in then": nestedSelect("CASE WHEN x = 1 THEN ", "0", " ELSE 1 END"),
		"simple case":           nestedSelect("CASE x WHEN 1 THEN ", "0", " END"),
		"scalar subquery":       nestedSelect("(SELECT ", "1", ")"),
		"array literal":         nestedSelect("[1, ", "0", "]"),
		"parenthesized and/or":  nestedSelect("(a AND (b OR ", "c", "))"),
	}
	for name, gen := range cases {
		t.Run(name, func(t *testing.T) {
			assertLinearAllocs(t, gen)
		})
	}
}

// bytesPerOutputByte returns the bytes Format allocates per byte of output.
func bytesPerOutputByte(t *testing.T, bqf *formatter.SQLFormatter, src string) float64 {
	t.Helper()

	out, err := bqf.Format(src)
	require.NoError(t, err)

	const runs = 3

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)

	for range runs {
		_, _ = bqf.Format(src)
	}

	runtime.ReadMemStats(&after)

	return float64(after.TotalAlloc-before.TotalAlloc) / runs / float64(len(out))
}

// TestFormatBytesScaleWithOutput asserts that the bytes Format allocates
// grow in proportion to its output on deep nesting. Each level indents the
// lines below it, so the output grows with the square of the depth. When
// every level copied its subtree's indentation as real spaces, allocations
// grew with the cube, and doubling the depth from 80 to 160 raised the bytes
// allocated per output byte by 1.76x to 1.84x.
func TestFormatBytesScaleWithOutput(t *testing.T) {
	cases := map[string]func(int) string{
		"searched case":   nestedSelect("CASE WHEN x = 1 THEN 1 ELSE ", "0", " END"),
		"scalar subquery": nestedSelect("(SELECT ", "1", ")"),
		"array literal":   nestedSelect("[1, ", "0", "]"),
	}
	for name, gen := range cases {
		t.Run(name, func(t *testing.T) {
			bqf := formatter.NewBigQueryFormatter()
			small := bytesPerOutputByte(t, bqf, gen(80))
			large := bytesPerOutputByte(t, bqf, gen(160))
			ratio := large / small
			t.Logf("bytes per output byte: depth80=%.0f depth160=%.0f ratio=%.2f", small, large, ratio)
			assert.Less(t, ratio, 1.25, "allocations proportional to output keep the ratio near 1")
		})
	}
}
