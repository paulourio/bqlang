package analysis_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

func formatValidationDocTables(res analysis.DocumentTablesResult) []string {
	out := make([]string, 0, len(res.Tables))
	for _, e := range res.Tables {
		out = append(out, fmt.Sprintf("%d %s %s", e.Statement, e.Role, e.Ref.FullName()))
	}
	return out
}

func TestV1_5_QualifiedDropTableKeepsLiveTempTable(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "my-proj"
	opts.DefaultDataset = "demo"
	opts.BigQueryAPIEnabled = false
	opts.CacheDir = ""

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

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	sql := strings.Join([]string{
		"CREATE TEMP TABLE events (temp_c1 INT64);",
		"DROP TABLE IF EXISTS demo.events;",
		"SELECT temp_c1 FROM events;",
	}, "\n")
	const uri = "file:///v1_5_qualified_drop.sql"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

	ctx := t.Context()
	diags, err := eng.Diagnostics(ctx, uri)
	require.NoError(t, err)
	for _, d := range diags {
		assert.NotEqual(t, analysis.DiagCodeSemantic, d.Code, "unexpected semantic diagnostic: %+v", d)
		assert.NotEqual(t, analysis.DiagCodeSyntax, d.Code, "unexpected syntax diagnostic: %+v", d)
	}

	// Hover on `demo.events` in DROP TABLE resolves to permanent catalog table.
	hovPerm, err := eng.Hover(ctx, uri, reproPosAt(t, sql, "events;\nSELECT"))
	require.NoError(t, err)
	require.NotNil(t, hovPerm)
	assert.Contains(t, hovPerm.Contents.Value, "`perm_c1`")

	// Hover on `events` in SELECT resolves to the live temp table.
	li := syntax.NewLineIndex(sql)
	hovTemp, err := eng.Hover(ctx, uri, li.PositionAt(strings.LastIndex(sql, "events;")))
	require.NoError(t, err)
	require.NotNil(t, hovTemp)
	assert.Contains(t, hovTemp.Contents.Value, "`temp_c1`")
}

func TestV2_2_WithRecursiveForwardCTEsDocumentTablesAndDefinition(t *testing.T) {
	t.Parallel()

	_, eng := newReproEngine(t, false)
	ctx := t.Context()

	chainSQL := "WITH RECURSIVE a AS (SELECT * FROM b), b AS (SELECT * FROM (SELECT * FROM c)), c AS (SELECT 1 AS n) SELECT * FROM a;"
	const chainURI = "file:///v2_2_rec_chain.sql"
	require.NoError(t, eng.OpenDocument(chainURI, chainSQL, 1, nil))

	li := syntax.NewLineIndex(chainSQL)
	defB, err := eng.Definition(ctx, chainURI, reproPosAt(t, chainSQL, "b), b AS"))
	require.NoError(t, err)
	require.Len(t, defB, 1)
	assert.Equal(t, li.PositionAt(strings.Index(chainSQL, "b AS (")), defB[0].Range.Start)

	defC, err := eng.Definition(ctx, chainURI, reproPosAt(t, chainSQL, "c)), c AS"))
	require.NoError(t, err)
	require.Len(t, defC, 1)
	assert.Equal(t, li.PositionAt(strings.Index(chainSQL, "c AS (")), defC[0].Range.Start)

	dt, err := eng.DocumentTables(ctx, chainURI, nil)
	require.NoError(t, err)
	assert.Empty(t, formatValidationDocTables(dt), "forward CTEs b and c in WITH RECURSIVE must not leak as catalog tables")

	// Control: non-recursive WITH forward reference must NOT resolve.
	nonRecSQL := "WITH a AS (SELECT * FROM b), b AS (SELECT 1 AS n) SELECT * FROM a;"
	const nonRecURI = "file:///v2_2_nonrec.sql"
	require.NoError(t, eng.OpenDocument(nonRecURI, nonRecSQL, 1, nil))

	defIllegal, err := eng.Definition(ctx, nonRecURI, reproPosAt(t, nonRecSQL, "b), b AS"))
	require.NoError(t, err)
	assert.Empty(t, defIllegal)

	dtNonRec, err := eng.DocumentTables(ctx, nonRecURI, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"0 read my-proj.analytics.b"}, formatValidationDocTables(dtNonRec))

	// P2-4: pipe `|> WITH` / `|> WITH RECURSIVE` must not bind earlier `FROM` table.
	for i, sql := range []string{
		"FROM early_ref |> WITH early_ref AS (SELECT 1 AS id) |> SELECT *;",
		"FROM early_ref |> WITH RECURSIVE early_ref AS (SELECT 1 AS id UNION ALL SELECT id + 1 FROM early_ref WHERE id < 2) |> SELECT *;",
	} {
		uri := fmt.Sprintf("file:///p2_4_pipe_with_%d.sql", i)
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))
		dtPipe, pErr := eng.DocumentTables(ctx, uri, nil)
		require.NoError(t, pErr)
		assert.Equal(t, []string{"0 read my-proj.analytics.early_ref"}, formatValidationDocTables(dtPipe), sql)
	}
}

