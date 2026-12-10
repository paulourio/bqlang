package sqlir_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/internal/benchdata"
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

			if fromNode < e.WithClauseNode {
				continue
			}

			visible := e.IsRecursive || fromNode >= e.EntryNode || !a.Contains(e.WithClauseNode, fromNode)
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

	asts := corpusFlatASTs(t,
		`WITH a AS (SELECT 1 AS x), b AS (SELECT x FROM a), a2 AS (SELECT x FROM b) SELECT x FROM a2, A`,
		`WITH a AS (SELECT 1 AS x) SELECT x FROM (WITH a AS (SELECT 2 AS x), b AS (SELECT x FROM a) SELECT x FROM b, a) AS s, a`,
		`WITH a AS (SELECT 1 AS x) SELECT (WITH a AS (SELECT x FROM a) SELECT COUNT(*) FROM a) FROM a`,
		`WITH RECURSIVE r AS (SELECT 1 AS n UNION ALL SELECT n + 1 FROM r WHERE n < 3), s AS (SELECT n FROM r) SELECT n FROM s JOIN r USING (n)`,
		`WITH a AS (SELECT x FROM a) SELECT x FROM a`,
		`INSERT INTO t WITH a AS (SELECT 1 AS x), a AS (SELECT 2 AS x) SELECT x FROM a`,
		`CREATE TABLE t AS WITH c0 AS (SELECT 1 AS x), c1 AS (SELECT x FROM c0), c2 AS (SELECT x FROM c1 JOIN c0 USING (x)) SELECT x FROM c2`,
	)

	stmts, lookups := 0, 0
	for _, flat := range asts {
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
				require.Equal(t, wantOK, gotOK, "%q from node %d in:\n%s", name, id, flat.SQL)
				require.Equal(t, want, got, "%q from node %d in:\n%s", name, id, flat.SQL)
				lookups++
			}
		}
	}

	assert.Greater(t, stmts, 50)
	t.Logf("compared %d lookups over %d statements with CTEs", lookups, stmts)
}

// TestSinglePathPartMatchesPathParts checks SinglePathPart and
// PathPartCount against PathParts on every node of the corpus, and that
// neither allocates.
func TestSinglePathPartMatchesPathParts(t *testing.T) {
	single, multi := 0, 0
	for _, flat := range corpusFlatASTs(t, "SELECT `a`.b.`c d`, x, `y`, SAFE.ROUND(1), F(2) FROM t") {
		for id := range uint32(flat.NodeCount()) {
			parts := flat.PathParts(id)
			part, ok := flat.SinglePathPart(id)
			require.Equal(t, len(parts) == 1, ok, "node %d in:\n%s", id, flat.SQL)
			require.Equal(t, len(parts), flat.PathPartCount(id), "node %d in:\n%s", id, flat.SQL)
			if ok {
				require.Equal(t, parts[0], part)
				single++
			} else {
				require.Empty(t, part)
				if len(parts) > 1 {
					multi++
				}
			}
		}
	}

	assert.Greater(t, single, 1000)
	assert.Greater(t, multi, 100)

	flat := corpusFlatASTs(t, "SELECT SAFE.ROUND(x) FROM t")[0]
	allocs := testing.AllocsPerRun(10, func() {
		for id := range uint32(flat.NodeCount()) {
			_, _ = flat.SinglePathPart(id)
			_ = flat.PathPartCount(id)
		}
	})
	assert.Zero(t, allocs)
}

// TestScopePartsMatchPathParts checks that the arena-backed Parts of every
// scope entry equal PathParts of its path node (or the single identifier
// of a bare column), and that appending to one entry's Parts never
// overwrites another's.
func TestScopePartsMatchPathParts(t *testing.T) {
	t.Parallel()

	entries := 0
	for _, flat := range corpusFlatASTs(t) {
		sc := flat.Scope()
		check := func(node uint32, parts []string) {
			t.Helper()

			want := flat.PathParts(node)
			if flat.Kind(node) != googlesql.ASTNodeKindAstPathExpression {
				want = []string{flat.Payload(node)}
				if want[0] == "" {
					want[0] = flat.Text(node)
				}
			}

			require.Equal(t, want, parts, "node %d in:\n%s", node, flat.SQL)
			require.Equal(t, len(parts), cap(parts), "node %d in:\n%s", node, flat.SQL)
			entries++
		}

		for _, r := range sc.TableRefs() {
			check(r.PathNode, r.Parts)
		}

		for _, r := range sc.TempTables() {
			check(r.PathNode, r.Parts)
		}

		for id := range uint32(flat.NodeCount()) {
			for _, r := range sc.ColumnRefs(id) {
				check(r.Node, r.Parts)
			}

			for _, r := range sc.FromTables(id) {
				if len(r.Parts) > 0 {
					check(r.PathNode, r.Parts)
				}
			}
		}
	}

	assert.Greater(t, entries, 5000)
}

// corpusFlatASTs parses extra and every statement of the formatter corpus
// and the linter rule fixtures, skipping statements that do not parse.
func corpusFlatASTs(t *testing.T, extra ...string) []*sqlir.FlatAST {
	t.Helper()

	sources := slices.Clone(extra)
	sources = append(sources, corpusInputs(t, filepath.Join("..", "..", "formatter", "testdata", "*.toml"))...)
	sources = append(sources, corpusInputs(t, filepath.Join("..", "..", "linter", "testdata", "rules", "*.toml"))...)

	return parseFlatASTs(t, sources...)
}

// parseFlatASTs parses every statement of sources, skipping statements
// that do not parse.
func parseFlatASTs(t *testing.T, sources ...string) []*sqlir.FlatAST {
	t.Helper()

	require.NoError(t, wasm.Init())

	po := bqlang.DefaultParserOptions()
	var out []*sqlir.FlatAST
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

			out = append(out, flat)
		}
	}

	return out
}

// TestScopeIndexAllocations pins the allocation count of building the
// scope index of the typical benchmark model. It was 97 when every path
// allocated its own Parts slice; the part arena brings it to 71.
func TestScopeIndexAllocations(t *testing.T) {
	flat := parseFlatASTs(t, benchdata.Typical())[0]
	allocs := testing.AllocsPerRun(10, func() {
		fresh := &sqlir.FlatAST{
			SQL: flat.SQL, Nodes: flat.Nodes, ExprHashes: flat.ExprHashes, KindPresent: flat.KindPresent,
			AuxPayloads: flat.AuxPayloads, Strings: flat.Strings, Tokens: flat.Tokens,
		}
		_ = fresh.Scope()
	})
	assert.LessOrEqual(t, allocs, 75.0)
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
