package rules

import (
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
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

// TestFunctionCallNameAndArgsMatchesPathParts checks the single-segment
// shortcut of functionCallNameAndArgs against joining PathParts, on every
// function call of every fixture statement.
func TestFunctionCallNameAndArgsMatchesPathParts(t *testing.T) {
	oracle := func(a *sqlir.FlatAST, fnID uint32) (string, []uint32) {
		callee := a.Nodes[fnID].FirstChild
		if callee == sqlir.InvalidNode {
			return "", nil
		}

		var name string
		switch a.Kind(callee) {
		case googlesql.ASTNodeKindAstPathExpression:
			name = strings.ToUpper(strings.Join(a.PathParts(callee), "."))
		case googlesql.ASTNodeKindAstIdentifier:
			name = strings.ToUpper(identValue(a, callee))
		default:
			return "", nil
		}

		var args []uint32
		for c := a.Nodes[callee].NextSibling; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			args = append(args, c)
		}

		return name, args
	}

	calls, multi := 0, 0
	for _, a := range fixtureFlatASTs(t) {
		for id := range uint32(len(a.Nodes)) {
			if a.Kind(id) != googlesql.ASTNodeKindAstFunctionCall {
				continue
			}

			wantName, wantArgs := oracle(a, id)
			gotName, gotArgs := functionCallNameAndArgs(a, id)
			require.Equal(t, wantName, gotName, "node %d in:\n%s", id, a.SQL)
			require.Equal(t, wantArgs, gotArgs, "node %d in:\n%s", id, a.SQL)
			calls++
			if strings.Contains(gotName, ".") {
				multi++
			}
		}
	}

	require.Greater(t, calls, 500)
	require.Positive(t, multi)
}

// allocsPerRunQuiet drains queued WASM finalizers and pauses automatic GC
// before calling testing.AllocsPerRun so background runfinq RPCs from earlier
// parser fixtures do not add spurious allocations under -race.
func allocsPerRunQuiet(runs int, fn func()) float64 {
	wasm.Reclaim()
	prev := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prev)

	return testing.AllocsPerRun(runs, fn)
}

// TestFunctionCallNameAndArgsAllocatesOnlyArgs pins the allocation cost of
// functionCallNameAndArgs on a one-segment upper-case name: the argument
// slice and nothing else.
func TestFunctionCallNameAndArgsAllocatesOnlyArgs(t *testing.T) {
	a := parseDupFlatAST(t, benchdata.DeepNesting(10))
	calls := 0
	for id := range uint32(len(a.Nodes)) {
		if a.Kind(id) == googlesql.ASTNodeKindAstFunctionCall {
			calls++
		}
	}

	require.Equal(t, 10, calls)

	allocs := allocsPerRunQuiet(10, func() {
		for id := range uint32(len(a.Nodes)) {
			if a.Kind(id) == googlesql.ASTNodeKindAstFunctionCall {
				_, _ = functionCallNameAndArgs(a, id)
			}
		}
	})
	require.InDelta(t, float64(calls), allocs, 0.5)
}

// TestKeywordLookupDoesNotAllocate guards syntax.IsKeyword, which rules call
// per identifier: folding the word must not allocate.
func TestKeywordLookupDoesNotAllocate(t *testing.T) {
	require.True(t, syntax.IsKeyword("select"))
	require.False(t, syntax.IsKeyword("user_id"))

	allocs := allocsPerRunQuiet(100, func() {
		_ = syntax.IsKeyword("select")
		_ = syntax.IsKeyword("user_id")
		_ = syntax.IsKeyword("SELECT")
	})
	require.Zero(t, allocs)
}

func TestNodeVisitedSetInlineAndOverflow(t *testing.T) {
	var set nodeVisitedSet

	// Fill inline buffer (16 entries) without allocating overflow map.
	for i := range uint32(16) {
		require.True(t, set.enter(i+100))
		require.False(t, set.enter(i+100))
	}

	require.Nil(t, set.overflow)

	// Overflow past 16 falls back to map and detects duplicates across both.
	for i := uint32(16); i < 24; i++ {
		require.True(t, set.enter(i+100))
		require.False(t, set.enter(i+100))
	}

	require.NotNil(t, set.overflow)
	require.False(t, set.enter(100))

	// Leaving entries allows re-entering them cleanly.
	for i := uint32(23); ; i-- {
		set.leave(i + 100)
		if i == 0 {
			break
		}
	}

	require.Equal(t, 0, set.n)
	require.Empty(t, set.overflow)
	require.True(t, set.enter(100))
	set.leave(100)

	// Steady-state inline enter/leave must allocate 0 times.
	allocs := allocsPerRunQuiet(100, func() {
		var s nodeVisitedSet
		for i := range uint32(16) {
			_ = s.enter(i)
		}
		for i := uint32(15); ; i-- {
			s.leave(i)
			if i == 0 {
				break
			}
		}
	})
	require.Zero(t, allocs)
}

func TestASTContextDecodesOptionsOncePerStatement(t *testing.T) {
	a := parseInternalFlatAST(t, "SELECT `col_a`, `col_b`, `col_c`, `col_d`, `col_e` FROM t")

	var idents []uint32
	for id := range uint32(len(a.Nodes)) {
		if a.Kind(id) == googlesql.ASTNodeKindAstIdentifier && a.IsQuoted(id) {
			idents = append(idents, id)
		}
	}

	require.GreaterOrEqual(t, len(idents), 5)

	lookups := 0
	opts := bqconfig.RuleOptions{
		"ignore_words":       []string{"col_a", "col_b"},
		"ignore_words_regex": "^col_[cd]$",
	}
	ctx := NewASTContext(a.SQL, a, nil, nil, func(code string) bqconfig.RuleOptions {
		if code == "RF05" {
			lookups++
		}

		return opts
	}, func(Finding) {})

	for _, id := range idents {
		checkRF05Node(ctx, id)
	}

	require.Equal(t, 1, lookups, "RF05 options must be decoded once per statement, not per AST node")

	// Resetting for a new statement clears the cached options so new config is observed.
	ctx.Reset(a.SQL, a, nil, nil, func(code string) bqconfig.RuleOptions {
		if code == "RF05" {
			lookups++
		}

		return opts
	}, false, nil, nil, func(Finding) {})

	for _, id := range idents {
		checkRF05Node(ctx, id)
	}

	require.Equal(t, 2, lookups)

	// Steady-state checks after options are decoded for the statement allocate 0 times.
	allocs := allocsPerRunQuiet(50, func() {
		for _, id := range idents {
			checkRF05Node(ctx, id)
		}
	})
	require.Zero(t, allocs)
}
