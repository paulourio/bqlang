package analysis_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

func TestTODO05_JumpToCurrentTempTableAfterRecreation(t *testing.T) {
	t.Parallel()

	_, eng := newReproEngine(t, false)
	ctx := t.Context()

	sql := strings.Join([]string{
		"CREATE TEMP TABLE sample_items AS SELECT 1 AS n;",
		"SELECT n FROM sample_items;",
		"DROP TABLE sample_items;",
		"SELECT * FROM sample_items;",
		"CREATE TEMP TABLE sample_items AS SELECT 2 AS m;",
		"SELECT m FROM sample_items;",
	}, "\n")
	const uri = "file:///todo05.sql"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

	li := syntax.NewLineIndex(sql)
	firstDeclOff := strings.Index(sql, "CREATE TEMP TABLE sample_items AS SELECT 1") + len("CREATE TEMP TABLE ")
	secondDeclOff := strings.Index(sql, "CREATE TEMP TABLE sample_items AS SELECT 2") + len("CREATE TEMP TABLE ")

	// 1. Before drop: jumps to 1st declaration.
	defsBeforeDrop, err := eng.Definition(ctx, uri, reproPosAt(t, sql, "sample_items;\nDROP"))
	require.NoError(t, err)
	require.Len(t, defsBeforeDrop, 1)
	assert.Equal(t, li.PositionAt(firstDeclOff), defsBeforeDrop[0].Range.Start)

	// 2. Between drop and 2nd create: returns empty.
	defsBetween, err := eng.Definition(ctx, uri, reproPosAt(t, sql, "sample_items;\nCREATE TEMP TABLE sample_items AS SELECT 2"))
	require.NoError(t, err)
	assert.Empty(t, defsBetween)

	// 3. After 2nd create: jumps to 2nd declaration.
	defsAfterRecreate, err := eng.Definition(ctx, uri, li.PositionAt(strings.LastIndex(sql, "sample_items")))
	require.NoError(t, err)
	require.Len(t, defsAfterRecreate, 1)
	assert.Equal(t, li.PositionAt(secondDeclOff), defsAfterRecreate[0].Range.Start)
}

func TestTODO06_ResolveTempTableQualifiedWithSession(t *testing.T) {
	t.Parallel()

	_, eng := newReproEngine(t, false)
	ctx := t.Context()

	t.Run("unqualified create referenced via _SESSION and bare", func(t *testing.T) {
		t.Parallel()

		sql := strings.Join([]string{
			"CREATE TEMP TABLE sample_items AS SELECT 1 AS n;",
			"SELECT n FROM _SESSION.sample_items;",
			"SELECT n FROM sample_items;",
		}, "\n")
		const uri = "file:///todo06_a.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		li := syntax.NewLineIndex(sql)
		declOff := strings.Index(sql, "sample_items AS SELECT 1")

		defsSession, err := eng.Definition(ctx, uri, li.PositionAt(strings.Index(sql, "_SESSION.sample_items")+len("_SESSION.")))
		require.NoError(t, err)
		require.Len(t, defsSession, 1)
		assert.Equal(t, li.PositionAt(declOff), defsSession[0].Range.Start)

		defsBare, err := eng.Definition(ctx, uri, li.PositionAt(strings.LastIndex(sql, "sample_items")))
		require.NoError(t, err)
		require.Len(t, defsBare, 1)
		assert.Equal(t, li.PositionAt(declOff), defsBare[0].Range.Start)
	})

	t.Run("_SESSION create referenced via _SESSION and bare", func(t *testing.T) {
		t.Parallel()

		sql := strings.Join([]string{
			"CREATE TEMP TABLE _SESSION.sample_items AS SELECT 1 AS n;",
			"SELECT n FROM _SESSION.sample_items;",
			"SELECT n FROM sample_items;",
		}, "\n")
		const uri = "file:///todo06_b.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		li := syntax.NewLineIndex(sql)
		declOff := strings.Index(sql, "_SESSION.sample_items AS SELECT 1")

		defsSession, err := eng.Definition(ctx, uri, li.PositionAt(strings.Index(sql, "FROM _SESSION.sample_items")+len("FROM _SESSION.")))
		require.NoError(t, err)
		require.Len(t, defsSession, 1)
		assert.Equal(t, li.PositionAt(declOff), defsSession[0].Range.Start)

		defsBare, err := eng.Definition(ctx, uri, li.PositionAt(strings.LastIndex(sql, "sample_items")))
		require.NoError(t, err)
		require.Len(t, defsBare, 1)
		assert.Equal(t, li.PositionAt(declOff), defsBare[0].Range.Start)
	})

	t.Run("unparsed fallback _SESSION reference", func(t *testing.T) {
		t.Parallel()

		sql := "CREATE TEMP TABLE sample_items AS SELECT 1 AS n;\nSELECT n FROM _SESSION.sample_items WHERE;"
		const uri = "file:///todo06_fallback.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		li := syntax.NewLineIndex(sql)
		declOff := strings.Index(sql, "sample_items AS SELECT 1")

		defs, err := eng.Definition(ctx, uri, li.PositionAt(strings.Index(sql, "_SESSION.sample_items")+len("_SESSION.")))
		require.NoError(t, err)
		require.Len(t, defs, 1)
		assert.Equal(t, li.PositionAt(declOff), defs[0].Range.Start)
	})
}

