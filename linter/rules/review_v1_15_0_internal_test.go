package rules

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

func parseInternalFlatAST(t *testing.T, sql string) *sqlir.FlatAST {
	t.Helper()

	require.NoError(t, wasm.Init())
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

	return flat
}

func TestC6DomainScopedTablePathPartsAndQuoting(t *testing.T) {
	t.Parallel()

	t.Run("normalizeTablePathParts and splitQualifiedParts preserve domain-scoped projects", func(t *testing.T) {
		t.Parallel()

		assert.Equal(t, []string{"example.com:proj", "ds", "tbl"},
			normalizeTablePathParts([]string{"example.com:proj", "ds", "tbl"}))
		assert.Equal(t, []string{"example.com:proj", "ds", "tbl"},
			normalizeTablePathParts([]string{"example.com:proj.ds.tbl"}))
		assert.Equal(t, []string{"example.com:proj", "ds", "tbl"},
			normalizeTablePathParts([]string{"example.com:proj:ds.tbl"}))
		assert.Equal(t, []string{"proj", "ds", "tbl"},
			normalizeTablePathParts([]string{"proj:ds.tbl"}))
		assert.Equal(t, []string{"proj", "ds", "tbl"},
			normalizeTablePathParts([]string{"proj.ds.tbl"}))

		assert.Equal(t, []string{"example.com:proj", "ds", "tbl"},
			splitQualifiedParts([]string{"`example.com:proj`", "ds", "tbl"}))
		assert.Equal(t, []string{"example.com:proj", "ds", "tbl"},
			splitQualifiedParts([]string{"`example.com:proj.ds.tbl`"}))
	})

	t.Run("formatQualifierFromSource quotes reserved keywords and escapes backslashes", func(t *testing.T) {
		t.Parallel()

		a := parseInternalFlatAST(t, "SELECT a FROM `p.d.select`")
		selID := uint32(0)
		for i := range a.Nodes {
			if a.Kind(uint32(i)) == googlesql.ASTNodeKindAstSelect {
				selID = uint32(i)

				break
			}
		}
		sources := collectFromSources(a, a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause))
		require.Len(t, sources, 1)
		assert.Equal(t, "`select`", formatQualifierFromSource(a, sources[0]))

		assert.Equal(t, "`a\\\\n`", m3bQuoteIdentIfNeeded(`a\n`))
		assert.Equal(t, "`a\\\\n`", m3cQuoteIdent(`a\n`))
		assert.Equal(t, "`a\\\\n`", sfaQuoteIdent(`a\n`))
		assert.Equal(t, "`select`", m3bQuoteIdentIfNeeded("select"))
		assert.Equal(t, "`current_date`", sfaQuoteIdent("current_date"))
	})
}

func TestM7AbsenceRulesSkipTruncatedFlatAST(t *testing.T) {
	t.Parallel()

	t.Run("AL05 skips truncated AST", func(t *testing.T) {
		t.Parallel()

		a := parseInternalFlatAST(t, "SELECT a FROM t AS unused_alias")
		a.Truncated = true

		var findings []Finding
		checkAL05(&StmtContext{
			StmtSQL:  a.SQL,
			FlatAST:  a,
			ReportFn: func(f Finding) { findings = append(findings, f) },
		})
		assert.Empty(t, findings)
	})

	t.Run("ST03 skips truncated AST", func(t *testing.T) {
		t.Parallel()

		a := parseInternalFlatAST(t, "WITH unused_cte AS (SELECT 1 AS x) SELECT 2")
		a.Truncated = true

		var findings []Finding
		checkST03(&StmtContext{
			StmtSQL:  a.SQL,
			FlatAST:  a,
			ReportFn: func(f Finding) { findings = append(findings, f) },
		})
		assert.Empty(t, findings)
	})

	t.Run("RF01, RF02, RF03 skip truncated AST", func(t *testing.T) {
		t.Parallel()

		a := parseInternalFlatAST(t, "SELECT x FROM a JOIN b ON a.id = b.id")
		a.Truncated = true

		var findings []Finding
		checkRF02(&StmtContext{
			StmtSQL:  a.SQL,
			FlatAST:  a,
			ReportFn: func(f Finding) { findings = append(findings, f) },
		})
		checkRF01(&StmtContext{
			StmtSQL:       a.SQL,
			FlatAST:       a,
			AnalyzeErrors: []AnalyzeError{{Offset: 7, Message: "Unrecognized name: x"}},
			ReportFn:      func(f Finding) { findings = append(findings, f) },
		})
		assert.Empty(t, findings)

		aSingle := parseInternalFlatAST(t, "SELECT t.a, b FROM t")
		aSingle.Truncated = true
		astCtx := NewASTContext(aSingle.SQL, aSingle, nil, nil, nil, func(f Finding) {
			findings = append(findings, f)
		})
		for i := range aSingle.Nodes {
			if aSingle.Kind(uint32(i)) == googlesql.ASTNodeKindAstSelect {
				checkRF03Node(astCtx, uint32(i))
			}
		}
		assert.Empty(t, findings)
	})
}

func TestM9IterativeAndConjunctsAndPipeStageKindBitset(t *testing.T) {
	t.Parallel()

	t.Run("andConjuncts preserves left-to-right order on deep left-nested chain", func(t *testing.T) {
		t.Parallel()

		const n = 100
		var b strings.Builder
		b.WriteString("SELECT 1 FROM t WHERE ")
		for i := range n {
			if i > 0 {
				b.WriteString(" AND ")
			}
			fmt.Fprintf(&b, "c%d = %d", i, i)
		}

		a := parseInternalFlatAST(t, b.String())
		whereID := uint32(0)
		for i := range a.Nodes {
			if a.Kind(uint32(i)) == googlesql.ASTNodeKindAstWhereClause {
				whereID = uint32(i)

				break
			}
		}
		require.NotZero(t, whereID)

		conj := andConjuncts(a, a.Nodes[whereID].FirstChild)
		require.Len(t, conj, n)
		for i, id := range conj {
			assert.Equal(t, fmt.Sprintf("c%d = %d", i, i), a.Text(id))
		}
	})

	t.Run("isPipeStageKind bitset matches ASTNodeKind.String prefix for all kinds", func(t *testing.T) {
		t.Parallel()

		for k := googlesql.ASTNodeKind(0); int(k) < sqlir.NumASTNodeKinds; k++ {
			want := strings.HasPrefix(k.String(), "ASTNodeKindAstPipe")
			assert.Equal(t, want, isPipeStageKind(k), "kind=%s (%d)", k.String(), k)
		}
		assert.False(t, isPipeStageKind(googlesql.ASTNodeKind(-1)))
		assert.False(t, isPipeStageKind(googlesql.ASTNodeKind(sqlir.NumASTNodeKinds)))
	})
}
