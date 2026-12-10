package sqlir_test

import (
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

func newTestScriptStore(t *testing.T) (*catalog.Store, *catalog.TableMeta) {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	numBytes := catalog.FlexInt64(4096)
	base := &catalog.TableMeta{
		Ref:      catalog.TableRef{Project: "proj", Dataset: "ds", Table: "users"},
		Type:     catalog.TableTypeTable,
		NumBytes: &numBytes,
		TimePartitioning: &catalog.TimePartitioning{
			Type:  "DAY",
			Field: "created_at",
		},
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeNullable},
			{Name: "created_at", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	}
	store.PutTable(base)

	return store, base
}

func runScriptStatements(
	t *testing.T,
	sa *sqlir.ScriptAnalyzer,
	parserOpts *googlesql.ParserOptions,
	src string,
) []sqlir.ScriptStatementResult {
	t.Helper()

	spans := syntax.SplitStatements(src, nil)
	results := make([]sqlir.ScriptStatementResult, 0, len(spans))
	for _, sp := range spans {
		stmtSQL := src[sp.Start:sp.End]
		if strings.TrimSpace(stmtSQL) == "" {
			continue
		}

		resume, err := googlesql.NewParseResumeLocationFromString(stmtSQL)
		require.NoError(t, err)
		out, err := googlesql.ParseNextScriptStatement(resume, parserOpts)
		require.NoError(t, err)
		astStmt, err := out.Statement()
		require.NoError(t, err)

		toks, mask := syntax.ScanWithFlags(stmtSQL)
		flatAST, err := sqlir.ExtractFlatASTLocked(stmtSQL, astStmt, toks, mask)
		require.NoError(t, err)

		var res sqlir.ScriptStatementResult
		sa.ProcessStatementLocked(sqlir.ScriptStatementInput{
			SQL:         stmtSQL,
			ASTStmt:     astStmt,
			FlatAST:     flatAST,
			ShadowStart: sp.Start,
		}, &res)
		runtime.KeepAlive(out)
		results = append(results, res)
	}

	return results
}

func TestScriptAnalyzerLazyCatalogAndBlockScopes(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	parserOpts, err := wasm.NewParserOptions()
	require.NoError(t, err)
	analyzerOpts, sysTF, err := wasm.NewAnalyzerOptions()
	require.NoError(t, err)
	defer runtime.KeepAlive(sysTF)

	store, _ := newTestScriptStore(t)

	var b strings.Builder
	for i := range 100 {
		fmt.Fprintf(&b, "DECLARE v%d INT64;\n", i)
	}
	b.WriteString("BEGIN\n  DECLARE inner_v STRING;\n  SELECT inner_v, v0 + v99 FROM users;\nEND;\n")
	b.WriteString("SELECT inner_v FROM users;\n")

	var (
		builds           uint64
		results          []sqlir.ScriptStatementResult
		digestBeforeBlk  [32]byte
		digestAfterBlk   [32]byte
		replayedDigest   [32]byte
		recordedVars     []sqlir.DeclaredVarInfo
		recordedTables   []sqlir.TempTableInfo
		recordedRoutines []catalog.ScriptRoutine
	)

	wasm.WithLock(func() {
		sa, saErr := sqlir.NewScriptAnalyzer(store, analyzerOpts, sqlir.ScriptAnalyzerOptions{
			ParserOpts:        parserOpts,
			TrackDeclarations: true,
		})
		require.NoError(t, saErr)

		spans := syntax.SplitStatements(b.String(), nil)
		for idx, sp := range spans {
			stmtSQL := b.String()[sp.Start:sp.End]
			if strings.TrimSpace(stmtSQL) == "" {
				continue
			}

			if idx == 100 {
				digestBeforeBlk = sa.OverlayDigest()
			}

			resume, rErr := googlesql.NewParseResumeLocationFromString(stmtSQL)
			require.NoError(t, rErr)
			out, pErr := googlesql.ParseNextScriptStatement(resume, parserOpts)
			require.NoError(t, pErr)
			astStmt, sErr := out.Statement()
			require.NoError(t, sErr)

			toks, mask := syntax.ScanWithFlags(stmtSQL)
			flatAST, fErr := sqlir.ExtractFlatASTLocked(stmtSQL, astStmt, toks, mask)
			require.NoError(t, fErr)

			var res sqlir.ScriptStatementResult
			sa.ProcessStatementLocked(sqlir.ScriptStatementInput{
				SQL:         stmtSQL,
				ASTStmt:     astStmt,
				FlatAST:     flatAST,
				ShadowStart: sp.Start,
			}, &res)
			runtime.KeepAlive(out)
			results = append(results, res)

			if idx == 100 {
				digestAfterBlk = sa.OverlayDigest()
			}
		}

		builds = sa.CatalogBuilds()
		recordedVars = sa.DeclaredVars()
		recordedTables = sa.TempTables()
		recordedRoutines = sa.Routines()

		// Replaying recorded declarations into a fresh ScriptAnalyzer must yield
		// the exact same OverlayDigest.
		saReplay, rErr := sqlir.NewScriptAnalyzer(store, analyzerOpts, sqlir.ScriptAnalyzerOptions{
			ParserOpts:        parserOpts,
			TrackDeclarations: true,
		})
		require.NoError(t, rErr)
		saReplay.ReplayOverlay(recordedVars, recordedTables, recordedRoutines)
		replayedDigest = saReplay.OverlayDigest()
	})

	// Initial build + 1 lazy rebuild inside BEGIN block + 1 after popBlockScope.
	assert.Equal(t, uint64(3), builds)
	assert.Equal(t, digestBeforeBlk, digestAfterBlk, "block-scoped DECLARE must not mutate top-level OverlayDigest")
	assert.Equal(t, digestAfterBlk, replayedDigest, "ReplayOverlay must reproduce identical OverlayDigest")
	assert.NotEqual(t, [32]byte{}, digestAfterBlk)

	require.Len(t, results, 102)
	require.NoError(t, results[100].AnalyzeErr, "inner_v should resolve inside BEGIN...END")
	require.Error(t, results[101].AnalyzeErr, "inner_v must unbind after BEGIN...END")
}

func TestScriptAnalyzerAlterTableOverlayM8AndForIn(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	parserOpts, err := wasm.NewParserOptions()
	require.NoError(t, err)
	analyzerOpts, sysTF, err := wasm.NewAnalyzerOptions()
	require.NoError(t, err)
	defer runtime.KeepAlive(sysTF)

	store, base := newTestScriptStore(t)

	src := strings.Join([]string{
		"ALTER TABLE users ADD COLUMN email STRING;",
		"FOR rec IN (SELECT id, email FROM users) DO",
		"  SELECT rec.email;",
		"END FOR;",
	}, "\n")

	var (
		results      []sqlir.ScriptStatementResult
		altered      *catalog.TableMeta
		digestBefore [32]byte
		digestAfter  [32]byte
	)

	wasm.WithLock(func() {
		sa, saErr := sqlir.NewScriptAnalyzer(store, analyzerOpts, sqlir.ScriptAnalyzerOptions{
			ParserOpts:        parserOpts,
			TrackDeclarations: true,
		})
		require.NoError(t, saErr)

		digestBefore = sa.OverlayDigest()
		results = runScriptStatements(t, sa, parserOpts, src)
		altered = sa.OverlayTable(base.Ref.NormalizedKey())
		digestAfter = sa.OverlayDigest()
	})

	assert.Equal(t, [32]byte{}, digestBefore)
	assert.NotEqual(t, digestBefore, digestAfter)

	require.NotNil(t, altered)
	assert.True(t, altered.IsOverlay, "ALTER TABLE overlay must set IsOverlay = true")
	assert.Len(t, altered.Schema, 3)
	assert.False(t, base.IsOverlay, "base Store TableMeta must not be mutated")
	assert.Len(t, base.Schema, 2)

	require.Len(t, results, 2)
	require.NoError(t, results[0].AnalyzeErr)
	require.NoError(t, results[1].AnalyzeErr)
	assert.Len(t, results[1].FlatResolved, 2, "FOR...IN query and loop body should both resolve")
}

func TestScriptAnalyzerDropTempTableResolvesPermanentAndReplay(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	parserOpts, err := wasm.NewParserOptions()
	require.NoError(t, err)
	analyzerOpts, sysTF, err := wasm.NewAnalyzerOptions()
	require.NoError(t, err)
	defer runtime.KeepAlive(sysTF)

	store, _ := newTestScriptStore(t)
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "events"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "perm_id", Type: "INT64", Mode: catalog.ModeNullable},
		},
	})

	src := strings.Join([]string{
		"CREATE TEMP TABLE events AS SELECT 1 AS temp_col;",
		"SELECT temp_col FROM events;",
		"DROP TABLE events;",
		"SELECT perm_id FROM events;",
	}, "\n")

	var (
		results        []sqlir.ScriptStatementResult
		recordedTables []sqlir.TempTableInfo
		origDigest     [32]byte
		replayedDigest [32]byte
		postDropErr    error
	)

	wasm.WithLock(func() {
		sa, saErr := sqlir.NewScriptAnalyzer(store, analyzerOpts, sqlir.ScriptAnalyzerOptions{
			ParserOpts:        parserOpts,
			TrackDeclarations: true,
		})
		require.NoError(t, saErr)

		results = runScriptStatements(t, sa, parserOpts, src)
		recordedTables = sa.TempTables()
		origDigest = sa.OverlayDigest()

		saReplay, rErr := sqlir.NewScriptAnalyzer(store, analyzerOpts, sqlir.ScriptAnalyzerOptions{
			ParserOpts:        parserOpts,
			TrackDeclarations: true,
		})
		require.NoError(t, rErr)
		saReplay.ReplayOverlay(nil, recordedTables, nil)
		replayedDigest = saReplay.OverlayDigest()

		postRes := runScriptStatements(t, saReplay, parserOpts, "SELECT perm_id FROM events;")
		require.Len(t, postRes, 1)
		postDropErr = postRes[0].AnalyzeErr
	})

	require.Len(t, results, 4)
	assert.NoError(t, results[0].AnalyzeErr)
	assert.NoError(t, results[1].AnalyzeErr, "temp table should resolve before DROP TABLE")
	assert.NoError(t, results[2].AnalyzeErr, "DROP TABLE on temp table should succeed")
	assert.NoError(t, results[3].AnalyzeErr, "permanent table should resolve after DROP TABLE")
	assert.Equal(t, origDigest, replayedDigest, "ReplayOverlay must reproduce post-DROP digest")
	assert.NoError(t, postDropErr, "replayed ScriptAnalyzer must resolve permanent table after DROP TABLE")
}