func TestV2_3_DocumentTablesAliasResolutionAndPipeArrayJoins(t *testing.T) {
	t.Parallel()

	store, eng := newReproEngine(t, false)
	for _, tbl := range []string{"events", "orders", "src"} {
		store.PutTable(&catalog.TableMeta{
			Ref:  catalog.TableRef{Project: "my-proj", Dataset: "demo", Table: tbl},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64"},
				{Name: "items", Type: "ARRAY<INT64>"},
			},
		})
	}
	ctx := t.Context()

	cases := []struct {
		name string
		sql  string
		want []string
	}{
		{
			name: "UPDATE target alias matches dataset",
			sql:  "UPDATE demo.events AS demo SET id = s.id FROM demo.src AS s WHERE demo.id = s.id;",
			want: []string{"0 write my-proj.demo.events", "0 read my-proj.demo.events", "0 read my-proj.demo.src"},
		},
		{
			name: "MERGE target alias matches dataset",
			sql:  "MERGE demo.events AS demo USING demo.src AS s ON demo.id = s.id WHEN MATCHED THEN DELETE;",
			want: []string{"0 write my-proj.demo.events", "0 read my-proj.demo.events", "0 read my-proj.demo.src"},
		},
		{
			name: "derived table before JOIN AS demo keeps inner demo.orders",
			sql:  "SELECT * FROM (SELECT id FROM demo.orders) AS sub JOIN demo.events AS demo ON sub.id = demo.id;",
			want: []string{"0 read my-proj.demo.orders", "0 read my-proj.demo.events"},
		},
		{
			name: "derived table after FROM AS demo keeps inner demo.orders",
			sql:  "SELECT * FROM demo.events AS demo JOIN (SELECT id FROM demo.orders) AS sub ON demo.id = sub.id;",
			want: []string{"0 read my-proj.demo.events", "0 read my-proj.demo.orders"},
		},
		{
			name: "pipe implicit array CROSS JOIN excluded",
			sql:  "WITH seed AS (SELECT [1, 2] AS items) FROM seed AS s |> CROSS JOIN s.items AS item;",
			want: []string{},
		},
		{
			name: "correlated subquery in ON clause still excludes outer array ref",
			sql:  "SELECT * FROM demo.events AS ev JOIN demo.src AS s ON EXISTS (SELECT 1 FROM ev.items);",
			want: []string{"0 read my-proj.demo.events", "0 read my-proj.demo.src"},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			uri := fmt.Sprintf("file:///v2_3_%d.sql", i)
			require.NoError(t, eng.OpenDocument(uri, tc.sql, 1, nil))
			dt, err := eng.DocumentTables(ctx, uri, nil)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, formatValidationDocTables(dt))
		})
	}
}

