package sqlir_test

import (
	"reflect"
	"sync"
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

type resolvedTestHarness struct {
	store *catalog.Store
	po    *googlesql.ParserOptions
	ao    *googlesql.AnalyzerOptions
	tf    *googlesql.TypeFactory
}

func newResolvedTestHarness(t *testing.T) *resolvedTestHarness {
	t.Helper()

	require.NoError(t, wasm.Init())

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	seedResolvedTestTables(store)

	po, err := wasm.NewParserOptions()
	require.NoError(t, err)

	ao, tf, err := wasm.NewAnalyzerOptions()
	require.NoError(t, err)

	return &resolvedTestHarness{
		store: store,
		po:    po,
		ao:    ao,
		tf:    tf,
	}
}

func seedResolvedTestTables(store *catalog.Store) {
	orderBytes := catalog.FlexInt64(10 << 30)
	store.PutTable(&catalog.TableMeta{
		Ref:      catalog.TableRef{Project: "proj", Dataset: "ds", Table: "orders"},
		Type:     catalog.TableTypeTable,
		NumBytes: &orderBytes,
		TimePartitioning: &catalog.TimePartitioning{
			Type:  "DAY",
			Field: "order_ts",
		},
		Schema: []catalog.ColumnMeta{
			{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "small_id", Type: "INT32", Mode: catalog.ModeRequired},
			{Name: "order_ts", Type: "TIMESTAMP", Mode: catalog.ModeRequired},
			{Name: "ship_ts", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
			{Name: "status", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "tags", Type: "STRING", Mode: catalog.ModeRepeated},
		},
	})

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "raw_logs"},
		Type: catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{
			Type:                   "DAY",
			RequirePartitionFilter: true,
		},
		Schema: []catalog.ColumnMeta{
			{Name: "msg", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "ts_col", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	})

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "accounts"},
		Type: catalog.TableTypeTable,
		Clustering: &catalog.ClusteringInfo{
			Fields: []string{"tenant_id", "region", "tier"},
		},
		Schema: []catalog.ColumnMeta{
			{Name: "tenant_id", Type: "STRING", Mode: catalog.ModeRequired},
			{Name: "region", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "tier", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "plan", Type: "STRING", Mode: catalog.ModeNullable},
		},
	})

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "telemetry"},
		Type: catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{
			Type:  "DAY",
			Field: "event_dt",
		},
		Clustering: &catalog.ClusteringInfo{
			Fields: []string{"ctx.org_id", "kind"},
		},
		Schema: []catalog.ColumnMeta{
			{Name: "event_dt", Type: "DATE", Mode: catalog.ModeRequired},
			{Name: "kind", Type: "STRING", Mode: catalog.ModeNullable},
			{
				Name: "ctx",
				Type: "STRUCT",
				Mode: catalog.ModeNullable,
				Fields: []catalog.ColumnMeta{
					{Name: "org_id", Type: "INT64", Mode: catalog.ModeRequired},
					{
						Name: "nested",
						Type: "STRUCT",
						Mode: catalog.ModeNullable,
						Fields: []catalog.ColumnMeta{
							{Name: "team", Type: "STRING", Mode: catalog.ModeNullable},
						},
					},
				},
			},
		},
	})

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "orgs"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "org_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "tenant_id", Type: "STRING", Mode: catalog.ModeRequired},
			{Name: "nullable_tenant_id", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "created_ts", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	})

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "range_tbl"},
		Type: catalog.TableTypeTable,
		RangePartitioning: &catalog.RangePartitioning{
			Field: "bucket_id",
			Range: &catalog.IntRange{Start: 0, End: 100, Interval: 10},
		},
		Schema: []catalog.ColumnMeta{
			{Name: "bucket_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "small_bucket", Type: "INT32", Mode: catalog.ModeRequired},
			{Name: "valid_range", Type: "RANGE", Mode: catalog.ModeNullable, RangeElementType: &catalog.RangeElementType{Type: "DATE"}},
		},
	})

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "ext_events"},
		Type: catalog.TableTypeExternal,
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
		},
	})

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "events_*"},
		Type: catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{
			Type:  "DAY",
			Field: "event_dt",
		},
		Clustering: &catalog.ClusteringInfo{
			Fields: []string{"tenant_id"},
		},
		Schema: []catalog.ColumnMeta{
			{Name: "event_dt", Type: "DATE", Mode: catalog.ModeRequired},
			{Name: "tenant_id", Type: "STRING", Mode: catalog.ModeRequired},
		},
	})

	store.PutTable(&catalog.TableMeta{
		Ref:                    catalog.TableRef{Project: "proj", Dataset: "ds", Table: "strict_wild_*"},
		Type:                   catalog.TableTypeTable,
		RequirePartitionFilter: true,
		TimePartitioning: &catalog.TimePartitioning{
			Type:                   "DAY",
			Field:                  "event_dt",
			RequirePartitionFilter: true,
		},
		Schema: []catalog.ColumnMeta{
			{Name: "event_dt", Type: "DATE", Mode: catalog.ModeRequired},
		},
	})

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "ts_clustered"},
		Type: catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{
			Type:  "DAY",
			Field: "event_ts",
		},
		Clustering: &catalog.ClusteringInfo{
			Fields: []string{"event_ts"},
		},
		Schema: []catalog.ColumnMeta{
			{Name: "event_ts", Type: "TIMESTAMP", Mode: catalog.ModeRequired},
		},
	})

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "strict_nested"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{
				Name: "req_ctx",
				Type: "STRUCT",
				Mode: catalog.ModeRequired,
				Fields: []catalog.ColumnMeta{
					{Name: "req_id", Type: "INT64", Mode: catalog.ModeRequired},
					{Name: "opt_label", Type: "STRING", Mode: catalog.ModeNullable},
				},
			},
		},
	})

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "range_date_tbl"},
		Type: catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{
			Type:  "DAY",
			Field: "dt",
		},
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "dt", Type: "DATE", Mode: catalog.ModeRequired},
			{Name: "valid_range", Type: "RANGE", Mode: catalog.ModeNullable, RangeElementType: &catalog.RangeElementType{Type: "DATE"}},
			{Name: "other_range", Type: "RANGE", Mode: catalog.ModeNullable, RangeElementType: &catalog.RangeElementType{Type: "DATE"}},
		},
	})
}

func (h *resolvedTestHarness) analyzeSQL(t *testing.T, sql string) (*sqlir.FlatAST, *googlesql.AnalyzerOutput, *catalog.Catalog) {
	t.Helper()

	tokens, mask := syntax.ScanWithFlags(sql)

	type bundle struct {
		poOut *googlesql.ParserOutput
		aoOut *googlesql.AnalyzerOutput
		cat   *catalog.Catalog
	}

	b, err := wasm.WithLockErr(func() (bundle, error) {
		poOut, pErr := googlesql.ParseStatement(sql, h.po)
		if pErr != nil {
			return bundle{}, pErr
		}

		cat, cErr := catalog.NewCatalogForAnalysis(h.store, nil, nil)
		if cErr != nil {
			return bundle{}, cErr
		}

		astStmt, sErr := poOut.Statement()
		if sErr != nil {
			return bundle{}, sErr
		}

		aoOut, aErr := googlesql.AnalyzeStatementFromParserAST(astStmt, h.ao, sql, cat.GoogleSQLCatalog(), h.tf)
		if aErr != nil {
			return bundle{}, aErr
		}

		return bundle{poOut: poOut, aoOut: aoOut, cat: cat}, nil
	})
	require.NoError(t, err, "analyze %q failed", sql)

	astStmt, err := wasm.WithLockErr(func() (googlesql.ASTStatementNode, error) {
		return b.poOut.Statement()
	})
	require.NoError(t, err)

	flatAST, err := sqlir.ExtractFlatAST(sql, astStmt, tokens, mask)
	require.NoError(t, err)

	return flatAST, b.aoOut, b.cat
}

func (h *resolvedTestHarness) ordersMeta(t *testing.T) *catalog.TableMeta {
	t.Helper()
	meta, ok := h.store.GetTable(catalog.TableRef{Project: "proj", Dataset: "ds", Table: "orders"})
	require.True(t, ok)

	return meta
}

func (h *resolvedTestHarness) extractFlat(t *testing.T, sql string) *sqlir.FlatResolved {
	t.Helper()

	flatAST, out, cat := h.analyzeSQL(t, sql)
	fr, err := sqlir.ExtractFlatResolvedOutput(sql, flatAST, out, cat)
	require.NoError(t, err)
	require.NotNil(t, fr)

	return fr
}

func TestFlatResolvedExprNoPointers(t *testing.T) {
	t.Parallel()

	typ := reflect.TypeFor[sqlir.FlatResolvedExpr]()
	for f := range typ.Fields() {
		assert.False(t, containsPointerType(f.Type), "FlatResolvedExpr field %s must not contain pointers", f.Name)
	}
}

func TestFlatResolvedNilAndErrorGuards(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	var typedNilRS *googlesql.ResolvedQueryStmt
	var typedNilOut *googlesql.AnalyzerOutput

	_, err := sqlir.ExtractFlatResolved("", nil, nil, nil)
	require.ErrorIs(t, err, sqlir.ErrNilResolvedNode)

	_, err = sqlir.ExtractFlatResolved("", nil, typedNilRS, nil)
	require.ErrorIs(t, err, sqlir.ErrNilResolvedNode)

	_, err = sqlir.ExtractFlatResolvedLocked("", nil, typedNilRS, nil)
	require.ErrorIs(t, err, sqlir.ErrNilResolvedNode)

	_, err = sqlir.ExtractFlatResolvedOutput("", nil, nil, nil)
	require.ErrorIs(t, err, sqlir.ErrNilAnalyzerOutput)

	_, err = sqlir.ExtractFlatResolvedOutput("", nil, typedNilOut, nil)
	require.ErrorIs(t, err, sqlir.ErrNilAnalyzerOutput)

	_, err = sqlir.ExtractFlatResolvedOutputLocked("", nil, typedNilOut, nil)
	require.ErrorIs(t, err, sqlir.ErrNilAnalyzerOutput)

	// Nil FlatResolved method safety checks.
	var nilFR *sqlir.FlatResolved
	_, ok := nilFR.ScanByID(1)
	assert.False(t, ok)
	assert.Nil(t, nilFR.OriginsForColumn(1))
	assert.Empty(t, nilFR.ColumnMode(1))
	assert.True(t, nilFR.IsColumnNullable(1))
	assert.Empty(t, nilFR.ExprType(0))
	assert.Empty(t, nilFR.ExprBaseType(0))
	assert.Empty(t, nilFR.ExprFunc(0))
	assert.Empty(t, nilFR.ExprText(0))

	emptyFR := &sqlir.FlatResolved{SQL: "x"}
	assert.Equal(t, googlesql.ResolvedNodeKindResolvedNodeKindSwitchMustHaveDefault, emptyFR.ExprKind(sqlir.InvalidNode))
	assert.Empty(t, emptyFR.ExprType(sqlir.InvalidNode))
	assert.Empty(t, emptyFR.ExprBaseType(sqlir.InvalidNode))
	assert.Empty(t, emptyFR.ExprFunc(sqlir.InvalidNode))
	assert.Empty(t, emptyFR.ExprText(sqlir.InvalidNode))
	emptyFR.ForEachExprChild(sqlir.InvalidNode, func(uint32) bool {
		t.Fatal("must not iterate children for InvalidNode")
		return false
	})

	_ = h
}

