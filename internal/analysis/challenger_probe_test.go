package analysis_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
)

// TestChallenger_P202_HoverUnparsedTempAndAlteredTable verifies that hovering a
// temporary table (including after CREATE OR REPLACE / ALTER TABLE) in an
// incomplete/unparsed statement resolves the active temp-table schema rather
// than falling back to a permanent catalog table of the same name.
func TestChallenger_P202_HoverUnparsedTempAndAlteredTable(t *testing.T) {
	t.Parallel()

	store, eng := newReproEngine(t, false)
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "tbl"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "perm_col", Type: "BOOL"},
		},
	})

	sql := strings.Join([]string{
		"CREATE TEMP TABLE tbl (a INT64);",
		"SELECT x. FROM tbl AS x;",
		"DROP TABLE tbl;",
		"CREATE TEMP TABLE _SESSION.tbl (b STRING);",
		"ALTER TABLE tbl ADD COLUMN c FLOAT64;",
		"SELECT z. FROM tbl AS z;",
	}, "\n")
	const uri = "file:///challenger_p202_hover.sql"
	require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

	ctx := t.Context()

	hov1, err := eng.Hover(ctx, uri, reproPosAt(t, sql, "tbl AS x"))
	require.NoError(t, err)
	require.NotNil(t, hov1)
	assert.Contains(t, hov1.Contents.Value, "`a`")
	assert.NotContains(t, hov1.Contents.Value, "`perm_col`")

	hov2, err := eng.Hover(ctx, uri, reproPosAt(t, sql, "tbl AS z"))
	require.NoError(t, err)
	require.NotNil(t, hov2)
	assert.Contains(t, hov2.Contents.Value, "`b`")
	assert.Contains(t, hov2.Contents.Value, "`c`")
	assert.NotContains(t, hov2.Contents.Value, "`perm_col`")
}

// TestChallenger_P203_PipeCompletionEdgeCases verifies pipe-syntax completion
// when a subquery references an outer WITH CTE, when |> AS shadows a FROM
// alias, and when |> DROP removes a STRUCT column before alias.struct. access.
func TestChallenger_P203_PipeCompletionEdgeCases(t *testing.T) {
	t.Parallel()

	store, eng := newReproEngine(t, false)
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "nested_orders"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64"},
			{
				Name: "meta",
				Type: "STRUCT",
				Fields: []catalog.ColumnMeta{
					{Name: "k", Type: "STRING"},
					{Name: "v", Type: "INT64"},
				},
			},
		},
	})
	ctx := t.Context()

	t.Run("subquery inside pipe referencing earlier CTE", func(t *testing.T) {
		t.Parallel()

		const sql = "WITH base AS (SELECT id AS bid, user_id AS buid FROM orders)\nSELECT * FROM (\n  FROM base\n  |> RENAME buid AS uid\n  |> SELECT "
		const uri = "file:///challenger_p203_cte_subq.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		cl, err := eng.Complete(ctx, uri, reproPosAfter(t, sql, "|> SELECT "))
		require.NoError(t, err)
		assert.Contains(t, reproFieldLabels(cl), "uid")
	})

	t.Run("alias shadowed by |> AS does not leak pre-AS table columns", func(t *testing.T) {
		t.Parallel()

		const sql = "FROM orders AS o\n|> RENAME user_id AS uid\n|> AS aliased\n|> SELECT o."
		const uri = "file:///challenger_p203_as_shadow.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		cl, err := eng.Complete(ctx, uri, reproPosAfter(t, sql, "SELECT o."))
		require.NoError(t, err)
		got := reproFieldLabels(cl)
		assert.NotContains(t, got, "user_id")
		assert.NotContains(t, got, "amount")
	})

	t.Run("dropped struct column does not complete alias.struct. fields", func(t *testing.T) {
		t.Parallel()

		const sql = "FROM nested_orders AS o\n|> DROP meta\n|> SELECT o.meta."
		const uri = "file:///challenger_p203_drop_struct.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		cl, err := eng.Complete(ctx, uri, reproPosAfter(t, sql, "SELECT o.meta."))
		require.NoError(t, err)
		assert.NotContains(t, reproFieldLabels(cl), "k")
	})
}

// TestChallenger_P204_ForLoopOuterVarAndNestedStructCompletion verifies dot
// completion on outer FOR...IN loop variables inside nested loops and on
// nested STRUCT fields of FOR...IN loop records.
func TestChallenger_P204_ForLoopOuterVarAndNestedStructCompletion(t *testing.T) {
	t.Parallel()

	_, eng := newReproEngine(t, false)
	ctx := t.Context()

	t.Run("nested FOR loops referencing outer loop var", func(t *testing.T) {
		t.Parallel()

		const sql = "FOR outer_rec IN (SELECT id AS outer_id FROM orders) DO\n" +
			"  FOR inner_rec IN (SELECT cid AS inner_id FROM customers) DO\n" +
			"    SELECT outer_rec.\n" +
			"  END FOR;\n" +
			"END FOR;"
		const uri = "file:///challenger_p204_outer.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		cl, err := eng.Complete(ctx, uri, reproPosAfter(t, sql, "SELECT outer_rec."))
		require.NoError(t, err)
		got := reproLabels(cl)
		assert.Contains(t, got, "outer_id")
		assert.NotContains(t, got, "ABS")
	})

	t.Run("FOR loop nested struct field completion", func(t *testing.T) {
		t.Parallel()

		const sql = "FOR rec IN (SELECT STRUCT(1 AS sx) AS st FROM orders) DO\n  SELECT rec.st.\nEND FOR;"
		const uri = "file:///challenger_p204_struct.sql"
		require.NoError(t, eng.OpenDocument(uri, sql, 1, nil))

		cl, err := eng.Complete(ctx, uri, reproPosAfter(t, sql, "SELECT rec.st."))
		require.NoError(t, err)
		assert.Contains(t, reproLabels(cl), "sx")
	})
}