func TestTODO07_ForwardCTEReferenceInWithRecursive(t *testing.T) {
	t.Parallel()

	_, eng := newReproEngine(t, false)
	ctx := t.Context()

	t.Run("parsed WITH RECURSIVE forward CTE", func(t *testing.T) {
		t.Parallel()

		const sql = "WITH RECURSIVE copy AS (SELECT n FROM seed), seed AS (SELECT 1 AS n) SELECT n FROM copy;"
		const uri = "file:///todo07_parsed.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		li := syntax.NewLineIndex(sql)
		seedDeclOff := strings.Index(sql, "seed AS")

		defs, err := eng.Definition(ctx, uri, reproPosAt(t, sql, "seed),"))
		require.NoError(t, err)
		require.Len(t, defs, 1)
		assert.Equal(t, li.PositionAt(seedDeclOff), defs[0].Range.Start)
	})

	t.Run("unparsed fallback WITH RECURSIVE forward CTE", func(t *testing.T) {
		t.Parallel()

		const sql = "WITH RECURSIVE copy AS (SELECT n FROM seed), seed AS (SELECT 1 AS n) SELECT n FROM copy WHERE"
		const uri = "file:///todo07_fallback.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		li := syntax.NewLineIndex(sql)
		seedDeclOff := strings.Index(sql, "seed AS")

		defs, err := eng.Definition(ctx, uri, reproPosAt(t, sql, "seed),"))
		require.NoError(t, err)
		require.Len(t, defs, 1)
		assert.Equal(t, li.PositionAt(seedDeclOff), defs[0].Range.Start)
	})
}

func TestP202_HoverAndCompletionPostDropTempTable(t *testing.T) {
	t.Parallel()

	store, eng := newReproEngine(t, false)
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "events"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "perm_col", Type: "STRING"},
		},
	})

	sql := strings.Join([]string{
		"CREATE TEMP TABLE events (temp_col INT64);",
		"SELECT e. FROM events AS e;",
		"DROP TABLE events;",
		"SELECT e. FROM events AS e;",
	}, "\n")
	const uri = "file:///p202_postdrop.sql"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

	ctx := t.Context()
	clBefore, err := eng.Complete(ctx, uri, reproPosAfter(t, sql, "SELECT e."))
	require.NoError(t, err)
	assert.Contains(t, reproLabels(clBefore), "temp_col")
	assert.NotContains(t, reproLabels(clBefore), "perm_col")

	lastDot := strings.LastIndex(sql, "SELECT e.") + len("SELECT e.")
	clAfter, err := eng.Complete(ctx, uri, syntax.NewLineIndex(sql).PositionAt(lastDot))
	require.NoError(t, err)
	assert.Contains(t, reproLabels(clAfter), "perm_col")
	assert.NotContains(t, reproLabels(clAfter), "temp_col")

	hovAfter, err := eng.Hover(ctx, uri, syntax.NewLineIndex(sql).PositionAt(strings.LastIndex(sql, "events AS e")))
	require.NoError(t, err)
	require.NotNil(t, hovAfter)
	assert.Contains(t, hovAfter.Contents.Value, "perm_col")
	assert.NotContains(t, hovAfter.Contents.Value, "temp_col")
}

func TestP203_PipeCompletionCreateTableAndView(t *testing.T) {
	t.Parallel()

	_, eng := newReproEngine(t, false)
	ctx := t.Context()

	for _, tc := range []struct {
		name string
		sql  string
	}{
		{
			name: "CREATE TEMP TABLE AS pipe",
			sql:  "CREATE TEMP TABLE out_tbl AS FROM orders\n|> RENAME user_id AS uid\n|> SELECT ",
		},
		{
			name: "CREATE VIEW AS pipe",
			sql:  "CREATE VIEW out_view AS FROM orders\n|> RENAME user_id AS uid\n|> SELECT ",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			uri := "file:///" + strings.ReplaceAll(tc.name, " ", "_") + ".sql"
			require.NoError(t, eng.OpenDocument(uri, tc.sql, 1, nil))
			cl, err := eng.Complete(ctx, uri, reproPosAfter(t, tc.sql, "|> SELECT "))
			require.NoError(t, err)
			assert.Contains(t, reproFieldLabels(cl), "uid")
		})
	}
}

