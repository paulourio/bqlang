package sqlir_test

import (
	"runtime"
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/internal/benchdata"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

// nestedSubqueries returns SELECT x FROM (SELECT x FROM ... (SELECT 1 AS x)) nested n deep.
func nestedSubqueries(n int) string {
	return strings.Repeat("SELECT x FROM (", n) + "SELECT 1 AS x" + strings.Repeat(")", n)
}

// nestedCase returns a CASE expression whose ELSE branch nests n deep.
func nestedCase(n int) string {
	return "SELECT " + strings.Repeat("CASE WHEN a > 0 THEN 1 ELSE ", n) + "0" +
		strings.Repeat(" END", n) + " FROM t"
}

// additionChain returns a left-deep chain of n binary additions: deep AST
// without any parentheses, which a token-depth heuristic would miss.
func additionChain(n int) string {
	return "SELECT 1" + strings.Repeat(" + a", n) + " FROM t"
}

// nestedCalls returns COALESCE(COALESCE(...(x, 1)..., 1), 1) nested n deep.
func nestedCalls(n int) string {
	return "SELECT " + strings.Repeat("COALESCE(", n) + "x" + strings.Repeat(", 'v')", n) + " FROM t"
}

// nestedParens returns ((( ... (1) ... ))) wrapped n times with a sibling
// literal at every level.
func nestedParens(n int) string {
	return "SELECT " + strings.Repeat("(1 * ", n) + "a" + strings.Repeat(")", n) + ", 'x' FROM t"
}

func maxFlatDepth(a *sqlir.FlatAST) int {
	depth := make([]int, len(a.Nodes))
	maxDepth := 0
	for i, n := range a.Nodes {
		if n.Parent != sqlir.InvalidNode {
			depth[i] = depth[n.Parent] + 1
		}
		maxDepth = max(maxDepth, depth[i])
	}

	return maxDepth
}

type deepExtraction struct {
	walk      *sqlir.FlatAST
	unbounded *sqlir.FlatAST
	chunked   map[int32]*sqlir.FlatAST
}

func extractAllPathsLocked(t *testing.T, sql string, po *googlesql.ParserOptions, chunkDepths []int32) deepExtraction {
	t.Helper()

	tokens, mask := syntax.ScanWithFlags(sql)
	out := deepExtraction{chunked: map[int32]*sqlir.FlatAST{}}

	wasm.WithLock(func() {
		resume, err := googlesql.NewParseResumeLocationFromString(sql)
		require.NoError(t, err)
		po2, err := googlesql.ParseNextScriptStatement(resume, po)
		require.NoError(t, err)
		stmt, err := po2.Statement()
		require.NoError(t, err)

		out.walk, err = sqlir.ExtractFlatASTFallbackLocked(sql, stmt, tokens, mask)
		require.NoError(t, err)

		raw, err := sqlir.ExtractRawDebugStringLocked(stmt)
		require.NoError(t, err)
		out.unbounded, err = sqlir.DecodeDebugString(sql, raw, tokens, mask)
		require.NoError(t, err)

		for _, d := range chunkDepths {
			out.chunked[d], err = sqlir.ExtractFlatASTChunkedLocked(sql, stmt, tokens, mask, d)
			require.NoError(t, err, "chunk depth %d", d)
		}

		prod, err := sqlir.ExtractFlatASTLocked(sql, stmt, tokens, mask)
		require.NoError(t, err)
		require.False(t, prod.UsedFallback, "production extraction fell back to the wrapper walk")
		out.chunked[0] = prod

		runtime.KeepAlive(po2)
	})

	return out
}

// TestDeepInputsChunkedDebugStringMatchesWalk asserts that depth-chunked
// DebugString extraction (the production path) yields exactly the FlatAST of
// the wrapper walk and of the unbounded DebugString decode for inputs deeper
// than the chunk depth, so chunk splicing is exercised at every boundary.
func TestDeepInputsChunkedDebugStringMatchesWalk(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	po := wasm.WithLockResult(bqlang.DefaultParserOptions)

	cases := map[string]string{
		"subquery_300": nestedSubqueries(300),
		"case_300":     nestedCase(300),
		"addition_300": additionChain(300),
		"calls_300":    nestedCalls(300),
		"parens_300":   nestedParens(300),
		"subquery_16":  nestedSubqueries(16),
	}

	for name, sql := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := extractAllPathsLocked(t, sql, po, []int32{1, 2, 3, 7, sqlir.DebugChunkDepth})
			require.Greater(t, maxFlatDepth(got.walk), sqlir.DebugChunkDepth, "input must cross the chunk depth")
			assert.True(t, got.unbounded.Equal(got.walk), "unbounded decode != walk")
			for d, flat := range got.chunked {
				assert.True(t, flat.Equal(got.walk), "chunk depth %d (0 = production) != walk", d)
				assert.False(t, flat.UsedFallback)
				validateArenaInvariants(t, flat)
			}
		})
	}
}

