package analysis

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/jinjacorpus"
	"github.com/paulourio/bqlang/linter"
)

// TestLintBranchHandoffMatchesLinterParse lints every Jinja corpus document
// twice: with the secondary branches the engine parsed, and with Branches
// left nil so the linter parses them itself, as it did before the handoff.
// The findings must be identical. The test also requires findings inside
// branch bodies, so it cannot pass with the branches silently dropped.
func TestLintBranchHandoffMatchesLinterParse(t *testing.T) {
	eng := newBranchTestEngine(t)
	l, err := eng.lintEngine()
	require.NoError(t, err)

	cases := jinjacorpus.Curated()
	cases = append(cases, jinjacorpus.Random(2, 120)...)
	// Past the branch split budget: both paths must carry the notice.
	cases = append(cases, jinjacorpus.Case{Name: "past_budget", SQL: jinjacorpus.Heavy(200, budgetIndices(200)...)})

	inBranch, notices := 0, 0
	for i, c := range cases {
		uri := fmt.Sprintf("file:///handoff_%d.sql.j2", i)
		eng.OpenDocument(uri, c.SQL, 1, nil)
		_, snap, err := eng.ensureSnapshot(uri)
		require.NoError(t, err)

		input := preparedInputFor(snap)
		if len(snap.Projected.Branches) > 0 {
			require.NotNil(t, input.Branches, "%s: engine did not hand over its branches", c.Name)
		}

		handed, err := l.CheckPrepared(t.Context(), input)
		require.NoError(t, err)

		input.Branches = nil
		self, err := l.CheckPrepared(t.Context(), input)
		require.NoError(t, err)

		require.Equal(t, self, handed, c.Name)
		inBranch += countInBranchBodies(handed, snap)
		for _, d := range handed {
			if strings.Contains(d.Message, "checked only in part") {
				notices++
			}
		}
		eng.CloseDocument(uri)
	}

	t.Logf("documents=%d findings inside branch bodies=%d notices=%d", len(cases), inBranch, notices)
	require.Greater(t, inBranch, 50)
	require.Equal(t, 1, notices, "the past-budget document must carry one budget notice")
}

func budgetIndices(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}

	return out
}

func countInBranchBodies(diags []linter.Diagnostic, snap *DocumentSnapshot) int {
	n := 0
	for _, d := range diags {
		for _, br := range snap.Projected.Branches {
			if d.Start >= br.BodyStart && d.End <= br.BodyEnd {
				n++

				break
			}
		}
	}

	return n
}