func TestScriptAnalyzerErrorSystemVariableScopedToExceptionHandler(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())
	parserOpts, err := wasm.NewParserOptions()
	require.NoError(t, err)
	analyzerOpts, sysTF, err := wasm.NewAnalyzerOptions()
	require.NoError(t, err)
	defer runtime.KeepAlive(sysTF)

	store, _ := newTestScriptStore(t)

	var (
		validRes   []sqlir.ScriptStatementResult
		invalidRes []sqlir.ScriptStatementResult
	)
	wasm.WithLock(func() {
		saValid, saErr := sqlir.NewScriptAnalyzer(store, analyzerOpts, sqlir.ScriptAnalyzerOptions{
			ParserOpts: parserOpts,
		})
		require.NoError(t, saErr)
		validRes = runScriptStatements(t, saValid, parserOpts, strings.Join([]string{
			"BEGIN",
			"  SELECT id FROM users;",
			"EXCEPTION WHEN ERROR THEN",
			"  SELECT @@error.message, @@error.stack_trace, @@error.statement_text, @@error.formatted_stack_trace;",
			"END;",
		}, "\n"))

		saInvalid, saErr := sqlir.NewScriptAnalyzer(store, analyzerOpts, sqlir.ScriptAnalyzerOptions{
			ParserOpts: parserOpts,
		})
		require.NoError(t, saErr)
		invalidRes = runScriptStatements(t, saInvalid, parserOpts, strings.Join([]string{
			"BEGIN",
			"  SELECT @@error.message;",
			"EXCEPTION WHEN ERROR THEN",
			"  SELECT 1;",
			"END;",
		}, "\n"))
	})

	require.Len(t, validRes, 1)
	require.NoError(t, validRes[0].AnalyzeErr, "@@error.* must be valid inside EXCEPTION WHEN ERROR THEN")

	require.Len(t, invalidRes, 1)
	assert.Error(t, invalidRes[0].AnalyzeErr, "@@error.* must fail inside TRY body outside EXCEPTION handler")
}