func TestV2_4_DocumentTablesSingleBacktickSessionTempLifecycle(t *testing.T) {
	t.Parallel()

	store, eng := newReproEngine(t, false)
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "events"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64"},
		},
	})
	ctx := t.Context()

	sql := strings.Join([]string{
		"CREATE TEMP TABLE events AS SELECT 1 AS id;",
		"SELECT id FROM `_SESSION.events`;",
		"DROP TABLE `_SESSION.events`;",
		"SELECT id FROM events;",
	}, "\n")
	const uri = "file:///v2_4_single_bt.sql"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

	dt, err := eng.DocumentTables(ctx, uri, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"3 read my-proj.analytics.events"}, formatValidationDocTables(dt))

	// P2-5: standalone _SESSION references (2-part, single-backtick, 3-part, unparsed)
	// and `CREATE TABLE _SESSION.<name>` without TEMP keyword must never leak as catalog tables.
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"standalone_unquoted", "SELECT a FROM _SESSION.events;"},
		{"standalone_single_bt", "SELECT a FROM `_SESSION.events`;"},
		{"standalone_3part_bt", "SELECT a FROM `my-proj._SESSION.events`;"},
		{"standalone_2tok_proj_session", "SELECT a FROM `my-proj._SESSION`.events;"},
		{"create_table_session_no_temp_kw", "CREATE TABLE `_SESSION.events` (a INT64);\nSELECT a FROM events;"},
		{"unparsed_standalone_single_bt", "SELECT a FROM `_SESSION.events` WHERE ((( +"},
	} {
		u := "file:///p2_5_" + tc.name + ".sql"
		require.NoError(t, eng.OpenDocument(u, tc.sql, 1, nil))
		res, dErr := eng.DocumentTables(ctx, u, nil)
		require.NoError(t, dErr)
		assert.Empty(t, formatValidationDocTables(res), tc.name)
	}
}

func TestV2_6_PipeCompletionInsideUnclosedParens(t *testing.T) {
	t.Parallel()

	_, eng := newReproEngine(t, false)
	ctx := t.Context()

	t.Run("unclosed WHERE paren preserves EXTEND column", func(t *testing.T) {
		t.Parallel()
		const sql = "FROM orders |> EXTEND (id + 1) AS next_id |> WHERE (next_id > 0 AND "
		const uri = "file:///v2_6_where_paren.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))
		cl, err := eng.Complete(ctx, uri, reproPosAfter(t, sql, "AND "))
		require.NoError(t, err)
		assert.Contains(t, reproFieldLabels(cl), "next_id")
	})

	t.Run("unclosed AGGREGATE SUM paren preserves RENAME column", func(t *testing.T) {
		t.Parallel()
		const sql = "FROM orders |> RENAME user_id AS uid |> AGGREGATE SUM("
		const uri = "file:///v2_6_agg_sum.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))
		cl, err := eng.Complete(ctx, uri, reproPosAfter(t, sql, "SUM("))
		require.NoError(t, err)
		fields := reproFieldLabels(cl)
		assert.Contains(t, fields, "uid")
		assert.NotContains(t, fields, "user_id")
	})

	t.Run("enclosing subquery does not leak outer pipe stage columns", func(t *testing.T) {
		t.Parallel()
		const sql = "FROM orders |> EXTEND (id + 1) AS next_id |> WHERE id IN (SELECT  FROM customers)"
		const uri = "file:///v2_6_subquery_barrier.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))
		cl, err := eng.Complete(ctx, uri, reproPosAfter(t, sql, "IN (SELECT "))
		require.NoError(t, err)
		fields := reproFieldLabels(cl)
		assert.Contains(t, fields, "cid")
		assert.Contains(t, fields, "cname")
	})

	t.Run("P2-6 TRIM(FROM and values/table column names preserve pipe columns", func(t *testing.T) {
		t.Parallel()

		const sqlValues = "FROM orders |> EXTEND id + 1 AS values |> WHERE (values > 0 AND "
		const uriValues = "file:///p2_6_values.sql"
		require.NoError(t, eng.OpenDocument(uriValues, sqlValues, 1, nil))
		clValues, err := eng.Complete(ctx, uriValues, reproPosAfter(t, sqlValues, "AND "))
		require.NoError(t, err)
		assert.Contains(t, reproFieldLabels(clValues), "values")

		const sqlTable = "FROM customers |> EXTEND cname AS `table` |> WHERE COALESCE(table, "
		const uriTable = "file:///p2_6_table_col.sql"
		require.NoError(t, eng.OpenDocument(uriTable, sqlTable, 1, nil))
		clTable, err := eng.Complete(ctx, uriTable, reproPosAfter(t, sqlTable, ", "))
		require.NoError(t, err)
		assert.Contains(t, reproFieldLabels(clTable), "table")

		const sqlTrim = "FROM customers |> RENAME cname AS trimmed_src |> EXTEND TRIM(FROM "
		const uriTrim = "file:///p2_6_trim_from.sql"
		require.NoError(t, eng.OpenDocument(uriTrim, sqlTrim, 1, nil))
		clTrim, err := eng.Complete(ctx, uriTrim, reproPosAfter(t, sqlTrim, "TRIM(FROM "))
		require.NoError(t, err)
		assert.Contains(t, reproFieldLabels(clTrim), "trimmed_src")
		assert.NotContains(t, reproFieldLabels(clTrim), "cname")
	})

	t.Run("P2-6 parenthesized set-op subquery does not leak outer pipe columns", func(t *testing.T) {
		t.Parallel()

		const sql = "FROM orders |> EXTEND (id + 1) AS next_id |> WHERE id IN ((SELECT cid FROM customers) UNION ALL SELECT  FROM customers"
		const uri = "file:///p2_6_union_subquery.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))
		cl, err := eng.Complete(ctx, uri, reproPosAfter(t, sql, "UNION ALL SELECT "))
		require.NoError(t, err)
		fields := reproFieldLabels(cl)
		assert.Contains(t, fields, "cid")
		assert.NotContains(t, fields, "next_id")
	})
}