func TestExtractFlatResolvedEntrypoints(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)
	sql := "SELECT o.order_id, o.status FROM orders AS o WHERE o.order_ts >= TIMESTAMP '2026-03-01'"
	flatAST, out, cat := h.analyzeSQL(t, sql)

	frOut, err := sqlir.ExtractFlatResolvedOutput(sql, flatAST, out, cat)
	require.NoError(t, err)

	rs, err := wasm.WithLockErr(func() (googlesql.ResolvedStatementNode, error) {
		return out.ResolvedStatement()
	})
	require.NoError(t, err)

	frNode, err := sqlir.ExtractFlatResolved(sql, flatAST, rs, cat)
	require.NoError(t, err)

	frLocked, err := wasm.WithLockErr(func() (*sqlir.FlatResolved, error) {
		return sqlir.ExtractFlatResolvedLocked(sql, flatAST, rs, cat)
	})
	require.NoError(t, err)

	frOutLocked, err := wasm.WithLockErr(func() (*sqlir.FlatResolved, error) {
		return sqlir.ExtractFlatResolvedOutputLocked(sql, flatAST, out, cat)
	})
	require.NoError(t, err)

	frNoAST, err := sqlir.ExtractFlatResolved(sql, nil, rs, cat)
	require.NoError(t, err)

	for _, fr := range []*sqlir.FlatResolved{frOut, frNode, frLocked, frOutLocked, frNoAST} {
		require.Len(t, fr.TableScans, 1)
		assert.Equal(t, uint32(1), fr.TableScans[0].ScanID)
		assert.Equal(t, "proj.ds.orders", fr.TableScans[0].FullName)
		assert.True(t, fr.TableScans[0].PartitionSargable)
		assert.Len(t, fr.Exprs, len(frOut.Exprs))
		assert.Len(t, fr.OutputColumns, len(frOut.OutputColumns))
	}
}

func TestFlatResolvedSideTablesAndFutureRuleData(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	t.Run("CTEs, ref counts, set ops, joins, subqueries, output columns, and nullability", func(t *testing.T) {
		t.Parallel()

		sql := `
WITH
  used_cte AS (
    SELECT order_id, status FROM orders WHERE order_ts >= TIMESTAMP '2026-01-01'
  ),
  unused_cte AS (
    SELECT org_id FROM orgs
  )
SELECT u.order_id, u.status, g.nullable_tenant_id
FROM used_cte AS u
INNER JOIN orgs AS g ON u.order_id = g.org_id
WHERE g.tenant_id IN (SELECT tenant_id FROM accounts)
UNION ALL
SELECT order_id, status, NULL AS nullable_tenant_id FROM orders WHERE order_ts >= TIMESTAMP '2026-02-01'
`
		fr := h.extractFlat(t, sql)

		assert.GreaterOrEqual(t, len(fr.TableScans), 4)
		assert.Len(t, fr.WithEntries, 2)
		assert.Equal(t, "used_cte", fr.WithEntries[0].LowerName)
		assert.Equal(t, 1, fr.WithEntries[0].RefCount)
		assert.Equal(t, "unused_cte", fr.WithEntries[1].LowerName)
		assert.Equal(t, 0, fr.WithEntries[1].RefCount)
		assert.Len(t, fr.WithRefs, 1)
		assert.Len(t, fr.SetOps, 1)
		assert.Equal(t, googlesql.ResolvedSetOperationScanEnums_SetOperationTypeUnionAll, fr.SetOps[0].OpType)
		assert.Len(t, fr.SetOps[0].InputColIDLists, 2)
		assert.Len(t, fr.JoinScans, 1)
		assert.Equal(t, googlesql.ResolvedJoinScanEnums_JoinTypeInner, fr.JoinScans[0].JoinType)
		assert.NotEqual(t, sqlir.InvalidNode, fr.JoinScans[0].JoinExprID)
		assert.Len(t, fr.Subqueries, 1)
		assert.Equal(t, googlesql.ResolvedSubqueryExprEnums_SubqueryTypeIn, fr.Subqueries[0].SubqueryType)
		assert.NotEqual(t, sqlir.InvalidNode, fr.Subqueries[0].InExprID)
		assert.Len(t, fr.OutputColumns, 3)

		// Verify NULL literal and non-null vs nullable ColRefs.
		foundNull := false
		for _, lit := range fr.Literals {
			if lit.IsNull {
				foundNull = true
				break
			}
		}
		assert.True(t, foundNull)

		var sawRequired, sawNullable bool
		for _, cr := range fr.ColRefs {
			if cr.Name == "order_id" && !cr.Nullable() {
				sawRequired = true
			}
			if cr.Name == "nullable_tenant_id" && cr.Nullable() {
				sawNullable = true
			}
		}
		assert.True(t, sawRequired)
		assert.True(t, sawNullable)
	})

	t.Run("ArrayScans recorded separately and excluded from prunable ColOrigins", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT t FROM orders, UNNEST(orders.tags) AS t WITH OFFSET AS off WHERE order_ts >= TIMESTAMP '2026-01-01'"
		fr := h.extractFlat(t, sql)

		require.Len(t, fr.ArrayScans, 1)
		arr := fr.ArrayScans[0]
		assert.NotZero(t, arr.ElemColID)
		assert.NotZero(t, arr.OffsetColID)
		assert.NotEqual(t, sqlir.InvalidNode, arr.ArrayExprID)
		assert.Empty(t, fr.OriginsForColumn(arr.ElemColID), "UNNEST elements must not enter prunable ColOrigins")
	})

	t.Run("External table scan and FOR SYSTEM_TIME AS OF", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT e.id, o.order_id FROM ext_events AS e JOIN orders AS o FOR SYSTEM_TIME AS OF TIMESTAMP '2026-01-01 00:00:00 UTC' ON e.id = o.order_id"
		fr := h.extractFlat(t, sql)

		require.Len(t, fr.TableScans, 2)
		assert.Equal(t, catalog.TableTypeExternal, fr.TableScans[0].Meta.Type)
		assert.True(t, fr.TableScans[1].ForSystemTime)
	})

	t.Run("MergeStmts and InsertStmts extraction", func(t *testing.T) {
		t.Parallel()

		mergeSQL := `
MERGE INTO accounts AS t
USING orgs AS s
ON t.tenant_id = s.tenant_id
WHEN MATCHED THEN UPDATE SET plan = 'PRO'
WHEN NOT MATCHED BY SOURCE THEN DELETE
`
		frMerge := h.extractFlat(t, mergeSQL)
		require.Len(t, frMerge.MergeStmts, 1)
		assert.Equal(t, uint32(1), frMerge.MergeStmts[0].TargetScanID)
		assert.True(t, frMerge.MergeStmts[0].HasNotMatchedBySourceDelete)
		assert.True(t, frMerge.MergeStmts[0].HasUnguardedNotMatchedBySourceDelete)

		mergeGuardedSQL := `
MERGE INTO accounts AS t
USING orgs AS s
ON t.tenant_id = s.tenant_id
WHEN NOT MATCHED BY SOURCE AND t.region = 'US' THEN DELETE
`
		frGuarded := h.extractFlat(t, mergeGuardedSQL)
		require.Len(t, frGuarded.MergeStmts, 1)
		assert.True(t, frGuarded.MergeStmts[0].HasNotMatchedBySourceDelete)
		assert.False(t, frGuarded.MergeStmts[0].HasUnguardedNotMatchedBySourceDelete)

		insertSQL := "INSERT INTO accounts (tenant_id, region, tier, plan) VALUES ('t1', 'US', 'pro', 'A')"
		frInsert := h.extractFlat(t, insertSQL)
		require.Len(t, frInsert.InsertStmts, 1)
		assert.Equal(t, uint32(1), frInsert.InsertStmts[0].TargetScanID)
		assert.True(t, frInsert.InsertStmts[0].HasExplicitColumns)
		assert.Equal(t, 4, frInsert.InsertStmts[0].InsertColCount)
		assert.Equal(t, 1, frInsert.InsertStmts[0].RowCount)
	})

	t.Run("Aggregate and Analytic FunctionCalls and IsValueTable", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT AS STRUCT COUNT(DISTINCT order_id) AS n, ROW_NUMBER() OVER (PARTITION BY status ORDER BY order_ts) AS rn FROM orders WHERE order_ts >= TIMESTAMP '2026-01-01' GROUP BY status, order_ts"
		fr := h.extractFlat(t, sql)

		assert.True(t, fr.IsValueTable)
		var sawAgg, sawAnalytic bool
		for _, fc := range fr.FunctionCalls {
			if fc.IsAggregate && fc.IsDistinct {
				sawAgg = true
			}
			if fc.IsAnalytic {
				sawAnalytic = true
			}
		}
		assert.True(t, sawAgg)
		assert.True(t, sawAnalytic)

		hasGroupBy := false
		for _, cc := range fr.ComputedCols {
			if cc.IsAggregateGroup {
				hasGroupBy = true
				break
			}
		}
		assert.True(t, hasGroupBy)
	})

	t.Run("ExtractFlatResolved with nil catalog still indexes TableScans", func(t *testing.T) {
		t.Parallel()

		sql := "SELECT order_id FROM orders WHERE order_ts >= TIMESTAMP '2026-01-01'"
		flatAST, out, _ := h.analyzeSQL(t, sql)
		fr, err := sqlir.ExtractFlatResolvedOutput(sql, flatAST, out, nil)
		require.NoError(t, err)
		require.Len(t, fr.TableScans, 1)
		assert.Nil(t, fr.TableScans[0].Meta)
		assert.NotEmpty(t, fr.TableScans[0].FullName)
		targets, _ := sqlir.AnalyzeScanTargets(fr)
		assert.Empty(t, targets)
	})

	t.Run("UPDATE and DELETE predicate roots", func(t *testing.T) {
		t.Parallel()

		frUpd := h.extractFlat(t, "UPDATE orders SET status = 'CLOSED' WHERE order_ts < TIMESTAMP '2025-01-01'")
		require.Len(t, frUpd.TableScans, 1)
		assert.True(t, frUpd.TableScans[0].PartitionSargable)

		frDel := h.extractFlat(t, "DELETE FROM orders WHERE order_ts < TIMESTAMP '2025-01-01'")
		require.Len(t, frDel.TableScans, 1)
		assert.True(t, frDel.TableScans[0].PartitionSargable)
	})
}

func TestFlatResolvedConcurrentReadsRace(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)
	sql := "WITH c AS (SELECT o.order_id, o.order_ts, t.event_dt, t.ctx.org_id AS oid FROM orders AS o JOIN telemetry AS t ON o.order_id = t.ctx.org_id) SELECT order_id FROM c WHERE order_ts >= TIMESTAMP '2026-01-01' AND event_dt = DATE '2026-01-01' AND oid = 42"
	fr := h.extractFlat(t, sql)

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 10 {
				sc, ok := fr.ScanByID(1)
				assert.True(t, ok)
				assert.True(t, sc.PartitionSargable)
				assert.NotEmpty(t, fr.ExprType(fr.ColRefs[0].ExprID))
				assert.NotEmpty(t, fr.ExprKind(0))
				_ = fr.IsColumnNullable(1)
				_ = fr.OriginsForColumn(1)
				_ = sqlir.CollectSargablePartitionScans(fr)
				scans, states := sqlir.AnalyzeScanTargets(fr)
				assert.Len(t, scans, 2)
				assert.True(t, states[2].ClusterSargable[1])
			}
		})
	}
	wg.Wait()
}

