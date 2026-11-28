package sqlir_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

// lookupCTEByScopeWalk is the reference LookupCTE: walk fromNode's
// ancestors outward and scan each scope's CTEs from the last definition.
func lookupCTEByScopeWalk(a *sqlir.FlatAST, name string, fromNode uint32) (sqlir.CTEEntry, bool) {
	ctes := a.Scope().CTEs()
	target := strings.ToLower(name)
	for cur := fromNode; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		for _, e := range slices.Backward(ctes) {
			if e.ScopeNode != cur || e.LowerName != target {
				continue
			}

			visible := fromNode >= e.EntryNode || !a.Contains(e.WithClauseNode, fromNode)
			if e.QueryNode != sqlir.InvalidNode && (fromNode == e.QueryNode || a.Contains(e.QueryNode, fromNode)) {
				visible = e.IsRecursive
			}

			if visible {
				return e, true
			}
		}
	}

	return sqlir.CTEEntry{}, false
}

// TestLookupCTEMatchesScopeWalk checks the per-name CTE index against the
// ancestor walk it replaced, from every node, for every CTE name of every
// statement in the formatter corpus, the linter rule fixtures, and
// shadowing cases.
func TestLookupCTEMatchesScopeWalk(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())

	sources := []string{
		`WITH a AS (SELECT 1 AS x), b AS (SELECT x FROM a), a2 AS (SELECT * FROM b) SELECT * FROM a2, A`,
		`WITH a AS (SELECT 1 AS x) SELECT * FROM (WITH a AS (SELECT 2 AS x), b AS (SELECT * FROM a) SELECT * FROM b, a) AS s, a`,
		`WITH a AS (SELECT 1 AS x) SELECT (WITH a AS (SELECT * FROM a) SELECT COUNT(*) FROM a) FROM a`,
		`WITH RECURSIVE r AS (SELECT 1 AS n UNION ALL SELECT n + 1 FROM r WHERE n < 3), s AS (SELECT * FROM r) SELECT * FROM s JOIN r USING (n)`,
		`WITH a AS (SELECT * FROM a) SELECT * FROM a`,
		`INSERT INTO t WITH a AS (SELECT 1 AS x), a AS (SELECT 2 AS x) SELECT * FROM a`,
		`CREATE TABLE t AS WITH c0 AS (SELECT 1 AS x), c1 AS (SELECT * FROM c0), c2 AS (SELECT * FROM c1 JOIN c0 USING (x)) SELECT * FROM c2`,
	}
	sources = append(sources, corpusInputs(t, filepath.Join("..", "..", "formatter", "testdata", "*.toml"))...)
	sources = append(sources, corpusInputs(t, filepath.Join("..", "..", "linter", "testdata", "rules", "*.toml"))...)

	po := bqlang.DefaultParserOptions()
	stmts, lookups := 0, 0
	for _, src := range sources {
		proj := syntax.ProjectSQL(src, syntax.Scan(src))
		projTokens, _ := syntax.ScanWithFlags(proj.SQL)
		for _, sp := range syntax.SplitStatements(proj.SQL, projTokens) {
			stmtSQL := proj.SQL[sp.Start:sp.End]
			if strings.TrimSpace(stmtSQL) == "" {
				continue
			}

			stmt, err := parseSingleStatementForTest(stmtSQL, po)
			if err != nil {
				continue
			}

			tokens, mask := syntax.ScanWithFlags(stmtSQL)
			flat, err := sqlir.ExtractFlatAST(stmtSQL, stmt, tokens, mask)
			require.NoError(t, err)

			ctes := flat.Scope().CTEs()
			if len(ctes) == 0 {
				continue
			}

			stmts++
			names := []string{"no_such_cte"}
			for _, c := range ctes {
				names = append(names, c.Name, strings.ToUpper(c.Name))
			}

			for id := range uint32(flat.NodeCount()) {
				for _, name := range names {
					want, wantOK := lookupCTEByScopeWalk(flat, name, id)
					got, gotOK := flat.Scope().LookupCTE(name, id)
					require.Equal(t, wantOK, gotOK, "%q from node %d in:\n%s", name, id, stmtSQL)
					require.Equal(t, want, got, "%q from node %d in:\n%s", name, id, stmtSQL)
					lookups++
				}
			}
		}
	}

	assert.Greater(t, stmts, 50)
	t.Logf("compared %d lookups over %d statements with CTEs", lookups, stmts)
}

// corpusInputs returns the input and formatted SQL of every case in the
// TOML corpus files matching pattern.
func corpusInputs(t *testing.T, pattern string) []string {
	t.Helper()

	files, err := filepath.Glob(pattern)
	require.NoError(t, err)
	require.NotEmpty(t, files, pattern)

	var out []string
	for _, path := range files {
		data, err := os.ReadFile(path)
		require.NoError(t, err)

		var tf corpusTOMLFile
		require.NoError(t, toml.Unmarshal(data, &tf), path)

		for _, c := range tf.Cases {
			out = append(out, c.Input, c.Formatted)
		}
	}

	return out
}
