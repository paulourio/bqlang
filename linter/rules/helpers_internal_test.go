package rules

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/benchdata"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

// fixtureFlatASTs parses every statement of every rule fixture input, plus
// the adversarial benchmark inputs, skipping statements that do not parse.
func fixtureFlatASTs(t *testing.T) []*sqlir.FlatAST {
	t.Helper()

	files, err := filepath.Glob(filepath.Join("..", "testdata", "rules", "*.toml"))
	require.NoError(t, err)
	require.NotEmpty(t, files)

	sources := []string{
		benchdata.Typical(),
		benchdata.DeepNesting(40),
		benchdata.DeepSubqueries(20),
		benchdata.CTEChain(20),
		benchdata.WideSelect(20),
		benchdata.WidePredicate(20),
	}
	for _, path := range files {
		data, readErr := os.ReadFile(path)
		require.NoError(t, readErr)

		var tf struct {
			Cases []struct {
				Input string `toml:"input"`
			} `toml:"cases"`
		}
		require.NoError(t, toml.Unmarshal(data, &tf), path)

		for _, c := range tf.Cases {
			sources = append(sources, c.Input)
		}
	}

	require.NoError(t, wasm.Init())
	po, err := wasm.NewParserOptions()
	require.NoError(t, err)

	var out []*sqlir.FlatAST
	for _, src := range sources {
		proj := syntax.ProjectSQL(src, syntax.Scan(src))
		projTokens, _ := syntax.ScanWithFlags(proj.SQL)
		for _, sp := range syntax.SplitStatements(proj.SQL, projTokens) {
			stmtSQL := proj.SQL[sp.Start:sp.End]
			if strings.TrimSpace(stmtSQL) == "" {
				continue
			}

			tokens, mask := syntax.ScanWithFlags(stmtSQL)
			flat, parseErr := wasm.WithLockErr(func() (*sqlir.FlatAST, error) {
				loc, err := googlesql.NewParseResumeLocationFromString(stmtSQL)
				if err != nil {
					return nil, err
				}

				res, err := googlesql.ParseNextScriptStatement(loc, po)
				if err != nil {
					return nil, err
				}

				stmt, err := res.Statement()
				if err != nil {
					return nil, err
				}

				return sqlir.ExtractFlatASTLocked(stmtSQL, stmt, tokens, mask)
			})
			if parseErr == nil && flat != nil {
				out = append(out, flat)
			}
		}
	}

	wasm.MaybeNudgeGC()

	return out
}

// TestFindAncestorKindMatchesParentWalk checks the KindPresent shortcut
// and kind mask of findAncestorKind against a plain parent walk, from every
// node of every fixture statement, for the kind sets rules query.
func TestFindAncestorKindMatchesParentWalk(t *testing.T) {
	kindSets := [][]googlesql.ASTNodeKind{
		{googlesql.ASTNodeKindAstTvf, googlesql.ASTNodeKindAstTvfArgument},
		{googlesql.ASTNodeKindAstInsertStatement, googlesql.ASTNodeKindAstInExpression},
		{googlesql.ASTNodeKindAstDotStar, googlesql.ASTNodeKindAstDotStarWithModifiers},
		{googlesql.ASTNodeKindAstExpressionSubquery, googlesql.ASTNodeKindAstInExpression, googlesql.ASTNodeKindAstLambda},
		{googlesql.ASTNodeKindAstPipeJoin},
		{googlesql.ASTNodeKindAstQuery},
		{googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstFunctionCall},
		{googlesql.ASTNodeKindAstWithClause},
		{},
	}

	walk := func(a *sqlir.FlatAST, id uint32, kinds []googlesql.ASTNodeKind) uint32 {
		for cur := a.Nodes[id].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
			if slices.Contains(kinds, a.Kind(cur)) {
				return cur
			}
		}

		return sqlir.InvalidNode
	}

	asts := fixtureFlatASTs(t)
	require.Greater(t, len(asts), 500)

	found := 0
	for _, a := range asts {
		for id := range uint32(len(a.Nodes)) {
			for _, kinds := range kindSets {
				want := walk(a, id, kinds)
				require.Equal(t, want, findAncestorKind(a, id, kinds...), "node %d kinds %v in:\n%s", id, kinds, a.SQL)
				if want != sqlir.InvalidNode {
					found++
				}
			}
		}
	}

	require.Positive(t, found)
}