func TestFlatResolvedColumnModeAndNullabilityPropagation(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	t.Run("NOT IN subquery preserves ModeRequired on direct and aliased columns", func(t *testing.T) {
		t.Parallel()

		frDirect := h.extractFlat(t, "SELECT order_id FROM orders WHERE status NOT IN (SELECT tenant_id FROM accounts)")
		require.Len(t, frDirect.Subqueries, 1)
		require.Len(t, frDirect.Subqueries[0].OutputColIDs, 1)
		subColID := frDirect.Subqueries[0].OutputColIDs[0]
		assert.Equal(t, catalog.ModeRequired, frDirect.ColumnMode(subColID))
		assert.False(t, frDirect.IsColumnNullable(subColID))

		frAliased := h.extractFlat(t, "SELECT order_id FROM orders WHERE status NOT IN (SELECT tenant_id AS tid FROM accounts)")
		require.Len(t, frAliased.Subqueries, 1)
		require.Len(t, frAliased.Subqueries[0].OutputColIDs, 1)
		aliasedColID := frAliased.Subqueries[0].OutputColIDs[0]
		assert.Equal(t, catalog.ModeRequired, frAliased.ColumnMode(aliasedColID))
		assert.False(t, frAliased.IsColumnNullable(aliasedColID))

		frNullSub := h.extractFlat(t, "SELECT order_id FROM orders WHERE status NOT IN (SELECT nullable_tenant_id FROM orgs)")
		require.Len(t, frNullSub.Subqueries, 1)
		require.Len(t, frNullSub.Subqueries[0].OutputColIDs, 1)
		nullSubColID := frNullSub.Subqueries[0].OutputColIDs[0]
		assert.Equal(t, catalog.ModeNullable, frNullSub.ColumnMode(nullSubColID))
		assert.True(t, frNullSub.IsColumnNullable(nullSubColID))
	})

	t.Run("OutputColumns NotNull and CTE ColRefs Mode", func(t *testing.T) {
		t.Parallel()

		frOut := h.extractFlat(t, "SELECT order_id, status FROM orders")
		require.Len(t, frOut.OutputColumns, 2)
		assert.True(t, frOut.OutputColumns[0].NotNull)
		assert.False(t, frOut.IsColumnNullable(frOut.OutputColumns[0].ColID))
		assert.False(t, frOut.OutputColumns[1].NotNull)
		assert.True(t, frOut.IsColumnNullable(frOut.OutputColumns[1].ColID))

		frCTE := h.extractFlat(t, "WITH c AS (SELECT order_id, status FROM orders) SELECT c.order_id, c.status FROM c")
		require.Len(t, frCTE.OutputColumns, 2)
		assert.True(t, frCTE.OutputColumns[0].NotNull)
		assert.False(t, frCTE.OutputColumns[1].NotNull)

		var sawOrderIDReq, sawStatusNull bool
		for _, cr := range frCTE.ColRefs {
			if cr.Name == "order_id" && cr.Mode == catalog.ModeRequired && !cr.Nullable() {
				sawOrderIDReq = true
			}
			if cr.Name == "status" && cr.Mode == catalog.ModeNullable && cr.Nullable() {
				sawStatusNull = true
			}
		}
		assert.True(t, sawOrderIDReq)
		assert.True(t, sawStatusNull)
	})

	t.Run("Outer joins and outer ArrayScan nullify non-preserved sides", func(t *testing.T) {
		t.Parallel()

		frLeft := h.extractFlat(t, "SELECT o.order_id, g.org_id FROM orders AS o LEFT JOIN orgs AS g ON o.order_id = g.org_id")
		require.Len(t, frLeft.OutputColumns, 2)
		assert.True(t, frLeft.OutputColumns[0].NotNull, "left side of LEFT JOIN preserves ModeRequired")
		assert.False(t, frLeft.OutputColumns[1].NotNull, "right side of LEFT JOIN must be nullable")
		assert.True(t, frLeft.IsColumnNullable(frLeft.OutputColumns[1].ColID))

		frRight := h.extractFlat(t, "SELECT o.order_id, g.org_id FROM orders AS o RIGHT JOIN orgs AS g ON o.order_id = g.org_id")
		require.Len(t, frRight.OutputColumns, 2)
		assert.False(t, frRight.OutputColumns[0].NotNull, "left side of RIGHT JOIN must be nullable")
		assert.True(t, frRight.OutputColumns[1].NotNull, "right side of RIGHT JOIN preserves ModeRequired")

		frFull := h.extractFlat(t, "SELECT o.order_id, g.org_id FROM orders AS o FULL JOIN orgs AS g ON o.order_id = g.org_id")
		require.Len(t, frFull.OutputColumns, 2)
		assert.False(t, frFull.OutputColumns[0].NotNull)
		assert.False(t, frFull.OutputColumns[1].NotNull)

		frOuterArr := h.extractFlat(t, "SELECT o.order_id, t, off FROM orders AS o LEFT JOIN UNNEST(o.tags) AS t WITH OFFSET AS off")
		require.Len(t, frOuterArr.ArrayScans, 1)
		assert.True(t, frOuterArr.ArrayScans[0].IsOuter)
		assert.True(t, frOuterArr.IsColumnNullable(frOuterArr.ArrayScans[0].ElemColID))
		assert.True(t, frOuterArr.IsColumnNullable(frOuterArr.ArrayScans[0].OffsetColID))
		require.Len(t, frOuterArr.OutputColumns, 3)
		assert.True(t, frOuterArr.OutputColumns[0].NotNull)
		assert.False(t, frOuterArr.OutputColumns[1].NotNull)
		assert.False(t, frOuterArr.OutputColumns[2].NotNull)
	})

	t.Run("SetOps and nullable computed expressions", func(t *testing.T) {
		t.Parallel()

		frAllReq := h.extractFlat(t, "SELECT order_id FROM orders UNION ALL SELECT org_id FROM orgs")
		require.Len(t, frAllReq.OutputColumns, 1)
		assert.True(t, frAllReq.OutputColumns[0].NotNull)
		assert.False(t, frAllReq.IsColumnNullable(frAllReq.OutputColumns[0].ColID))

		frMixed := h.extractFlat(t, "SELECT tenant_id FROM orgs UNION ALL SELECT nullable_tenant_id FROM orgs")
		require.Len(t, frMixed.OutputColumns, 1)
		assert.False(t, frMixed.OutputColumns[0].NotNull)
		assert.True(t, frMixed.IsColumnNullable(frMixed.OutputColumns[0].ColID))

		frWithNullLit := h.extractFlat(t, "SELECT order_id FROM orders UNION ALL SELECT CAST(NULL AS INT64)")
		require.Len(t, frWithNullLit.OutputColumns, 1)
		assert.False(t, frWithNullLit.OutputColumns[0].NotNull)
		assert.True(t, frWithNullLit.IsColumnNullable(frWithNullLit.OutputColumns[0].ColID))

		for _, q := range []string{
			"SELECT COALESCE(order_id, 0) FROM orders",
			"SELECT order_id + 1 FROM orders",
			"SELECT SAFE_CAST(order_id AS NUMERIC) FROM orders",
			"SELECT SAFE_CAST(order_id AS STRING) FROM orders",
			"SELECT CASE WHEN status = 'A' THEN order_id ELSE 0 END FROM orders",
		} {
			fr := h.extractFlat(t, q)
			require.Len(t, fr.OutputColumns, 1, q)
			assert.False(t, fr.OutputColumns[0].NotNull, q)
			assert.True(t, fr.IsColumnNullable(fr.OutputColumns[0].ColID), q)
		}
	})

	t.Run("STRUCT field chain checks parent struct nullability", func(t *testing.T) {
		t.Parallel()

		// telemetry.ctx is NULLABLE, ctx.org_id is REQUIRED -> ctx.org_id must be nullable.
		frNullableParent := h.extractFlat(t, "SELECT ctx.org_id FROM telemetry")
		require.Len(t, frNullableParent.OutputColumns, 1)
		assert.False(t, frNullableParent.OutputColumns[0].NotNull)
		assert.True(t, frNullableParent.IsColumnNullable(frNullableParent.OutputColumns[0].ColID))
		require.Len(t, frNullableParent.StructFields, 1)
		assert.True(t, frNullableParent.StructFields[0].Nullable())

		// strict_nested.req_ctx is REQUIRED and req_ctx.req_id is REQUIRED -> NotNull == true.
		frStrict := h.extractFlat(t, "SELECT req_ctx.req_id, req_ctx.opt_label FROM strict_nested")
		require.Len(t, frStrict.OutputColumns, 2)
		assert.True(t, frStrict.OutputColumns[0].NotNull)
		assert.False(t, frStrict.IsColumnNullable(frStrict.OutputColumns[0].ColID))
		assert.False(t, frStrict.OutputColumns[1].NotNull)
		assert.True(t, frStrict.IsColumnNullable(frStrict.OutputColumns[1].ColID))
	})

	t.Run("Nullable STRUCT base in SetOp and WITH RECURSIVE marks StructFieldRef nullable", func(t *testing.T) {
		t.Parallel()

		frSetOpStruct := h.extractFlat(
			t,
			`SELECT s.c.req_id
FROM (
  SELECT req_ctx AS c FROM strict_nested
  UNION ALL
  SELECT IF(TRUE, NULL, STRUCT(1 AS req_id, 'x' AS opt_label)) AS c
) AS s`,
		)
		require.Len(t, frSetOpStruct.OutputColumns, 1)
		assert.False(t, frSetOpStruct.OutputColumns[0].NotNull)
		assert.True(t, frSetOpStruct.IsColumnNullable(frSetOpStruct.OutputColumns[0].ColID))
		require.NotEmpty(t, frSetOpStruct.StructFields)
		for _, sf := range frSetOpStruct.StructFields {
			if sf.FieldName == "req_id" {
				assert.True(t, sf.Nullable(), "SetOp nullable STRUCT field must be Nullable()")
				assert.NotEqual(t, catalog.ModeRequired, sf.Mode)
			}
		}

		frRecStruct := h.extractFlat(
			t,
			`WITH RECURSIVE r AS (
  SELECT 1 AS n, req_ctx FROM strict_nested
  UNION ALL
  SELECT n + 1, IF(n < 2, req_ctx, NULL) FROM r WHERE n < 3
)
SELECT r.req_ctx.req_id FROM r`,
		)
		require.Len(t, frRecStruct.OutputColumns, 1)
		assert.False(t, frRecStruct.OutputColumns[0].NotNull)
		assert.True(t, frRecStruct.IsColumnNullable(frRecStruct.OutputColumns[0].ColID))
		require.NotEmpty(t, frRecStruct.StructFields)
		for _, sf := range frRecStruct.StructFields {
			if sf.FieldName == "req_id" {
				assert.True(t, sf.Nullable(), "WITH RECURSIVE nullable STRUCT field must be Nullable()")
				assert.NotEqual(t, catalog.ModeRequired, sf.Mode)
			}
		}
	})

	t.Run("GROUP BY ROLLUP, CUBE, and GROUPING SETS nullify omitted grouping columns", func(t *testing.T) {
		t.Parallel()

		frRollup := h.extractFlat(t, "SELECT order_id, COUNT(*) AS cnt FROM orders GROUP BY ROLLUP(order_id)")
		require.Len(t, frRollup.OutputColumns, 2)
		assert.False(t, frRollup.OutputColumns[0].NotNull)
		assert.True(t, frRollup.IsColumnNullable(frRollup.OutputColumns[0].ColID))

		frCube := h.extractFlat(t, "SELECT order_id, small_id, COUNT(*) AS cnt FROM orders GROUP BY CUBE(order_id, small_id)")
		require.Len(t, frCube.OutputColumns, 3)
		assert.False(t, frCube.OutputColumns[0].NotNull)
		assert.True(t, frCube.IsColumnNullable(frCube.OutputColumns[0].ColID))
		assert.False(t, frCube.OutputColumns[1].NotNull)
		assert.True(t, frCube.IsColumnNullable(frCube.OutputColumns[1].ColID))

		frGSets := h.extractFlat(
			t,
			"SELECT order_id, small_id, COUNT(*) AS cnt FROM orders GROUP BY GROUPING SETS((order_id, small_id), (order_id))",
		)
		require.Len(t, frGSets.OutputColumns, 3)
		assert.True(t, frGSets.OutputColumns[0].NotNull, "order_id is in every grouping set")
		assert.False(t, frGSets.IsColumnNullable(frGSets.OutputColumns[0].ColID))
		assert.False(t, frGSets.OutputColumns[1].NotNull, "small_id is omitted in second grouping set")
		assert.True(t, frGSets.IsColumnNullable(frGSets.OutputColumns[1].ColID))

		frPartialRollup := h.extractFlat(
			t,
			"SELECT order_id, small_id, COUNT(*) AS cnt FROM orders GROUP BY order_id, ROLLUP(small_id)",
		)
		require.Len(t, frPartialRollup.OutputColumns, 3)
		assert.True(t, frPartialRollup.OutputColumns[0].NotNull, "order_id is outside ROLLUP")
		assert.False(t, frPartialRollup.OutputColumns[1].NotNull, "small_id is inside ROLLUP")
	})

	t.Run("ModeRepeated ARRAY outer-join nullification and OutputColumns NotNull consistency", func(t *testing.T) {
		t.Parallel()

		frDirectArr := h.extractFlat(t, "SELECT tags FROM orders")
		require.Len(t, frDirectArr.OutputColumns, 1)
		assert.Equal(t, catalog.ModeRepeated, frDirectArr.ColumnMode(frDirectArr.OutputColumns[0].ColID))
		assert.False(t, frDirectArr.IsColumnNullable(frDirectArr.OutputColumns[0].ColID))
		assert.True(t, frDirectArr.OutputColumns[0].NotNull)

		frLeftArr := h.extractFlat(
			t,
			"SELECT o.tags AS left_tags, g.tags AS right_tags FROM orders AS o LEFT JOIN orders AS g ON o.order_id = g.order_id",
		)
		require.Len(t, frLeftArr.OutputColumns, 2)
		assert.Equal(t, catalog.ModeRepeated, frLeftArr.ColumnMode(frLeftArr.OutputColumns[0].ColID))
		assert.False(t, frLeftArr.IsColumnNullable(frLeftArr.OutputColumns[0].ColID))
		assert.True(t, frLeftArr.OutputColumns[0].NotNull)

		assert.Equal(t, catalog.ModeNullable, frLeftArr.ColumnMode(frLeftArr.OutputColumns[1].ColID))
		assert.True(t, frLeftArr.IsColumnNullable(frLeftArr.OutputColumns[1].ColID))
		assert.False(t, frLeftArr.OutputColumns[1].NotNull)
	})

	t.Run("Multi-origin SetOp STRUCT fields aggregate mode consistently with OutputColumns", func(t *testing.T) {
		t.Parallel()

		hMulti := newResolvedTestHarness(t)
		hMulti.store.PutTable(&catalog.TableMeta{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "nullable_struct_tbl"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{
					Name: "req_ctx",
					Type: "STRUCT",
					Mode: catalog.ModeNullable,
					Fields: []catalog.ColumnMeta{
						{Name: "req_id", Type: "INT64", Mode: catalog.ModeRequired},
						{Name: "opt_label", Type: "STRING", Mode: catalog.ModeNullable},
					},
				},
			},
		})
		hMulti.store.PutTable(&catalog.TableMeta{
			Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "strict_nested_nullable_leaf"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{
					Name: "req_ctx",
					Type: "STRUCT",
					Mode: catalog.ModeRequired,
					Fields: []catalog.ColumnMeta{
						{Name: "req_id", Type: "INT64", Mode: catalog.ModeNullable},
						{Name: "opt_label", Type: "STRING", Mode: catalog.ModeNullable},
					},
				},
			},
		})

		frBothReq := hMulti.extractFlat(
			t,
			`SELECT s.c.req_id
FROM (
  SELECT req_ctx AS c FROM strict_nested
  UNION ALL
  SELECT req_ctx AS c FROM strict_nested
) AS s`,
		)
		require.Len(t, frBothReq.OutputColumns, 1)
		assert.True(t, frBothReq.OutputColumns[0].NotNull)
		assert.False(t, frBothReq.IsColumnNullable(frBothReq.OutputColumns[0].ColID))
		require.NotEmpty(t, frBothReq.StructFields)
		var sawReqID bool
		for _, sf := range frBothReq.StructFields {
			if sf.FieldName == "req_id" {
				sawReqID = true
				assert.Equal(t, catalog.ModeRequired, sf.Mode)
				assert.False(t, sf.Nullable())
				assert.Equal(t, "req_ctx.req_id", sf.FieldPath)
				assert.Equal(t, uint32(0), sf.ScanID)
			}
		}
		assert.True(t, sawReqID)

		frMixedBase := hMulti.extractFlat(
			t,
			`SELECT s.c.req_id
FROM (
  SELECT req_ctx AS c FROM strict_nested
  UNION ALL
  SELECT req_ctx AS c FROM nullable_struct_tbl
) AS s`,
		)
		require.Len(t, frMixedBase.OutputColumns, 1)
		assert.False(t, frMixedBase.OutputColumns[0].NotNull)
		assert.True(t, frMixedBase.IsColumnNullable(frMixedBase.OutputColumns[0].ColID))
		sawReqID = false
		for _, sf := range frMixedBase.StructFields {
			if sf.FieldName == "req_id" {
				sawReqID = true
				assert.Equal(t, catalog.ModeNullable, sf.Mode)
				assert.True(t, sf.Nullable())
				assert.Equal(t, "req_ctx.req_id", sf.FieldPath)
			}
		}
		assert.True(t, sawReqID)

		frThreeBranches := hMulti.extractFlat(
			t,
			`SELECT s.c.req_id
FROM (
  SELECT req_ctx AS c FROM strict_nested
  UNION ALL
  SELECT req_ctx AS c FROM strict_nested
  UNION ALL
  SELECT req_ctx AS c FROM strict_nested_nullable_leaf
) AS s`,
		)
		require.Len(t, frThreeBranches.OutputColumns, 1)
		assert.False(t, frThreeBranches.OutputColumns[0].NotNull)
		assert.True(t, frThreeBranches.IsColumnNullable(frThreeBranches.OutputColumns[0].ColID))
		sawReqID = false
		for _, sf := range frThreeBranches.StructFields {
			if sf.FieldName == "req_id" {
				sawReqID = true
				assert.Equal(t, catalog.ModeNullable, sf.Mode)
				assert.True(t, sf.Nullable())
			}
		}
		assert.True(t, sawReqID)

		frUnionDistinctField := hMulti.extractFlat(
			t,
			`SELECT req_ctx.req_id FROM strict_nested
UNION DISTINCT
SELECT req_ctx.req_id FROM strict_nested
UNION DISTINCT
SELECT req_ctx.req_id FROM strict_nested_nullable_leaf`,
		)
		require.Len(t, frUnionDistinctField.OutputColumns, 1)
		assert.False(t, frUnionDistinctField.OutputColumns[0].NotNull)
		assert.True(t, frUnionDistinctField.IsColumnNullable(frUnionDistinctField.OutputColumns[0].ColID))
	})

	t.Run("SetOp preserves ModeRepeated ARRAY and downgrades when nullified", func(t *testing.T) {
		t.Parallel()

		frSetOpArr := h.extractFlat(t, "SELECT tags FROM orders UNION ALL SELECT tags FROM orders")
		require.Len(t, frSetOpArr.OutputColumns, 1)
		assert.Equal(t, catalog.ModeRepeated, frSetOpArr.ColumnMode(frSetOpArr.OutputColumns[0].ColID))
		assert.False(t, frSetOpArr.IsColumnNullable(frSetOpArr.OutputColumns[0].ColID))
		assert.True(t, frSetOpArr.OutputColumns[0].NotNull)

		frSetOpNullified := h.extractFlat(
			t,
			`SELECT o.tags FROM orders AS o
UNION ALL
SELECT g.tags FROM orders AS b LEFT JOIN orders AS g ON b.order_id = g.order_id`,
		)
		require.Len(t, frSetOpNullified.OutputColumns, 1)
		assert.Equal(t, catalog.ModeNullable, frSetOpNullified.ColumnMode(frSetOpNullified.OutputColumns[0].ColID))
		assert.True(t, frSetOpNullified.IsColumnNullable(frSetOpNullified.OutputColumns[0].ColID))
		assert.False(t, frSetOpNullified.OutputColumns[0].NotNull)
	})
}

