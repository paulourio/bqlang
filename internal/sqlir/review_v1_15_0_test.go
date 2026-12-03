package sqlir_test

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

func TestM7FlatASTTruncatedOnDepthCap(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	po := wasm.WithLockResult(bqlang.DefaultParserOptions)

	sql := "SELECT (SELECT (SELECT (SELECT 1)))"
	tokens, mask := syntax.ScanWithFlags(sql)

	var truncated, full *sqlir.FlatAST
	wasm.WithLock(func() {
		resume, err := googlesql.NewParseResumeLocationFromString(sql)
		require.NoError(t, err)
		out, err := googlesql.ParseNextScriptStatement(resume, po)
		require.NoError(t, err)
		stmt, err := out.Statement()
		require.NoError(t, err)

		truncated, err = sqlir.ExtractFlatASTChunkedMaxDepthLocked(sql, stmt, tokens, mask, 2, 4)
		require.NoError(t, err)

		full, err = sqlir.ExtractFlatASTLocked(sql, stmt, tokens, mask)
		require.NoError(t, err)

		runtime.KeepAlive(out)
	})

	assert.True(t, truncated.Truncated, "hitting maxTotalDepth on Subtree skipped must set FlatAST.Truncated")
	assert.False(t, full.Truncated, "untruncated extraction must keep FlatAST.Truncated false")
	assert.Less(t, len(truncated.Nodes), len(full.Nodes))
}

func TestM9WideResolvedSiblingOrderAndIterativeEqualSubtree(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())

	t.Run("rawResolvedBuilder lastChild preserves wide IN-list sibling order", func(t *testing.T) {
		t.Parallel()

		const width = 200
		var b strings.Builder
		b.WriteString("SELECT 1 IN (")
		for i := range width {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "%d", i)
		}
		b.WriteString(")")
		sql := b.String()

		store, err := catalog.NewStore(bqconfig.DefaultLSPOptions())
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		var fr *sqlir.FlatResolved
		wasm.WithLock(func() {
			lo := bqlang.DefaultLanguageOptions()
			ao, aoErr := googlesql.NewAnalyzerOptions(lo)
			require.NoError(t, aoErr)
			tf, tfErr := googlesql.NewTypeFactory()
			require.NoError(t, tfErr)
			cat, catErr := catalog.NewCatalogForAnalysis(store, nil, nil)
			require.NoError(t, catErr)
			out, anErr := googlesql.AnalyzeStatement(sql, ao, cat.GoogleSQLCatalog(), tf)
			require.NoError(t, anErr)

			var extErr error
			fr, extErr = sqlir.ExtractFlatResolvedOutputLocked(sql, nil, out, cat)
			require.NoError(t, extErr)
			runtime.KeepAlive(out)
			runtime.KeepAlive(tf)
		})

		require.NotNil(t, fr)
		// Verify literal count and sibling monotonicity.
		assert.GreaterOrEqual(t, len(fr.Literals), width)
		for i := range fr.Exprs {
			prev := sqlir.InvalidNode
			for c := fr.Exprs[i].FirstChild; c != sqlir.InvalidNode; c = fr.Exprs[c].NextSibling {
				if prev != sqlir.InvalidNode {
					assert.Greater(t, c, prev, "sibling order must be strictly increasing")
				}
				prev = c
			}
		}
	})

	t.Run("EqualSubtree iterative handles deep nested expressions", func(t *testing.T) {
		t.Parallel()

		const depth = 120
		var b strings.Builder
		b.WriteString("SELECT ")
		for range depth {
			b.WriteString("COALESCE(")
		}
		b.WriteString("1")
		for range depth {
			b.WriteString(", 2)")
		}
		expr := b.String()[len("SELECT "):]
		sql := "SELECT " + expr + ", " + expr

		po := wasm.WithLockResult(bqlang.DefaultParserOptions)
		tokens, mask := syntax.ScanWithFlags(sql)

		var flat *sqlir.FlatAST
		wasm.WithLock(func() {
			resume, err := googlesql.NewParseResumeLocationFromString(sql)
			require.NoError(t, err)
			out, err := googlesql.ParseNextScriptStatement(resume, po)
			require.NoError(t, err)
			stmt, err := out.Statement()
			require.NoError(t, err)
			flat, err = sqlir.ExtractFlatASTLocked(sql, stmt, tokens, mask)
			require.NoError(t, err)
			runtime.KeepAlive(out)
		})

		var cols []uint32
		for i := range flat.Nodes {
			if flat.Kind(uint32(i)) == googlesql.ASTNodeKindAstSelectColumn {
				cols = append(cols, flat.Nodes[i].FirstChild)
			}
		}
		require.Len(t, cols, 2)
		assert.True(t, sqlir.EqualSubtree(flat, cols[0], cols[1]))
	})
}