// TestTypicalInputsUseSingleDebugStringChunk asserts that ordinary SQL stays
// below the chunk depth, so production extraction keeps its single
// DebugString RPC and byte-identical output. deep150 (a 150-level call
// pyramid) is the adversarial case that must be chunked.
func TestTypicalInputsUseSingleDebugStringChunk(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	po := wasm.WithLockResult(bqlang.DefaultParserOptions)

	for _, c := range benchdata.Cases() {
		wantChunked := c.Name == "deep150"
		proj := syntax.ProjectSQL(c.SQL, syntax.Scan(c.SQL))
		spans := syntax.SplitStatements(proj.SQL, syntax.Scan(proj.SQL))
		for _, sp := range spans {
			stmtSQL := proj.SQL[sp.Start:sp.End]
			if strings.TrimSpace(stmtSQL) == "" {
				continue
			}

			wasm.WithLock(func() {
				resume, err := googlesql.NewParseResumeLocationFromString(stmtSQL)
				require.NoError(t, err)
				po2, err := googlesql.ParseNextScriptStatement(resume, po)
				require.NoError(t, err)
				stmt, err := po2.Statement()
				require.NoError(t, err)

				capped, err := sqlir.DebugStringDepthLocked(stmt, sqlir.DebugChunkDepth)
				require.NoError(t, err)
				full, err := sqlir.ExtractRawDebugStringLocked(stmt)
				require.NoError(t, err)
				if wantChunked {
					require.Contains(t, capped, "Subtree skipped", "%s: expected to cross chunk depth", c.Name)
				} else {
					require.Equal(t, full, capped, "%s: statement crosses chunk depth", c.Name)
				}
				runtime.KeepAlive(po2)
			})
		}
	}
}

func TestDecodeDebugStringRejectsDepthLimitedDump(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	po := wasm.WithLockResult(bqlang.DefaultParserOptions)
	sql := nestedSubqueries(3)

	wasm.WithLock(func() {
		resume, err := googlesql.NewParseResumeLocationFromString(sql)
		require.NoError(t, err)
		po2, err := googlesql.ParseNextScriptStatement(resume, po)
		require.NoError(t, err)
		stmt, err := po2.Statement()
		require.NoError(t, err)

		capped, err := sqlir.DebugStringDepthLocked(stmt, 2)
		require.NoError(t, err)
		require.Contains(t, capped, "Subtree skipped")

		_, err = sqlir.DecodeDebugString(sql, capped, nil, 0)
		require.ErrorIs(t, err, sqlir.ErrInvalidDebugString)

		_, err = sqlir.ExtractFlatASTChunkedLocked(sql, stmt, nil, 0, 0)
		require.ErrorIs(t, err, sqlir.ErrInvalidDebugString)
		runtime.KeepAlive(po2)
	})
}

// TestDeepExtractionMemoryIsLinear guards the O(nodes × depth) regression: an
// unbounded DebugString of 1000 nested subqueries is 32 MB (and peaked at
// ~330 MB RSS); chunked extraction must allocate a small multiple of the
// arena instead. It runs serially so concurrent tests do not skew TotalAlloc.
//
//nolint:paralleltest // TotalAlloc deltas need a quiescent process.
func TestDeepExtractionMemoryIsLinear(t *testing.T) {
	require.NoError(t, wasm.Init())
	po := wasm.WithLockResult(bqlang.DefaultParserOptions)
	sql := nestedSubqueries(1000)
	tokens, mask := syntax.ScanWithFlags(sql)

	var stmt googlesql.ASTStatementNode
	var keep any
	wasm.WithLock(func() {
		resume, err := googlesql.NewParseResumeLocationFromString(sql)
		require.NoError(t, err)
		po2, err := googlesql.ParseNextScriptStatement(resume, po)
		require.NoError(t, err)
		keep = po2
		stmt, err = po2.Statement()
		require.NoError(t, err)
	})

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	flat, err := sqlir.ExtractFlatAST(sql, stmt, tokens, mask)
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	require.False(t, flat.UsedFallback)

	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("nodes=%d allocated=%d bytes", flat.NodeCount(), allocated)
	assert.Less(t, allocated, uint64(16<<20), "deep extraction allocated %d bytes", allocated)
	runtime.KeepAlive(keep)
}
