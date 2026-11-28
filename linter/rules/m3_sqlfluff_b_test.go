package rules_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter/rules"
)

func parseFlatASTForTest(t *testing.T, stmtSQL string) *sqlir.FlatAST {
	t.Helper()

	require.NoError(t, wasm.Init())
	po, err := wasm.NewParserOptions()
	require.NoError(t, err)

	tokens, mask := syntax.ScanWithFlags(stmtSQL)
	flat, err := wasm.WithLockErr(func() (*sqlir.FlatAST, error) {
		loc, lErr := googlesql.NewParseResumeLocationFromString(stmtSQL)
		if lErr != nil {
			return nil, lErr
		}

		out, pErr := googlesql.ParseNextScriptStatement(loc, po)
		if pErr != nil {
			return nil, pErr
		}

		stmt, sErr := out.Statement()
		if sErr != nil {
			return nil, sErr
		}

		return sqlir.ExtractFlatASTLocked(stmtSQL, stmt, tokens, mask)
	})
	wasm.MaybeNudgeGC()
	require.NoError(t, err)

	return flat
}

func st09Binding(t *testing.T) rules.RuleBinding {
	t.Helper()

	for _, b := range rules.BuiltinRules() {
		if b.Code == "ST09" {
			require.NotNil(t, b.CheckStmt)

			return b
		}
	}

	t.Fatal("ST09 binding not found")

	return rules.RuleBinding{}
}

// TestST09ScalesLinearlyWithJoinCount guards against rebuilding the join
// alias order per ON clause: a chain of n joins (standard or pipe) must cost
// about linear allocations, not quadratic or cubic. Allocation counts do not
// depend on host load. AllocsPerRun forbids parallel tests.
//
//nolint:paralleltest // testing.AllocsPerRun panics in parallel tests.
func TestST09ScalesLinearlyWithJoinCount(t *testing.T) {
	binding := st09Binding(t)
	chains := map[string]func(n int) string{
		"from": func(n int) string {
			var b strings.Builder
			b.WriteString("SELECT COUNT(1) AS z FROM t0")
			for i := 1; i < n; i++ {
				fmt.Fprintf(&b, "\nJOIN t%d ON t%d.a = t%d.a", i, i, i-1)
			}

			return b.String()
		},
		"pipe": func(n int) string {
			var b strings.Builder
			b.WriteString("FROM t0")
			for i := 1; i < n; i++ {
				fmt.Fprintf(&b, "\n|> JOIN t%d ON t%d.a = t%d.a", i, i, i-1)
			}

			return b.String()
		},
	}

	for name, gen := range chains {
		t.Run(name, func(t *testing.T) {
			allocs := func(n int) float64 {
				sql := gen(n)
				flat := parseFlatASTForTest(t, sql)
				findings := 0
				ctx := &rules.StmtContext{
					StmtSQL:     sql,
					FlatAST:     flat,
					CurrentCode: "ST09",
					ReportFn:    func(rules.Finding) { findings++ },
				}

				avg := testing.AllocsPerRun(2, func() { binding.CheckStmt(ctx) })
				assert.Positive(t, findings)

				return avg
			}

			small, large := allocs(100), allocs(400)
			ratio := large / small
			t.Logf("allocs n=100: %.0f, n=400: %.0f, ratio %.2f", small, large, ratio)
			assert.Less(t, ratio, 6.0)
		})
	}
}