func TestV2_7_DefinitionOnSessionDropAlterAndBacktickFallback(t *testing.T) {
	t.Parallel()

	_, eng := newReproEngine(t, false)
	ctx := t.Context()

	sql := strings.Join([]string{
		"CREATE TEMP TABLE sample_items (n INT64);",
		"ALTER TABLE _SESSION.sample_items ADD COLUMN extra STRING;",
		"DROP TABLE _SESSION.sample_items;",
		"CREATE TEMP TABLE sample_items (m STRING);",
		"SELECT m FROM `_SESSION`.sample_items WHERE ((( +",
	}, "\n")
	const uri = "file:///v2_7_session_ddl_and_bt.sql"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

	li := syntax.NewLineIndex(sql)
	decl1 := li.PositionAt(strings.Index(sql, "sample_items (n INT64)"))
	decl2 := li.PositionAt(strings.Index(sql, "sample_items (m STRING)"))

	defAlter, err := eng.Definition(ctx, uri, reproPosAt(t, sql, "sample_items ADD COLUMN"))
	require.NoError(t, err)
	require.Len(t, defAlter, 1)
	assert.Equal(t, decl1, defAlter[0].Range.Start)

	defDrop, err := eng.Definition(ctx, uri, reproPosAt(t, sql, "sample_items;\nCREATE TEMP TABLE sample_items (m"))
	require.NoError(t, err)
	require.Len(t, defDrop, 1)
	assert.Equal(t, decl1, defDrop[0].Range.Start)

	defFallbackBT, err := eng.Definition(ctx, uri, reproPosAt(t, sql, "sample_items WHERE ((( +"))
	require.NoError(t, err)
	require.Len(t, defFallbackBT, 1)
	assert.Equal(t, decl2, defFallbackBT[0].Range.Start)

	// P3-1: unparsed single-backtick `_SESSION.sample_items` and 3-part `` `my-proj`._SESSION.sample_items ``.
	sql2 := strings.Join([]string{
		"CREATE TEMP TABLE sample_items (n INT64);",
		"SELECT n FROM `_SESSION.sample_items` WHERE ((( +;",
		"SELECT n FROM `my-proj`._SESSION.sample_items WHERE ((( +;",
		"SELECT n FROM `my-proj._SESSION`.sample_items WHERE ((( +",
	}, "\n")
	const uri2 = "file:///p3_1_unparsed_session.sql"
	require.NoError(t, eng.OpenDocument(uri2, sql2, 1, nil))
	li2 := syntax.NewLineIndex(sql2)
	declP3 := li2.PositionAt(strings.Index(sql2, "sample_items (n INT64)"))

	for _, tc := range []struct {
		name   string
		needle string
	}{
		{"single_bt_unparsed", "sample_items` WHERE"},
		{"three_part_unparsed", "_SESSION.sample_items WHERE ((( +;"},
		{"two_tok_proj_session_unparsed", "._SESSION`.sample_items WHERE ((( +"},
	} {
		off := strings.Index(sql2, tc.needle)
		require.GreaterOrEqual(t, off, 0, tc.name)
		// Position on `sample_items`.
		siOff := off + strings.Index(tc.needle, "sample_items")
		defs, dErr := eng.Definition(ctx, uri2, li2.PositionAt(siOff))
		require.NoError(t, dErr, tc.name)
		require.Len(t, defs, 1, tc.name)
		assert.Equal(t, declP3, defs[0].Range.Start, tc.name)
	}
}