func TestFlatResolvedInsertExplicitVsImplicitColumns(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	cases := []struct {
		name     string
		sql      string
		explicit bool
		colCount int
	}{
		{
			name:     "implicit VALUES",
			sql:      "INSERT INTO accounts VALUES ('t1', 'US', 'pro', 'A')",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "implicit without INTO",
			sql:      "INSERT accounts VALUES ('t1', 'US', 'pro', 'A')",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "explicit partial columns VALUES",
			sql:      "INSERT INTO accounts (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "explicit all columns VALUES",
			sql:      "INSERT INTO accounts (tenant_id, region, tier, plan) VALUES ('t1', 'US', 'pro', 'A')",
			explicit: true,
			colCount: 4,
		},
		{
			name:     "implicit SELECT",
			sql:      "INSERT INTO accounts SELECT tenant_id, region, tier, plan FROM accounts",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "explicit SELECT",
			sql:      "INSERT INTO accounts (tenant_id, region) SELECT tenant_id, region FROM accounts",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "pipe implicit INSERT",
			sql:      "FROM accounts |> INSERT INTO accounts",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "pipe explicit INSERT",
			sql:      "FROM accounts |> INSERT INTO accounts (tenant_id, region, tier, plan)",
			explicit: true,
			colCount: 4,
		},
		{
			name:     "explicit VALUES with table hint",
			sql:      "INSERT INTO accounts @{allow_hash_joins=true} (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "implicit VALUES with table hint",
			sql:      "INSERT INTO accounts @{allow_hash_joins=true} VALUES ('t1', 'US', 'pro', 'A')",
			explicit: false,
			colCount: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			flatAST, out, cat := h.analyzeSQL(t, tc.sql)

			frWithAST, err := sqlir.ExtractFlatResolvedOutput(tc.sql, flatAST, out, cat)
			require.NoError(t, err)
			require.Len(t, frWithAST.InsertStmts, 1)
			assert.Equal(t, tc.explicit, frWithAST.InsertStmts[0].HasExplicitColumns)
			assert.Equal(t, tc.colCount, frWithAST.InsertStmts[0].InsertColCount)

			frNoAST, err := sqlir.ExtractFlatResolvedOutput(tc.sql, nil, out, cat)
			require.NoError(t, err)
			require.Len(t, frNoAST.InsertStmts, 1)
			assert.Equal(t, tc.explicit, frNoAST.InsertStmts[0].HasExplicitColumns)
			assert.Equal(t, tc.colCount, frNoAST.InsertStmts[0].InsertColCount)
		})
	}
}

func TestFlatResolvedMultilevelAggregationChildren(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	sql := `
SELECT SUM(COUNT(o.order_id) GROUP BY o.status HAVING EXISTS (
  SELECT 1 FROM raw_logs AS r WHERE r._PARTITIONDATE = DATE '2026-03-01'
)) AS total_orders
FROM orders AS o
`
	fr := h.extractFlat(t, sql)
	require.Len(t, fr.TableScans, 2)
	assert.Equal(t, "proj.ds.orders", fr.TableScans[0].FullName)
	assert.False(t, fr.TableScans[0].PartitionSargable)
	assert.Equal(t, "proj.ds.raw_logs", fr.TableScans[1].FullName)
	assert.True(t, fr.TableScans[1].PartitionSargable)

	var sawStatusColRef, sawAggGroup bool
	for _, cr := range fr.ColRefs {
		if cr.Name == "status" {
			sawStatusColRef = true
		}
	}
	for _, cc := range fr.ComputedCols {
		if cc.IsAggregateGroup {
			sawAggGroup = true
		}
	}
	assert.True(t, sawStatusColRef, "multilevel GroupByList column ref must be extracted")
	assert.True(t, sawAggGroup, "multilevel GroupByList computed col must be marked IsAggregateGroup")
}