func TestP206_DryRunTargetSpecsKeepsTempTableFunction(t *testing.T) {
	t.Parallel()

	_, eng := newReproEngine(t, true)
	const sql = "CREATE TEMP TABLE FUNCTION my_tvf(y INT64) AS (SELECT id, y AS bonus FROM orders);\nSELECT id, bonus FROM my_tvf(10);"
	const uri = "file:///p206_tvf.sql"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

	_, _, targets, ok := eng.DryRunTargetSpecs(uri)
	require.True(t, ok)
	require.NotEmpty(t, targets)
	assert.Contains(t, targets[0].SQL, "CREATE TEMP TABLE FUNCTION")
}

func TestP207_ErrorSystemVariableAllowedInsideExceptionHandler(t *testing.T) {
	t.Parallel()

	_, eng := newReproEngine(t, false)
	const sql = "BEGIN\n  SELECT 1;\nEXCEPTION WHEN ERROR THEN\n  SELECT @@error.message AS msg;\nEND;"
	const uri = "file:///p207_pos.sql"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

	diags, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)
	for _, d := range diags {
		if d.Code == analysis.DiagCodeSemantic || d.Code == analysis.DiagCodeSyntax {
			t.Fatalf("unexpected diagnostic inside EXCEPTION WHEN ERROR THEN: %+v", d)
		}
	}
}

func TestP209_DefinitionOnLocalProcedureCall(t *testing.T) {
	t.Parallel()

	_, eng := newReproEngine(t, false)
	const sql = "CREATE PROCEDURE local_proc(x INT64)\nBEGIN\n  SELECT x;\nEND;\nCALL local_proc(1);"
	const uri = "file:///p209_proc.sql"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

	li := syntax.NewLineIndex(sql)
	declOff := strings.Index(sql, "local_proc(x")
	defs, err := eng.Definition(t.Context(), uri, reproPosAt(t, sql, "local_proc(1)"))
	require.NoError(t, err)
	require.Len(t, defs, 1)
	assert.Equal(t, li.PositionAt(declOff), defs[0].Range.Start)
}

func TestP210_SemanticFailuresUsesPerDocOptionsOnSharedStore(t *testing.T) {
	t.Parallel()

	sharedOpts := bqconfig.DefaultLSPOptions()
	sharedOpts.BigQueryAPIEnabled = false
	sharedOpts.DefaultProject = "store-proj"
	sharedOpts.DefaultDataset = "store_ds"

	sharedStore, err := catalog.NewStore(sharedOpts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sharedStore.Close() })

	sharedStore.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "store-proj", Dataset: "store_ds", Table: "orders"},
		Type:   catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{{Name: "id", Type: "INT64"}},
	})
	sharedStore.PutTable(&catalog.TableMeta{
		Ref:    catalog.TableRef{Project: "doc-proj", Dataset: "doc_ds", Table: "orders"},
		Type:   catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{{Name: "id", Type: "INT64"}},
	})

	eng, err := analysis.NewEngine(sharedStore, sharedOpts)
	require.NoError(t, err)

	docOpts := bqconfig.DefaultLSPOptions()
	docOpts.BigQueryAPIEnabled = false
	docOpts.DefaultProject = "doc-proj"
	docOpts.DefaultDataset = "doc_ds"

	const sql = "SELECT missing_col FROM orders;"
	const uri = "file:///p210_recheck.sql"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, &analysis.DocumentConfig{
		Store:   sharedStore,
		Options: docOpts,
	}))

	snap, err := eng.Snapshot(uri)
	require.NoError(t, err)
	failures := snap.SemanticFailures()
	require.Len(t, failures, 1)
	require.Len(t, failures[0].ReadTables, 1)
	assert.Equal(t, "doc-proj.doc_ds.orders", failures[0].ReadTables[0].FullName())
}

func TestP216_LSPDirectiveOverlayAlignsWithProjectedJinjaStatements(t *testing.T) {
	t.Parallel()

	_, eng := newReproEngine(t, false)
	sql := strings.Join([]string{
		"{% if true %}",
		"SELECT 1;",
		"{% endif %}",
		"-- bqlang: format.indentation = 4",
		"SELECT 2;",
	}, "\n")
	const uri = "file:///p216_jinja.sql"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

	snap, err := eng.Snapshot(uri)
	require.NoError(t, err)
	diags, err := snap.Diagnostics(t.Context())
	require.NoError(t, err)
	for _, d := range diags {
		assert.NotEqual(t, "BQL004", d.Code, "directive after {%% endif %%} must not emit false BQL004: %+v", d)
		assert.NotEqual(t, "unused-directive", d.Slug, "directive after {%% endif %%} must align with statement 1: %+v", d)
	}
}
