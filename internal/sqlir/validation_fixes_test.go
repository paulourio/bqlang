package sqlir_test

import (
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

func TestQualifiedDropTablePreservesLiveTempTable(t *testing.T) {
	require.NoError(t, wasm.Init())
	parserOpts, err := wasm.NewParserOptions()
	require.NoError(t, err)
	analyzerOpts, sysTF, err := wasm.NewAnalyzerOptions()
	require.NoError(t, err)
	defer runtime.KeepAlive(sysTF)

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "my-proj"
	opts.DefaultDataset = "demo"
	opts.BigQueryAPIEnabled = false

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "my-proj", Dataset: "demo", Table: "events"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "perm_c1", Type: "INT64"},
		},
	})

	t.Run("qualified DROP TABLE demo.events does not evict live temp table", func(t *testing.T) {
		src := strings.Join([]string{
			"CREATE TEMP TABLE events (temp_c1 INT64);",
			"DROP TABLE IF EXISTS demo.events;",
			"SELECT temp_c1 FROM events;",
		}, "\n")

		var results []sqlir.ScriptStatementResult
		var overlayMeta *catalog.TableMeta
		wasm.WithLock(func() {
			sa, saErr := sqlir.NewScriptAnalyzer(store, analyzerOpts, sqlir.ScriptAnalyzerOptions{
				ParserOpts:        parserOpts,
				TrackDeclarations: true,
			})
			require.NoError(t, saErr)

			results = runScriptStatements(t, sa, parserOpts, src)
			overlayMeta = sa.OverlayTable(catalog.TableRef{Project: "my-proj", Dataset: "demo", Table: "events"}.NormalizedKey())
		})

		require.Len(t, results, 3)
		require.NoError(t, results[2].AnalyzeErr, "SELECT temp_c1 FROM events must resolve against live temp table after qualified DROP TABLE demo.events")
		require.NotNil(t, overlayMeta)
		assert.True(t, overlayMeta.IsTemp)
		// DROP TABLE demo.events must not emit a Dropped temp-table event.
		assert.Empty(t, results[1].TempTables)
	})

	t.Run("qualified backtick DROP TABLE `demo.events` preserves temp table while DROP TABLE `_SESSION.events` drops it", func(t *testing.T) {
		src := strings.Join([]string{
			"CREATE TEMP TABLE events (temp_c1 INT64);",
			"DROP TABLE IF EXISTS `demo.events`;",
			"SELECT temp_c1 FROM events;",
			"DROP TABLE `_SESSION.events`;",
			"SELECT perm_c1 FROM events;",
		}, "\n")

		var results []sqlir.ScriptStatementResult
		wasm.WithLock(func() {
			sa, saErr := sqlir.NewScriptAnalyzer(store, analyzerOpts, sqlir.ScriptAnalyzerOptions{
				ParserOpts:        parserOpts,
				TrackDeclarations: true,
			})
			require.NoError(t, saErr)

			results = runScriptStatements(t, sa, parserOpts, src)
		})

		require.Len(t, results, 5)
		require.NoError(t, results[2].AnalyzeErr, "temp table must survive DROP TABLE `demo.events`")
		require.NoError(t, results[4].AnalyzeErr, "permanent table must be visible after DROP TABLE `_SESSION.events`")
	})

	t.Run("qualified DROP TABLE demo.fresh_perm still drops permanent overlay table", func(t *testing.T) {
		src := strings.Join([]string{
			"CREATE TABLE demo.fresh_perm (perm_col INT64);",
			"DROP TABLE demo.fresh_perm;",
			"SELECT perm_col FROM demo.fresh_perm;",
		}, "\n")

		var results []sqlir.ScriptStatementResult
		wasm.WithLock(func() {
			sa, saErr := sqlir.NewScriptAnalyzer(store, analyzerOpts, sqlir.ScriptAnalyzerOptions{
				ParserOpts:        parserOpts,
				TrackDeclarations: true,
			})
			require.NoError(t, saErr)

			results = runScriptStatements(t, sa, parserOpts, src)
		})

		require.Len(t, results, 3)
		require.Error(t, results[2].AnalyzeErr, "dropped permanent overlay table should no longer resolve")
	})

	t.Run("ReplayOverlay non-temp drop does not evict live temp table", func(t *testing.T) {
		tempRef := catalog.TableRef{Project: "my-proj", Dataset: "demo", Table: "events"}
		tempMeta := &catalog.TableMeta{
			Ref:    tempRef,
			Type:   catalog.TableTypeTable,
			IsTemp: true,
			Schema: []catalog.ColumnMeta{{Name: "temp_c1", Type: "INT64"}},
		}

		var got *catalog.TableMeta
		wasm.WithLock(func() {
			sa, saErr := sqlir.NewScriptAnalyzer(store, analyzerOpts, sqlir.ScriptAnalyzerOptions{
				ParserOpts:        parserOpts,
				TrackDeclarations: true,
			})
			require.NoError(t, saErr)

			sa.ReplayOverlay(nil, []sqlir.TempTableInfo{
				{Ref: tempRef, Meta: tempMeta, IsTemp: true},
				{Ref: tempRef, Dropped: true, IsTemp: false},
			}, nil)
			got = sa.OverlayTable(tempRef.NormalizedKey())
		})

		require.NotNil(t, got)
		assert.True(t, got.IsTemp)
	})
}