func TestFlatResolvedInsertHyphenatedProjectAndModes(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	for _, ref := range []catalog.TableRef{
		{Project: "my-proj", Dataset: "ds", Table: "hyphen_accounts"},
		{Project: "my-proj-123", Dataset: "ds", Table: "hyphen_accounts"},
		{Project: "my-1", Dataset: "ds", Table: "hyphen_accounts"},
		{Project: "a-1-b-2", Dataset: "ds", Table: "hyphen_accounts"},
		{Project: "proj", Dataset: "ds", Table: "my-table"},
		{Project: "proj", Dataset: "ds", Table: "ignore"},
		{Project: "proj", Dataset: "ds", Table: "update"},
		{Project: "proj", Dataset: "ds", Table: "replace"},
		{Project: "proj", Dataset: "update", Table: "accounts"},
		{Project: "proj", Dataset: "update", Table: "sub"},
		{Project: "proj", Dataset: "replace", Table: "sub"},
	} {
		h.store.PutTable(&catalog.TableMeta{
			Ref:  ref,
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "tenant_id", Type: "STRING", Mode: catalog.ModeRequired},
				{Name: "region", Type: "STRING", Mode: catalog.ModeNullable},
				{Name: "tier", Type: "STRING", Mode: catalog.ModeNullable},
				{Name: "plan", Type: "STRING", Mode: catalog.ModeNullable},
			},
		})
	}

	type analyzed struct {
		flatAST *sqlir.FlatAST
		out     *googlesql.AnalyzerOutput
		cat     *catalog.Catalog
	}
	analyze := func(stmt string, withFlatAST bool) analyzed {
		t.Helper()
		var (
			tokens []syntax.Token
			mask   syntax.TokenTriggerMask
		)
		if withFlatAST {
			tokens, mask = syntax.ScanWithFlags(stmt)
		}
		res, aErr := wasm.WithLockErr(func() (analyzed, error) {
			cat, cErr := catalog.NewCatalogForAnalysis(h.store, nil, nil)
			if cErr != nil {
				return analyzed{}, cErr
			}
			if withFlatAST {
				pOut, pErr := googlesql.ParseStatement(stmt, h.po)
				if pErr != nil {
					return analyzed{}, pErr
				}
				astStmt, sErr := pOut.Statement()
				if sErr != nil {
					return analyzed{}, sErr
				}
				flatAST, fErr := sqlir.ExtractFlatASTLocked(stmt, astStmt, tokens, mask)
				if fErr != nil {
					return analyzed{}, fErr
				}
				out, outErr := googlesql.AnalyzeStatementFromParserAST(astStmt, h.ao, stmt, cat.GoogleSQLCatalog(), h.tf)
				if outErr != nil {
					return analyzed{}, outErr
				}

				return analyzed{flatAST: flatAST, out: out, cat: cat}, nil
			}
			out, outErr := googlesql.AnalyzeStatement(stmt, h.ao, cat.GoogleSQLCatalog(), h.tf)
			if outErr != nil {
				return analyzed{}, outErr
			}

			return analyzed{out: out, cat: cat}, nil
		})
		require.NoError(t, aErr, stmt)

		return res
	}

	cases := []struct {
		name     string
		sql      string
		explicit bool
		colCount int
	}{
		{
			name:     "unquoted hyphenated project explicit",
			sql:      "INSERT INTO my-proj.ds.hyphen_accounts (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "backticked hyphenated project explicit",
			sql:      "INSERT INTO `my-proj.ds.hyphen_accounts` (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "my-proj-123 explicit",
			sql:      "INSERT INTO my-proj-123.ds.hyphen_accounts (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "my-1 explicit",
			sql:      "INSERT INTO my-1.ds.hyphen_accounts (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "a-1-b-2 explicit",
			sql:      "INSERT INTO a-1-b-2.ds.hyphen_accounts (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "my-proj-123 explicit with hint",
			sql:      "INSERT INTO my-proj-123.ds.hyphen_accounts @{allow_hash_joins=true} (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "my-proj-123 implicit negative control",
			sql:      "INSERT INTO my-proj-123.ds.hyphen_accounts VALUES ('t1', 'US', 'pro', 'A')",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "1-part unquoted hyphenated table explicit",
			sql:      "INSERT INTO my-table (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "1-part unquoted hyphenated table implicit negative control",
			sql:      "INSERT INTO my-table VALUES ('t1', 'US', 'pro', 'A')",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "INSERT FROM pipe implicit",
			sql:      "INSERT INTO accounts FROM (SELECT 't0' AS tenant_id, 'CA' AS region, 'pro' AS tier, 'A' AS plan) |> SELECT tenant_id, region, tier, plan",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "pipe tail INSERT ASSERT_ROWS_MODIFIED implicit",
			sql:      "FROM accounts |> INSERT INTO accounts ASSERT_ROWS_MODIFIED 1",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "INSERT IGNORE INTO explicit",
			sql:      "INSERT IGNORE INTO accounts (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "INSERT IGNORE INTO implicit",
			sql:      "INSERT IGNORE INTO accounts VALUES ('t1', 'US', 'pro', 'A')",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "INSERT IGNORE without INTO explicit",
			sql:      "INSERT IGNORE accounts (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "INSERT REPLACE INTO explicit",
			sql:      "INSERT REPLACE INTO accounts (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "INSERT REPLACE INTO implicit",
			sql:      "INSERT REPLACE INTO accounts VALUES ('t1', 'US', 'pro', 'A')",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "INSERT UPDATE INTO explicit",
			sql:      "INSERT UPDATE INTO accounts (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "INSERT UPDATE INTO implicit",
			sql:      "INSERT UPDATE INTO accounts VALUES ('t1', 'US', 'pro', 'A')",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "INSERT INTO backticked ignore table explicit",
			sql:      "INSERT INTO `ignore` (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "INSERT INTO unreserved update table explicit",
			sql:      "INSERT INTO update (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "INSERT qualified path starting with update explicit",
			sql:      "INSERT update.accounts (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "pipe INSERT update target explicit",
			sql:      "FROM accounts |> SELECT tenant_id, region |> INSERT update (tenant_id, region) ASSERT_ROWS_MODIFIED 1",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "pipe INSERT replace target explicit",
			sql:      "FROM accounts |> SELECT tenant_id, region |> INSERT replace (tenant_id, region) ASSERT_ROWS_MODIFIED 1",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "pipe INSERT comment update comment target explicit",
			sql:      "FROM accounts |> SELECT tenant_id, region |> INSERT /*c*/ update /*c*/ (tenant_id, region) ASSERT_ROWS_MODIFIED 1",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "pipe INSERT update target implicit",
			sql:      "FROM accounts |> SELECT tenant_id, region, tier, plan |> INSERT update ASSERT_ROWS_MODIFIED 1",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "pipe INSERT replace target implicit",
			sql:      "FROM accounts |> SELECT tenant_id, region, tier, plan |> INSERT replace ASSERT_ROWS_MODIFIED 1",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "pipe INSERT update target implicit without tail",
			sql:      "FROM accounts |> SELECT tenant_id, region, tier, plan |> INSERT update",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "pipe INSERT OR UPDATE explicit",
			sql:      "FROM accounts |> SELECT tenant_id, region |> INSERT OR UPDATE accounts (tenant_id, region) ASSERT_ROWS_MODIFIED 1",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "pipe INSERT OR REPLACE explicit",
			sql:      "FROM accounts |> SELECT tenant_id, region |> INSERT OR REPLACE accounts (tenant_id, region) ASSERT_ROWS_MODIFIED 1",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "pipe INSERT IGNORE explicit",
			sql:      "FROM accounts |> SELECT tenant_id, region |> INSERT IGNORE accounts (tenant_id, region) ASSERT_ROWS_MODIFIED 1",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "pipe INSERT OR IGNORE explicit",
			sql:      "FROM accounts |> SELECT tenant_id, region |> INSERT OR IGNORE accounts (tenant_id, region) ASSERT_ROWS_MODIFIED 1",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "pipe INSERT OR UPDATE implicit",
			sql:      "FROM accounts |> SELECT tenant_id, region, tier, plan |> INSERT OR UPDATE accounts ASSERT_ROWS_MODIFIED 1",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "pipe INSERT OR REPLACE implicit",
			sql:      "FROM accounts |> SELECT tenant_id, region, tier, plan |> INSERT OR REPLACE accounts ASSERT_ROWS_MODIFIED 1",
			explicit: false,
			colCount: 0,
		},
		{
			name:     "pipe INSERT update.sub explicit",
			sql:      "FROM accounts |> SELECT tenant_id, region |> INSERT update.sub (tenant_id, region) ASSERT_ROWS_MODIFIED 1",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "pipe INSERT replace.sub explicit",
			sql:      "FROM accounts |> SELECT tenant_id, region |> INSERT replace.sub (tenant_id, region) ASSERT_ROWS_MODIFIED 1",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "pipe INSERT INTO update explicit",
			sql:      "FROM accounts |> SELECT tenant_id, region |> INSERT INTO update (tenant_id, region) ASSERT_ROWS_MODIFIED 1",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "pipe INSERT INTO replace explicit",
			sql:      "FROM accounts |> SELECT tenant_id, region |> INSERT INTO replace (tenant_id, region) ASSERT_ROWS_MODIFIED 1",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "non-pipe INSERT UPDATE INTO accounts explicit",
			sql:      "INSERT UPDATE INTO accounts (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
		{
			name:     "non-pipe INSERT REPLACE INTO accounts explicit",
			sql:      "INSERT REPLACE INTO accounts (tenant_id, region) VALUES ('t1', 'US')",
			explicit: true,
			colCount: 2,
		},
	}

	for _, tc := range cases {
		for _, withFlatAST := range []bool{false, true} {
			res := analyze(tc.sql, withFlatAST)
			fr, fErr := sqlir.ExtractFlatResolvedOutput(tc.sql, res.flatAST, res.out, res.cat)
			require.NoError(t, fErr, "%s flatAST=%v", tc.name, withFlatAST)
			require.Len(t, fr.InsertStmts, 1, "%s flatAST=%v", tc.name, withFlatAST)
			assert.Equal(t, tc.explicit, fr.InsertStmts[0].HasExplicitColumns, "%s flatAST=%v", tc.name, withFlatAST)
			assert.Equal(t, tc.colCount, fr.InsertStmts[0].InsertColCount, "%s flatAST=%v", tc.name, withFlatAST)
			require.NotEmpty(t, fr.TableScans, "%s flatAST=%v", tc.name, withFlatAST)
			assert.True(t, fr.TableScans[0].HasResolvedSpan, "%s flatAST=%v", tc.name, withFlatAST)
		}
	}
}

