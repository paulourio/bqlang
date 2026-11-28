package linter_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/benchdata"
	"github.com/paulourio/bqlang/linter"
)

// TestCheckJinjaBranchesScaleLinearly guards against per-branch reprojection
// and reparsing of large templated statements. Quadrupling the number of
// {% if %}/{% else %} blocks in one SELECT must grow allocations about
// fourfold (linear), not sixteenfold (quadratic). Allocation counts do not
// depend on host load.
func TestCheckJinjaBranchesScaleLinearly(t *testing.T) {
	if testing.Short() {
		t.Skip("parses large templates")
	}

	l, err := linter.New(linter.WithResolve(bqconfig.ResolveModeFalse))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	allocs := func(n int) float64 {
		src := benchdata.JinjaHeavy(n)
		opts := linter.CheckOptions{Filename: "model.sql.j2"}

		return testing.AllocsPerRun(3, func() {
			_, err := l.Check(t.Context(), src, opts)
			require.NoError(t, err)
		})
	}

	small, large := allocs(50), allocs(200)
	ratio := large / small
	t.Logf("allocs n=50: %.0f, n=200: %.0f, ratio %.2f", small, large, ratio)
	assert.Less(t, ratio, 6.0)
}