func TestScopeIndexWithRecursiveForwardCTEVisibility(t *testing.T) {
	require.NoError(t, wasm.Init())
	parserOpts, err := wasm.NewParserOptions()
	require.NoError(t, err)

	extract := func(sql string) *sqlir.FlatAST {
		t.Helper()
		var flat *sqlir.FlatAST
		wasm.WithLock(func() {
			resume, rErr := googlesql.NewParseResumeLocationFromString(sql)
			require.NoError(t, rErr)
			out, pErr := googlesql.ParseNextScriptStatement(resume, parserOpts)
			require.NoError(t, pErr)
			stmt, sErr := out.Statement()
			require.NoError(t, sErr)
			toks, mask := syntax.ScanWithFlags(sql)
			flat, sErr = sqlir.ExtractFlatASTLocked(sql, stmt, toks, mask)
			require.NoError(t, sErr)
			runtime.KeepAlive(out)
		})
		return flat
	}

	t.Run("WITH RECURSIVE forward CTE chain resolves b and c", func(t *testing.T) {
		sql := "WITH RECURSIVE a AS (SELECT * FROM b), b AS (SELECT * FROM (SELECT * FROM c)), c AS (SELECT 1 AS n) SELECT * FROM a"
		flat := extract(sql)
		sc := flat.Scope()

		for _, tr := range sc.TableRefs() {
			require.Len(t, tr.Parts, 1)
			cte, ok := sc.LookupCTE(tr.Parts[0], tr.Node)
			assert.True(t, ok, "forward/recursive CTE %q should be visible from node %d", tr.Parts[0], tr.Node)
			assert.Equal(t, strings.ToLower(tr.Parts[0]), cte.LowerName)
		}
	})

	t.Run("non-recursive WITH rejects forward CTE reference", func(t *testing.T) {
		sql := "WITH a AS (SELECT * FROM b), b AS (SELECT 1 AS n) SELECT * FROM a"
		flat := extract(sql)
		sc := flat.Scope()

		var sawBRef, sawARef bool
		for _, tr := range sc.TableRefs() {
			require.Len(t, tr.Parts, 1)
			_, ok := sc.LookupCTE(tr.Parts[0], tr.Node)
			switch tr.Parts[0] {
			case "b":
				sawBRef = true
				assert.False(t, ok, "non-recursive WITH must reject forward reference to b")
			case "a":
				sawARef = true
				assert.True(t, ok, "main query reference to a must resolve")
			}
		}
		assert.True(t, sawBRef)
		assert.True(t, sawARef)
	})

	t.Run("pipe WITH and WITH RECURSIVE do not bind earlier FROM stage", func(t *testing.T) {
		for _, sql := range []string{
			"FROM early_ref |> WITH early_ref AS (SELECT 1 AS id) |> SELECT *",
			"FROM early_ref |> WITH RECURSIVE early_ref AS (SELECT 1 AS id UNION ALL SELECT id + 1 FROM early_ref WHERE id < 2) |> SELECT *",
		} {
			flat := extract(sql)
			sc := flat.Scope()
			refs := sc.TableRefs()
			require.NotEmpty(t, refs)
			// The first ref is the base `FROM early_ref` preceding `|> WITH`.
			_, ok := sc.LookupCTE("early_ref", refs[0].Node)
			assert.False(t, ok, "base FROM ref before |> WITH must not bind to later pipe CTE in %q", sql)
		}
	})
}
