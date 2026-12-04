package analysis_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
)

func newRecheckTestEngine(t *testing.T, tables []*catalog.TableMeta, diagEnabled bool) *analysis.Engine {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "my-proj"
	opts.DefaultDataset = "analytics"
	opts.CacheDir = ""
	opts.BigQueryAPIEnabled = false
	opts.DiagnosticsEnabled = diagEnabled
	opts.CostEstimationEnabled = false

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	for _, meta := range tables {
		store.PutTable(meta)
	}

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	return eng
}

func tableNames(refs []catalog.TableRef) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, r.FullName())
	}

	return out
}

func TestSnapshotSemanticFailuresFastPathZeroAlloc(t *testing.T) {
	// AllocsPerRun must not run in parallel with unrelated allocating tests.
	eng := newRecheckTestEngine(t, []*catalog.TableMeta{
		{
			Ref:    catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "orders"},
			Schema: []catalog.ColumnMeta{{Name: "amount", Type: "INT64"}},
		},
	}, true)

	const uri = "file:///clean.sql"
	require.NoError(t, eng.OpenDocument(uri, "SELECT amount FROM orders", 1, nil))

	snap, err := eng.Snapshot(uri)
	require.NoError(t, err)
	require.Nil(t, snap.SemanticFailures())

	allocs := testing.AllocsPerRun(100, func() {
		if f := snap.SemanticFailures(); f != nil {
			t.Fatalf("expected nil, got %v", f)
		}
	})
	assert.Zero(t, allocs, "clean snapshots must allocate zero bytes in SemanticFailures")

	// Diagnostics disabled also returns nil with zero allocations.
	engOff := newRecheckTestEngine(t, []*catalog.TableMeta{
		{
			Ref:    catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "orders"},
			Schema: []catalog.ColumnMeta{{Name: "amount", Type: "INT64"}},
		},
	}, false)
	require.NoError(t, engOff.OpenDocument(uri, "SELECT missing_col FROM orders", 1, nil))

	snapOff, err := engOff.Snapshot(uri)
	require.NoError(t, err)
	require.Nil(t, snapOff.SemanticFailures())

	allocsOff := testing.AllocsPerRun(100, func() {
		if f := snapOff.SemanticFailures(); f != nil {
			t.Fatalf("expected nil, got %v", f)
		}
	})
	assert.Zero(t, allocsOff, "diagnostics-disabled snapshots must allocate zero bytes")
}