func TestFlatResolvedSubpipelineAndPrefixInsertParity(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)
	fourColSchema := []catalog.ColumnMeta{
		{Name: "tenant_id", Type: "STRING", Mode: catalog.ModeRequired},
		{Name: "region", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "tier", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "plan", Type: "STRING", Mode: catalog.ModeNullable},
	}
	for _, ref := range []catalog.TableRef{
		{Project: "proj", Dataset: "ds", Table: "update"},
		{Project: "proj", Dataset: "ds", Table: "replace"},
	} {
		h.store.PutTable(&catalog.TableMeta{
			Ref:    ref,
			Type:   catalog.TableTypeTable,
			Schema: fourColSchema,
		})
	}

	type analyzed struct {
		flatAST *sqlir.FlatAST
		out     *googlesql.AnalyzerOutput
		cat     *catalog.Catalog
	}
	analyze := func(stmt string, withFlatAST bool) analyzed {
		t.Helper()
		var (
			tokens []syntax.Token
			mask   syntax.TokenTriggerMask
		)
		if withFlatAST {
			tokens, mask = syntax.ScanWithFlags(stmt)
		}
		res, aErr := wasm.WithLockErr(func() (analyzed, error) {
			cat, cErr := catalog.NewCatalogForAnalysis(h.store, nil, nil)
			if cErr != nil {
				return analyzed{}, cErr
			}
			if withFlatAST {
				pOut, pErr := googlesql.ParseStatement(stmt, h.po)
				if pErr != nil {
					return analyzed{}, pErr
				}
				astStmt, sErr := pOut.Statement()
				if sErr != nil {
					return analyzed{}, sErr
				}
				flatAST, fErr := sqlir.ExtractFlatASTLocked(stmt, astStmt, tokens, mask)
				if fErr != nil {
					return analyzed{}, fErr
				}
				out, outErr := googlesql.AnalyzeStatementFromParserAST(astStmt, h.ao, stmt, cat.GoogleSQLCatalog(), h.tf)
				if outErr != nil {
					return analyzed{}, outErr
				}

				return analyzed{flatAST: flatAST, out: out, cat: cat}, nil
			}
			out, outErr := googlesql.AnalyzeStatement(stmt, h.ao, cat.GoogleSQLCatalog(), h.tf)
			if outErr != nil {
				return analyzed{}, outErr
			}

			return analyzed{out: out, cat: cat}, nil
		})
		require.NoError(t, aErr, stmt)

		return res
	}

	type expectedInsert struct {
		explicit bool
		colCount int
	}
	singleCases := []struct {
		name    string
		sql     string
		expects []expectedInsert
	}{
		{
			name:    "FORK single subpipeline pipe INSERT update explicit",
			sql:     "FROM accounts |> SELECT tenant_id, region |> FORK (|> INSERT update (tenant_id, region))",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
		{
			name: "FORK multi-branch subpipeline pipe INSERT update and replace",
			sql:  "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> SELECT tenant_id, region |> INSERT update (tenant_id, region)), (|> SELECT tenant_id, region, tier, plan |> INSERT replace)",
			expects: []expectedInsert{
				{explicit: true, colCount: 2},
				{explicit: false, colCount: 0},
			},
		},
		{
			name:    "TEE subpipeline pipe INSERT update explicit",
			sql:     "FROM accounts |> SELECT tenant_id, region |> TEE (|> INSERT update (tenant_id, region)) |> SELECT tenant_id",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
		{
			name:    "TEE subpipeline pipe INSERT update implicit before closing paren",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> TEE (|> INSERT update) |> SELECT tenant_id",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF THEN subpipeline pipe INSERT update explicit",
			sql:     "FROM accounts |> SELECT tenant_id, region |> IF TRUE THEN (|> INSERT update (tenant_id, region))",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
		{
			name:    "IF ELSE subpipeline pipe INSERT update explicit",
			sql:     "FROM accounts |> SELECT tenant_id, region |> IF FALSE THEN (|> SELECT tenant_id) ELSE (|> INSERT update (tenant_id, region))",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
		{
			name:    "statement-level hint before INSERT UPDATE INTO explicit",
			sql:     "@{a=1} INSERT UPDATE INTO accounts (tenant_id, region) VALUES ('t1', 'US')",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
		{
			name:    "statement-level hint before pipe query INSERT update explicit",
			sql:     "@{a=1} FROM accounts |> SELECT tenant_id, region |> INSERT update (tenant_id, region)",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
		{
			name:    "EXPLAIN INSERT UPDATE INTO explicit",
			sql:     "EXPLAIN INSERT UPDATE INTO accounts (tenant_id, region) VALUES ('t1', 'US')",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
		{
			name:    "statement-level hint plus EXPLAIN INSERT UPDATE INTO explicit",
			sql:     "@{a=1} EXPLAIN INSERT UPDATE INTO accounts (tenant_id, region) VALUES ('t1', 'US')",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
		{
			name:    "EXPLAIN plus statement-level hint INSERT UPDATE INTO explicit",
			sql:     "EXPLAIN @{a=1} INSERT UPDATE INTO accounts (tenant_id, region) VALUES ('t1', 'US')",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
	}

	for _, tc := range singleCases {
		for _, withFlatAST := range []bool{false, true} {
			res := analyze(tc.sql, withFlatAST)
			fr, fErr := sqlir.ExtractFlatResolvedOutput(tc.sql, res.flatAST, res.out, res.cat)
			require.NoError(t, fErr, "%s flatAST=%v", tc.name, withFlatAST)
			require.Len(t, fr.InsertStmts, len(tc.expects), "%s flatAST=%v", tc.name, withFlatAST)
			for i, exp := range tc.expects {
				assert.Equal(t, exp.explicit, fr.InsertStmts[i].HasExplicitColumns, "%s flatAST=%v idx=%d", tc.name, withFlatAST, i)
				assert.Equal(t, exp.colCount, fr.InsertStmts[i].InsertColCount, "%s flatAST=%v idx=%d", tc.name, withFlatAST, i)
			}
		}
	}
}

func TestFlatResolvedPipeIfBranchSelectionAndHintTriviaParity(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)
	fourColSchema := []catalog.ColumnMeta{
		{Name: "tenant_id", Type: "STRING", Mode: catalog.ModeRequired},
		{Name: "region", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "tier", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "plan", Type: "STRING", Mode: catalog.ModeNullable},
	}
	for _, ref := range []catalog.TableRef{
		{Project: "proj", Dataset: "ds", Table: "update"},
		{Project: "proj", Dataset: "ds", Table: "replace"},
	} {
		h.store.PutTable(&catalog.TableMeta{
			Ref:    ref,
			Type:   catalog.TableTypeTable,
			Schema: fourColSchema,
		})
	}

	type analyzed struct {
		flatAST *sqlir.FlatAST
		out     *googlesql.AnalyzerOutput
		cat     *catalog.Catalog
	}
	analyze := func(stmt string, withFlatAST bool) analyzed {
		t.Helper()
		var (
			tokens []syntax.Token
			mask   syntax.TokenTriggerMask
		)
		if withFlatAST {
			tokens, mask = syntax.ScanWithFlags(stmt)
		}
		res, aErr := wasm.WithLockErr(func() (analyzed, error) {
			cat, cErr := catalog.NewCatalogForAnalysis(h.store, nil, nil)
			if cErr != nil {
				return analyzed{}, cErr
			}
			if withFlatAST {
				pOut, pErr := googlesql.ParseStatement(stmt, h.po)
				if pErr != nil {
					return analyzed{}, pErr
				}
				astStmt, sErr := pOut.Statement()
				if sErr != nil {
					return analyzed{}, sErr
				}
				flatAST, fErr := sqlir.ExtractFlatASTLocked(stmt, astStmt, tokens, mask)
				if fErr != nil {
					return analyzed{}, fErr
				}
				out, outErr := googlesql.AnalyzeStatementFromParserAST(astStmt, h.ao, stmt, cat.GoogleSQLCatalog(), h.tf)
				if outErr != nil {
					return analyzed{}, outErr
				}

				return analyzed{flatAST: flatAST, out: out, cat: cat}, nil
			}
			out, outErr := googlesql.AnalyzeStatement(stmt, h.ao, cat.GoogleSQLCatalog(), h.tf)
			if outErr != nil {
				return analyzed{}, outErr
			}

			return analyzed{out: out, cat: cat}, nil
		})
		require.NoError(t, aErr, stmt)

		return res
	}

	type expectedInsert struct {
		explicit bool
		colCount int
	}
	cases := []struct {
		name      string
		sql       string
		expects   []expectedInsert
		wantSpans []string
	}{
		{
			name:    "IF FALSE THEN explicit ELSE implicit",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> IF FALSE THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF FALSE THEN implicit ELSE explicit",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> IF FALSE THEN (|> INSERT update) ELSE (|> INSERT replace (tenant_id, region, tier, plan))",
			expects: []expectedInsert{{explicit: true, colCount: 4}},
		},
		{
			name:    "IF FALSE ELSEIF TRUE THEN explicit ELSEIF implicit",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> IF FALSE THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSEIF TRUE THEN (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF NOT TRUE ELSEIF NOT FALSE implicit",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> IF NOT TRUE THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSEIF NOT FALSE THEN (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF NULL THEN explicit ELSE implicit",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> IF NULL THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF FALSE without ELSE skips unselected insert",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> IF FALSE THEN (|> INSERT update (tenant_id, region, tier, plan))",
			expects: nil,
		},
		{
			name:    "nested IF inside IF selects inner ELSE",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> IF TRUE THEN (|> IF NOT TRUE THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> INSERT replace)) ELSE (|> INSERT update (tenant_id, region))",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF inside FORK selects branch 1 ELSE and branch 2",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF FALSE THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> INSERT replace)), (|> SELECT tenant_id, region |> INSERT accounts (tenant_id, region))",
			expects: []expectedInsert{{explicit: false, colCount: 0}, {explicit: true, colCount: 2}},
		},
		{
			name:      "same-table INSERT in both IF branches binds target span to selected ELSE",
			sql:       "FROM accounts |> SELECT tenant_id, region |> IF FALSE THEN (|> SELECT tenant_id, region |> INSERT update (tenant_id, region)) ELSE (|> SELECT tenant_id |> INSERT update (tenant_id))",
			expects:   []expectedInsert{{explicit: true, colCount: 1}},
			wantSpans: []string{"update", "accounts"},
		},
		{
			name:    "int hint plus brace hint with trailing trivia before INSERT",
			sql:     "@1 @{/* } */ a='};}'}   /* comment */   INSERT INTO accounts (tenant_id, region) VALUES ('t1', 'US')",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
	}

	for _, tc := range cases {
		for _, withFlatAST := range []bool{false, true} {
			res := analyze(tc.sql, withFlatAST)
			fr, fErr := sqlir.ExtractFlatResolvedOutput(tc.sql, res.flatAST, res.out, res.cat)
			require.NoError(t, fErr, "%s flatAST=%v", tc.name, withFlatAST)
			require.Len(t, fr.InsertStmts, len(tc.expects), "%s flatAST=%v", tc.name, withFlatAST)
			for i, exp := range tc.expects {
				assert.Equal(t, exp.explicit, fr.InsertStmts[i].HasExplicitColumns, "%s flatAST=%v idx=%d", tc.name, withFlatAST, i)
				assert.Equal(t, exp.colCount, fr.InsertStmts[i].InsertColCount, "%s flatAST=%v idx=%d", tc.name, withFlatAST, i)
			}
			if len(tc.wantSpans) > 0 {
				require.Len(t, fr.TableScans, len(tc.wantSpans), "%s flatAST=%v", tc.name, withFlatAST)
				// Target scan in ELSE must match the second "update" occurrence at byte 162..168, not THEN's 98..104.
				assert.Equal(t, uint32(162), fr.TableScans[0].Start, "%s flatAST=%v", tc.name, withFlatAST)
				assert.Equal(t, uint32(168), fr.TableScans[0].End, "%s flatAST=%v", tc.name, withFlatAST)
				assert.Equal(t, "update", tc.sql[fr.TableScans[0].Start:fr.TableScans[0].End])
				assert.Equal(t, "accounts", tc.sql[fr.TableScans[1].Start:fr.TableScans[1].End])
			}
		}
	}
}

func TestFlatResolvedInsertTargetHintsAndPipeIfRewriteParity(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)
	fourColSchema := []catalog.ColumnMeta{
		{Name: "tenant_id", Type: "STRING", Mode: catalog.ModeRequired},
		{Name: "region", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "tier", Type: "STRING", Mode: catalog.ModeNullable},
		{Name: "plan", Type: "STRING", Mode: catalog.ModeNullable},
	}
	for _, ref := range []catalog.TableRef{
		{Project: "proj", Dataset: "ds", Table: "update"},
		{Project: "proj", Dataset: "ds", Table: "replace"},
	} {
		h.store.PutTable(&catalog.TableMeta{
			Ref:    ref,
			Type:   catalog.TableTypeTable,
			Schema: fourColSchema,
		})
	}

	makeAO := func(rewritePipeIf bool) (*googlesql.AnalyzerOptions, *googlesql.TypeFactory) {
		ao, tf, err := wasm.NewAnalyzerOptions()
		require.NoError(t, err)
		if !rewritePipeIf {
			var setErr error
			wasm.WithLock(func() {
				setErr = ao.EnableRewrite(googlesql.ResolvedASTRewriteRewritePipeIf, false)
				if setErr == nil {
					setErr = ao.EnableRewrite(googlesql.ResolvedASTRewriteRewriteGeneralizedQueryStmt, false)
				}
			})
			require.NoError(t, setErr)
		}

		return ao, tf
	}

	aoLocRew, tfLocRew := makeAO(true)
	aoLocNoRew, tfLocNoRew := makeAO(false)

	type analyzed struct {
		flatAST *sqlir.FlatAST
		out     *googlesql.AnalyzerOutput
		cat     *catalog.Catalog
	}
	analyze := func(stmt string, rewritePipeIf, withFlatAST bool) analyzed {
		t.Helper()
		ao, tf := aoLocRew, tfLocRew
		if !rewritePipeIf {
			ao, tf = aoLocNoRew, tfLocNoRew
		}
		var (
			tokens []syntax.Token
			mask   syntax.TokenTriggerMask
		)
		if withFlatAST {
			tokens, mask = syntax.ScanWithFlags(stmt)
		}
		res, aErr := wasm.WithLockErr(func() (analyzed, error) {
			cat, cErr := catalog.NewCatalogForAnalysis(h.store, nil, nil)
			if cErr != nil {
				return analyzed{}, cErr
			}
			constCat, scErr := googlesql.NewSimpleCatalog("test_consts", tf)
			if scErr != nil {
				return analyzed{}, scErr
			}
			vTrue, vErr := googlesql.NewValueBool(true)
			if vErr != nil {
				return analyzed{}, vErr
			}
			cTrue, cErr := googlesql.NewSimpleConstantCreate([]string{"kTrue"}, vTrue)
			if cErr != nil {
				return analyzed{}, cErr
			}
			if addErr := constCat.AddConstant(cTrue); addErr != nil {
				return analyzed{}, addErr
			}
			multiCat, mErr := googlesql.NewMultiCatalogCreate("test_root", []googlesql.CatalogNode{constCat, cat.GoogleSQLCatalog()})
			if mErr != nil {
				return analyzed{}, mErr
			}
			if withFlatAST {
				pOut, pErr := googlesql.ParseStatement(stmt, h.po)
				if pErr != nil {
					return analyzed{}, pErr
				}
				astStmt, sErr := pOut.Statement()
				if sErr != nil {
					return analyzed{}, sErr
				}
				flatAST, fErr := sqlir.ExtractFlatASTLocked(stmt, astStmt, tokens, mask)
				if fErr != nil {
					return analyzed{}, fErr
				}
				out, outErr := googlesql.AnalyzeStatementFromParserAST(astStmt, ao, stmt, multiCat, tf)
				if outErr != nil {
					return analyzed{}, outErr
				}

				return analyzed{flatAST: flatAST, out: out, cat: cat}, nil
			}
			out, outErr := googlesql.AnalyzeStatement(stmt, ao, multiCat, tf)
			if outErr != nil {
				return analyzed{}, outErr
			}

			return analyzed{out: out, cat: cat}, nil
		})
		require.NoError(t, aErr, stmt)

		return res
	}

	type expectedInsert struct {
		explicit bool
		colCount int
	}
	hintAndCastCases := []struct {
		name    string
		sql     string
		expects []expectedInsert
	}{
		{
			name:    "classic INSERT target int hint",
			sql:     "INSERT INTO accounts @1 (tenant_id, region) VALUES ('t1', 'US')",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
		{
			name:    "classic INSERT target int plus brace hint",
			sql:     "INSERT INTO accounts @1 @{a=1} (tenant_id, region) VALUES ('t1', 'US')",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
		{
			name:    "pipe INSERT target int hint",
			sql:     "FROM accounts |> SELECT tenant_id, region |> INSERT accounts @1 (tenant_id, region)",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
		{
			name:    "pipe INSERT target int plus brace hint",
			sql:     "FROM accounts |> SELECT tenant_id, region |> INSERT accounts @1 @{a=1} (tenant_id, region)",
			expects: []expectedInsert{{explicit: true, colCount: 2}},
		},
		{
			name:    "FORK INSERT with target int hint and second explicit INSERT",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> INSERT update @1), (|> INSERT replace (tenant_id, region, tier, plan))",
			expects: []expectedInsert{{explicit: false, colCount: 0}, {explicit: true, colCount: 4}},
		},
		{
			name:    "IF CAST(FALSE AS BOOL) prunes unselected THEN",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> IF CAST(FALSE AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF SAFE_CAST(NULL AS BOOL) prunes unselected THEN",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> IF SAFE_CAST(NULL AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(0 AS BOOL) prunes unselected THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(0 AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF SAFE_CAST(0 AS BOOLEAN) prunes unselected THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF SAFE_CAST(0 AS BOOLEAN) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST('false' AS BOOL) prunes unselected THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST('false' AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF SAFE_CAST('false' AS BOOLEAN) prunes unselected THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF SAFE_CAST('false' AS BOOLEAN) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST('TRUE' AS BOOL) selects THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST('TRUE' AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(1 AS BOOL) selects THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(1 AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    "IF SAFE_CAST('invalid' AS BOOL) evaluates to NULL and selects ELSE in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF SAFE_CAST('invalid' AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(0x0e AS BOOL) with hex e selects THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(0x0e AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(0x1E AS BOOL) with hex E selects THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(0x1E AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(0xdead AS BOOL) with hex selects THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(0xdead AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(-0x1e AS BOOL) with negative hex selects THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(-0x1e AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(0x0 AS BOOL) prunes unselected THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(0x0 AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(r'false' AS BOOL) prunes unselected THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(r'false' AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(R'TRUE' AS BOOL) selects THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(R'TRUE' AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    "IF SAFE_CAST(r'invalid' AS BOOL) evaluates to NULL and selects ELSE in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF SAFE_CAST(r'invalid' AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(CAST(0 AS INT64) AS BOOL) prunes unselected THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(CAST(0 AS INT64) AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(SAFE_CAST('false' AS STRING) AS BOOL) prunes unselected THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(SAFE_CAST('false' AS STRING) AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(CAST(1 AS INT64) AS BOOL) selects THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(CAST(1 AS INT64) AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(+CAST(0 AS INT64) AS BOOL) prunes unselected THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(+CAST(0 AS INT64) AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(+(+CAST(1 AS INT64)) AS BOOL) selects THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(+(+CAST(1 AS INT64)) AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    "IF CAST(+(-1) AS BOOL) selects THEN in FORK",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST(+(-1) AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)",
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    `IF CAST('\x66alse' AS BOOL) prunes unselected THEN in FORK`,
			sql:     `FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST('\x66alse' AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)`,
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    `IF CAST('\x74rue' AS BOOL) selects THEN in FORK`,
			sql:     `FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST('\x74rue' AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)`,
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    `IF CAST('\u0074rue' AS BOOL) selects THEN in FORK`,
			sql:     `FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST('\u0074rue' AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)`,
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    `IF CAST('''\146alse''' AS BOOL) prunes unselected THEN in FORK`,
			sql:     `FROM accounts |> SELECT tenant_id, region, tier, plan |> FORK (|> IF CAST('''\146alse''' AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)), (|> INSERT replace)`,
			expects: []expectedInsert{{explicit: false, colCount: 0}},
		},
		{
			name:    "TEE pipe INSERT followed by outer pipe INSERT preserves source order",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> TEE (|> INSERT update (tenant_id, region, tier, plan)) |> INSERT replace",
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    "CTE with TEE pipe IF CAST and FORK pipe INSERT preserves source order",
			sql:     "WITH base AS (FROM accounts |> SELECT tenant_id, region, tier, plan) FROM base |> TEE (|> IF CAST(0x0e AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)) |> FORK (|> INSERT replace (tenant_id, region, tier, plan)), (|> INSERT update)",
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
		{
			name:    "named constant kTrue in TEE pipe IF selects THEN",
			sql:     "FROM accounts |> SELECT tenant_id, region, tier, plan |> TEE (|> IF kTrue THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)) |> INSERT replace",
			expects: []expectedInsert{{explicit: true, colCount: 4}, {explicit: false, colCount: 0}},
		},
	}

	for _, tc := range hintAndCastCases {
		for _, rewritePipeIf := range []bool{true, false} {
			for _, withFlatAST := range []bool{false, true} {
				res := analyze(tc.sql, rewritePipeIf, withFlatAST)
				fr, fErr := sqlir.ExtractFlatResolvedOutput(tc.sql, res.flatAST, res.out, res.cat)
				require.NoError(t, fErr, "%s rew=%v ast=%v", tc.name, rewritePipeIf, withFlatAST)
				require.Len(t, fr.InsertStmts, len(tc.expects), "%s rew=%v ast=%v", tc.name, rewritePipeIf, withFlatAST)
				for i, exp := range tc.expects {
					assert.Equal(t, exp.explicit, fr.InsertStmts[i].HasExplicitColumns, "%s rew=%v ast=%v idx=%d", tc.name, rewritePipeIf, withFlatAST, i)
					assert.Equal(t, exp.colCount, fr.InsertStmts[i].InsertColCount, "%s rew=%v ast=%v idx=%d", tc.name, rewritePipeIf, withFlatAST, i)
				}
			}
		}
	}

	// Verify TableScans multiset parity across REWRITE_PIPE_IF/REWRITE_GENERALIZED_QUERY_STMT=true vs false
	// (and exact slice-order parity across flatAST=true vs false under identical rewrites).
	orderInvariantQueries := []struct {
		sql            string
		requireInOrder bool
	}{
		{
			sql:            "FROM accounts |> SELECT tenant_id, region |> INSERT update (tenant_id, region)",
			requireInOrder: true,
		},
		{
			sql: "FROM accounts |> SELECT tenant_id, region, tier, plan |> TEE (|> INSERT update (tenant_id, region, tier, plan)) |> INSERT replace",
		},
		{
			sql: "FROM accounts |> SELECT tenant_id, region, tier, plan |> TEE (|> IF CAST(0x0e AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)) |> INSERT replace",
		},
		{
			sql: "WITH base AS (FROM accounts |> SELECT tenant_id, region, tier, plan) FROM base |> TEE (|> IF CAST(0x0e AS BOOL) THEN (|> INSERT update (tenant_id, region, tier, plan)) ELSE (|> SELECT tenant_id)) |> FORK (|> INSERT replace (tenant_id, region, tier, plan)), (|> INSERT update)",
		},
	}
	for _, q := range orderInvariantQueries {
		resRew := analyze(q.sql, true, true)
		frRew, fErr := sqlir.ExtractFlatResolvedOutput(q.sql, resRew.flatAST, resRew.out, resRew.cat)
		require.NoError(t, fErr, q.sql)

		resRewNoAST := analyze(q.sql, true, false)
		frRewNoAST, fNoErr := sqlir.ExtractFlatResolvedOutput(q.sql, resRewNoAST.flatAST, resRewNoAST.out, resRewNoAST.cat)
		require.NoError(t, fNoErr, q.sql)
		assertTableScanSlicesEqual(t, q.sql+" (rewrites flatAST parity)", frRew.TableScans, frRewNoAST.TableScans)

		for _, withFlatAST := range []bool{false, true} {
			resNoRew := analyze(q.sql, false, withFlatAST)
			frNoRew, nrErr := sqlir.ExtractFlatResolvedOutput(q.sql, resNoRew.flatAST, resNoRew.out, resNoRew.cat)
			require.NoError(t, nrErr, "%s flatAST=%v", q.sql, withFlatAST)
			if q.requireInOrder {
				assertTableScanSlicesEqual(t, q.sql, frRew.TableScans, frNoRew.TableScans)
			} else {
				assertTableScanMultisetEqual(t, q.sql, frRew.TableScans, frNoRew.TableScans)
			}
		}
	}
}

func TestFlatResolvedIsTempAndTVFScanExtraction(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	// 1. Verify ScriptOverlay.AddTempTable populates TableScanInfo.IsTemp == true.
	overlayFr, err := wasm.WithLockErr(func() (*sqlir.FlatResolved, error) {
		ov, ovErr := catalog.NewScriptOverlay(h.tf)
		if ovErr != nil {
			return nil, ovErr
		}
		intType, tErr := h.tf.GetInt64()
		if tErr != nil {
			return nil, tErr
		}
		if addErr := ov.AddTempTable(
			catalog.TableRef{Table: "tmp_items"},
			[]catalog.OverlayColumn{{Name: "id", Type: intType}},
		); addErr != nil {
			return nil, addErr
		}

		cat, catErr := catalog.NewCatalogForAnalysis(h.store, nil, ov)
		if catErr != nil {
			return nil, catErr
		}

		sql := "SELECT t.id, o.order_id FROM tmp_items AS t JOIN orders AS o ON t.id = o.order_id"
		tokens, mask := syntax.ScanWithFlags(sql)
		resLoc, rErr := googlesql.NewParseResumeLocationFromString(sql)
		if rErr != nil {
			return nil, rErr
		}
		pOut, pErr := googlesql.ParseNextScriptStatement(resLoc, h.po)
		if pErr != nil {
			return nil, pErr
		}
		astStmt, sErr := pOut.Statement()
		if sErr != nil {
			return nil, sErr
		}
		flatAST, fErr := sqlir.ExtractFlatASTLocked(sql, astStmt, tokens, mask)
		if fErr != nil {
			return nil, fErr
		}
		aOut, aErr := googlesql.AnalyzeStatementFromParserAST(astStmt, h.ao, sql, cat.GoogleSQLCatalog(), h.tf)
		if aErr != nil {
			return nil, aErr
		}

		return sqlir.ExtractFlatResolvedOutputLocked(sql, flatAST, aOut, cat)
	})
	wasm.MaybeNudgeGC()
	require.NoError(t, err)
	require.Len(t, overlayFr.TableScans, 2)

	var foundTemp, foundPerm bool
	for _, sc := range overlayFr.TableScans {
		if sc.TableRef.Table == "tmp_items" {
			assert.True(t, sc.IsTemp)
			foundTemp = true
		}
		if sc.TableRef.Table == "orders" {
			assert.False(t, sc.IsTemp)
			foundPerm = true
		}
	}
	assert.True(t, foundTemp)
	assert.True(t, foundPerm)

	// 2. Verify ResolvedTVFScan visits ArgumentList scans and predicates.
	tvfSQL := "SELECT result, distance FROM VECTOR_SEARCH((SELECT order_id, status FROM orders WHERE order_ts >= TIMESTAMP '2026-03-01'), 'status', (SELECT 'PAID' AS q), 'q', 5)"
	tvfFr, err := wasm.WithLockErr(func() (*sqlir.FlatResolved, error) {
		cat, catErr := catalog.NewCatalogForAnalysis(h.store, nil, nil)
		if catErr != nil {
			return nil, catErr
		}
		tokens, mask := syntax.ScanWithFlags(tvfSQL)
		resLoc, rErr := googlesql.NewParseResumeLocationFromString(tvfSQL)
		if rErr != nil {
			return nil, rErr
		}
		pOut, pErr := googlesql.ParseNextScriptStatement(resLoc, h.po)
		if pErr != nil {
			return nil, pErr
		}
		astStmt, sErr := pOut.Statement()
		if sErr != nil {
			return nil, sErr
		}
		flatAST, fErr := sqlir.ExtractFlatASTLocked(tvfSQL, astStmt, tokens, mask)
		if fErr != nil {
			return nil, fErr
		}
		aOut, aErr := googlesql.AnalyzeStatementFromParserAST(astStmt, h.ao, tvfSQL, cat.GoogleSQLCatalog(), h.tf)
		if aErr != nil {
			return nil, aErr
		}

		return sqlir.ExtractFlatResolvedOutputLocked(tvfSQL, flatAST, aOut, cat)
	})
	wasm.MaybeNudgeGC()
	require.NoError(t, err)
	require.NotEmpty(t, tvfFr.TableScans)
	assert.Equal(t, "orders", tvfFr.TableScans[0].TableRef.Table)
	assert.NotEmpty(t, tvfFr.PredicateRoots)
}

func TestArrayScanJoinExprPredicateEvaluation(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	eventsMeta := &catalog.TableMeta{
		Ref:                    catalog.TableRef{Project: "proj", Dataset: "ds", Table: "unnest_events"},
		Type:                   catalog.TableTypeTable,
		RequirePartitionFilter: true,
		TimePartitioning: &catalog.TimePartitioning{
			Type:                   "DAY",
			Field:                  "event_date",
			RequirePartitionFilter: true,
		},
		Clustering: &catalog.ClusteringInfo{
			Fields: []string{"customer_id", "region"},
		},
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "event_date", Type: "DATE", Mode: catalog.ModeRequired},
			{Name: "customer_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "region", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "tags", Type: "STRING", Mode: catalog.ModeRepeated},
			{
				Name: "items",
				Type: "STRUCT",
				Mode: catalog.ModeRepeated,
				Fields: []catalog.ColumnMeta{
					{Name: "dt", Type: "DATE", Mode: catalog.ModeNullable},
					{Name: "cid", Type: "INT64", Mode: catalog.ModeNullable},
					{Name: "subdates", Type: "DATE", Mode: catalog.ModeRepeated},
				},
			},
		},
	}
	eventsMeta.Normalize(eventsMeta.Ref)
	h.store.PutTable(eventsMeta)

	otherMeta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "date_batches"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "batch_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "dates", Type: "DATE", Mode: catalog.ModeRepeated},
		},
	}
	otherMeta.Normalize(otherMeta.Ref)
	h.store.PutTable(otherMeta)

	cases := []struct {
		name              string
		sql               string
		wantPartSarg      bool
		wantPartRef       bool
		wantPartArrayJoin bool
		wantCl1Sarg       bool
		wantCl1Ref        bool
	}{
		{
			name:              "inner JOIN UNNEST struct ON does not prune partition or cluster",
			sql:               "SELECT e.id, d FROM unnest_events AS e JOIN UNNEST([STRUCT(DATE '2026-01-01' AS dt, 42 AS cid)]) AS d ON e.event_date = d.dt AND e.customer_id = d.cid",
			wantPartSarg:      false,
			wantPartRef:       true,
			wantPartArrayJoin: true,
			wantCl1Sarg:       false,
			wantCl1Ref:        true,
		},
		{
			name:              "inner JOIN UNNEST scalar ON does not prune partition while WHERE prunes cluster",
			sql:               "SELECT e.id, d FROM unnest_events AS e JOIN UNNEST([DATE '2026-01-01']) AS d ON e.event_date = d WHERE e.customer_id = 42",
			wantPartSarg:      false,
			wantPartRef:       true,
			wantPartArrayJoin: true,
			wantCl1Sarg:       true,
			wantCl1Ref:        true,
		},
		{
			name:              "inner JOIN UNNEST USING does not prune partition or cluster",
			sql:               "SELECT e.id FROM unnest_events AS e JOIN UNNEST([STRUCT(DATE '2026-01-01' AS event_date, 42 AS customer_id)]) USING (event_date, customer_id)",
			wantPartSarg:      false,
			wantPartRef:       true,
			wantPartArrayJoin: true,
			wantCl1Sarg:       false,
			wantCl1Ref:        true,
		},
		{
			name:              "inner JOIN UNNEST table array ON constant does not prune partition or cluster",
			sql:               "SELECT e.id, tag FROM unnest_events AS e JOIN UNNEST(e.tags) AS tag ON e.event_date = DATE '2026-01-01' AND e.customer_id = 42",
			wantPartSarg:      false,
			wantPartRef:       true,
			wantPartArrayJoin: true,
			wantCl1Sarg:       false,
			wantCl1Ref:        true,
		},
		{
			name:              "pipe JOIN UNNEST ON does not prune partition or cluster",
			sql:               "FROM unnest_events AS e |> JOIN UNNEST([STRUCT(DATE '2026-01-01' AS dt, 42 AS cid)]) AS d ON e.event_date = d.dt AND e.customer_id = d.cid |> SELECT e.id",
			wantPartSarg:      false,
			wantPartRef:       true,
			wantPartArrayJoin: true,
			wantCl1Sarg:       false,
			wantCl1Ref:        true,
		},
		{
			name:              "multi-ref CTE with JOIN UNNEST ON stays non-sargable",
			sql:               "WITH a AS (SELECT e.id, e.event_date, e.customer_id FROM unnest_events AS e) SELECT x.id FROM a AS x JOIN UNNEST([DATE '2026-01-01']) AS d1 ON x.event_date = d1 AND x.customer_id = 1 UNION ALL SELECT y.id FROM a AS y JOIN UNNEST([DATE '2026-01-02']) AS d2 ON y.event_date = d2 AND y.customer_id = 2",
			wantPartSarg:      false,
			wantPartRef:       true,
			wantPartArrayJoin: true,
			wantCl1Sarg:       false,
			wantCl1Ref:        true,
		},
		{
			name:              "LEFT JOIN UNNEST ON partition does not prune left scan",
			sql:               "SELECT e.id, d FROM unnest_events AS e LEFT JOIN UNNEST([DATE '2026-01-01']) AS d ON e.event_date = d",
			wantPartSarg:      false,
			wantPartRef:       true,
			wantPartArrayJoin: true,
			wantCl1Sarg:       false,
			wantCl1Ref:        false,
		},
		{
			name:              "LEFT JOIN UNNEST with WHERE on partition and cluster prunes",
			sql:               "SELECT e.id, tag FROM unnest_events AS e LEFT JOIN UNNEST(e.tags) AS tag WHERE e.event_date = DATE '2026-01-01' AND e.customer_id = 42",
			wantPartSarg:      true,
			wantPartRef:       true,
			wantPartArrayJoin: false,
			wantCl1Sarg:       true,
			wantCl1Ref:        true,
		},
		{
			name:              "same-table UNNEST element comparison in WHERE is not sargable",
			sql:               "SELECT e.id, item.dt FROM unnest_events AS e CROSS JOIN UNNEST(e.items) AS item WHERE e.event_date = item.dt AND e.customer_id = item.cid",
			wantPartSarg:      false,
			wantPartRef:       true,
			wantPartArrayJoin: false,
			wantCl1Sarg:       false,
			wantCl1Ref:        true,
		},
		{
			name:              "same-table nested UNNEST element comparison in WHERE is not sargable",
			sql:               "SELECT e.id, sd FROM unnest_events AS e CROSS JOIN UNNEST(e.items) AS item CROSS JOIN UNNEST(item.subdates) AS sd WHERE e.event_date = sd",
			wantPartSarg:      false,
			wantPartRef:       true,
			wantPartArrayJoin: false,
			wantCl1Sarg:       false,
			wantCl1Ref:        false,
		},
		{
			name:              "same-table UNNEST WITH OFFSET comparison in WHERE is not sargable",
			sql:               "SELECT e.id, tag, off FROM unnest_events AS e CROSS JOIN UNNEST(e.tags) AS tag WITH OFFSET AS off WHERE e.event_date = DATE '2026-01-01' AND e.customer_id = off",
			wantPartSarg:      true,
			wantPartRef:       true,
			wantPartArrayJoin: false,
			wantCl1Sarg:       false,
			wantCl1Ref:        true,
		},
		{
			name:              "CROSS JOIN global UNNEST array WHERE equality does not prune partition",
			sql:               "SELECT e.id, d FROM unnest_events AS e CROSS JOIN UNNEST([DATE '2026-01-01']) AS d WHERE e.event_date = d AND e.customer_id = 42",
			wantPartSarg:      false,
			wantPartRef:       true,
			wantPartArrayJoin: false,
			wantCl1Sarg:       true,
			wantCl1Ref:        true,
		},
		{
			name:              "global UNNEST LHS JOIN table ON equality does not prune partition",
			sql:               "SELECT e.id, d FROM UNNEST([DATE '2026-01-01']) AS d JOIN unnest_events AS e ON e.event_date = d WHERE e.customer_id = 42",
			wantPartSarg:      false,
			wantPartRef:       true,
			wantPartArrayJoin: false,
			wantCl1Sarg:       true,
			wantCl1Ref:        true,
		},
		{
			name:              "WHERE partition IN UNNEST global array prunes",
			sql:               "SELECT e.id FROM unnest_events AS e WHERE e.event_date IN UNNEST([DATE '2026-01-01']) AND e.customer_id = 42",
			wantPartSarg:      true,
			wantPartRef:       true,
			wantPartArrayJoin: false,
			wantCl1Sarg:       true,
			wantCl1Ref:        true,
		},
		{
			name:              "other-table UNNEST element comparison is sargable",
			sql:               "SELECT e.id, d FROM date_batches AS b CROSS JOIN UNNEST(b.dates) AS d JOIN unnest_events AS e ON e.event_date = d WHERE e.customer_id = 42",
			wantPartSarg:      true,
			wantPartRef:       true,
			wantPartArrayJoin: false,
			wantCl1Sarg:       true,
			wantCl1Ref:        true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fr := h.extractFlat(t, tc.sql)
			var evScan *sqlir.TableScanInfo
			for i := range fr.TableScans {
				if fr.TableScans[i].TableRef.Table == "unnest_events" {
					evScan = &fr.TableScans[i]
					break
				}
			}
			require.NotNil(t, evScan, "expected unnest_events scan for %s", tc.sql)
			assert.Equal(t, tc.wantPartSarg, evScan.PartitionSargable, "PartitionSargable")
			assert.Equal(t, tc.wantPartRef, evScan.PartitionReferenced, "PartitionReferenced")
			assert.Equal(t, tc.wantPartArrayJoin, evScan.PartitionInArrayJoinOn, "PartitionInArrayJoinOn")
			assert.Equal(t, tc.wantCl1Sarg, evScan.IsClusterSargable(1), "IsClusterSargable(1)")
			assert.Equal(t, tc.wantCl1Ref, evScan.IsClusterReferenced(1), "IsClusterReferenced(1)")
		})
	}
}