func TestSnapshotSemanticFailuresReadTablesAndExclusions(t *testing.T) {
	t.Parallel()

	tables := []*catalog.TableMeta{
		{
			Ref: catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "orders"},
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64"},
				{Name: "amount", Type: "INT64"},
				{Name: "tags", Type: "STRING", Mode: "REPEATED"},
			},
		},
		{
			Ref: catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "users"},
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64"},
				{Name: "name", Type: "STRING"},
			},
		},
		{
			Ref: catalog.TableRef{Project: "my-proj", Dataset: "analytics", Table: "dst"},
			Schema: []catalog.ColumnMeta{
				{Name: "id", Type: "INT64"},
			},
		},
	}

	t.Run("join subquery CTE unnest correlated alias deduplicated", func(t *testing.T) {
		t.Parallel()

		eng := newRecheckTestEngine(t, tables, true)
		sql := `
WITH active AS (
  SELECT id FROM orders
)
SELECT a.id, u.missing_col, tag
FROM active AS a
JOIN users AS u ON a.id = u.id
JOIN orders AS o ON o.id = u.id
CROSS JOIN UNNEST(o.tags) AS tag
WHERE u.id IN (SELECT id FROM users)
`
		require.NoError(t, eng.OpenDocument("file:///join.sql", sql, 1, nil))
		snap, err := eng.Snapshot("file:///join.sql")
		require.NoError(t, err)

		failures := snap.SemanticFailures()
		require.Len(t, failures, 1)
		assert.NotEmpty(t, failures[0].Messages)
		assert.Equal(t, []string{
			"my-proj.analytics.orders",
			"my-proj.analytics.users",
		}, tableNames(failures[0].ReadTables))
	})

	t.Run("write-only targets excluded while DML read targets included", func(t *testing.T) {
		t.Parallel()

		eng := newRecheckTestEngine(t, tables, true)
		sql := `
INSERT INTO dst (id) SELECT missing_col FROM orders;
UPDATE dst SET id = missing_col WHERE id > 0;
DELETE FROM dst WHERE missing_col = 1;
`
		require.NoError(t, eng.OpenDocument("file:///dml.sql", sql, 1, nil))
		snap, err := eng.Snapshot("file:///dml.sql")
		require.NoError(t, err)

		failures := snap.SemanticFailures()
		require.Len(t, failures, 3)
		assert.Equal(t, []string{"my-proj.analytics.orders"}, tableNames(failures[0].ReadTables), "INSERT target is write-only")
		assert.Equal(t, []string{"my-proj.analytics.dst"}, tableNames(failures[1].ReadTables), "UPDATE reads its target")
		assert.Equal(t, []string{"my-proj.analytics.dst"}, tableNames(failures[2].ReadTables), "DELETE reads its target")
	})

	t.Run("temp tables and script overlays excluded", func(t *testing.T) {
		t.Parallel()

		eng := newRecheckTestEngine(t, tables, true)
		sql := `
CREATE TEMP TABLE tmp_orders AS SELECT id FROM orders;
CREATE TABLE staged AS SELECT id FROM users;
SELECT missing_col FROM tmp_orders;
SELECT missing_col FROM staged;
SELECT missing_col FROM orders;
`
		require.NoError(t, eng.OpenDocument("file:///script.sql", sql, 1, nil))
		snap, err := eng.Snapshot("file:///script.sql")
		require.NoError(t, err)

		failures := snap.SemanticFailures()
		require.Len(t, failures, 3)
		assert.Empty(t, failures[0].ReadTables, "temp table must be skipped")
		assert.Empty(t, failures[1].ReadTables, "script overlay table must be skipped")
		assert.Equal(t, []string{"my-proj.analytics.orders"}, tableNames(failures[2].ReadTables))
	})

	t.Run("procedural BEGIN END InnerResults handled and local temp skipped", func(t *testing.T) {
		t.Parallel()

		eng := newRecheckTestEngine(t, tables, true)
		sql := `
BEGIN
  CREATE TEMP TABLE local_tmp AS SELECT id FROM orders;
  SELECT missing_col FROM local_tmp JOIN users ON local_tmp.id = users.id;
END;
`
		require.NoError(t, eng.OpenDocument("file:///proc.sql", sql, 1, nil))
		snap, err := eng.Snapshot("file:///proc.sql")
		require.NoError(t, err)

		failures := snap.SemanticFailures()
		require.Len(t, failures, 1)
		assert.NotEmpty(t, failures[0].Messages)
		assert.Equal(t, []string{
			"my-proj.analytics.orders",
			"my-proj.analytics.users",
		}, tableNames(failures[0].ReadTables))
	})

	t.Run("syntax errors and unresolved tables return nil", func(t *testing.T) {
		t.Parallel()

		eng := newRecheckTestEngine(t, tables, true)
		require.NoError(t, eng.OpenDocument("file:///syntax.sql", "SELECT FROM WHERE", 1, nil))
		snapSyn, err := eng.Snapshot("file:///syntax.sql")
		require.NoError(t, err)
		assert.Nil(t, snapSyn.SemanticFailures())

		require.NoError(t, eng.OpenDocument("file:///unresolved.sql", "SELECT missing_col FROM unknown_table", 1, nil))
		snapUnres, err := eng.Snapshot("file:///unresolved.sql")
		require.NoError(t, err)
		assert.Nil(t, snapUnres.SemanticFailures())
	})
}
