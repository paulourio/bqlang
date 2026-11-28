package sqlir_test

import (
	"cmp"
	"slices"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
)

func TestScanOriginsPartitionAndTemporalWrappers(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	prunableQueries := []string{
		"SELECT order_id FROM orders WHERE order_ts >= TIMESTAMP '2026-03-01 00:00:00 UTC'",
		"SELECT order_id FROM orders WHERE order_ts BETWEEN TIMESTAMP '2026-03-01' AND TIMESTAMP '2026-03-02'",
		"SELECT order_id FROM orders WHERE order_ts = TIMESTAMP '2026-03-01' OR order_ts = TIMESTAMP '2026-03-02'",
		"SELECT order_id FROM orders WHERE DATE(order_ts) = DATE '2026-03-01'",
		"SELECT order_id FROM orders WHERE DATE(order_ts, 'America/Sao_Paulo') = DATE '2026-03-01'",
		"SELECT order_id FROM orders WHERE CAST(order_ts AS DATE) BETWEEN DATE '2026-03-01' AND DATE '2026-03-07'",
		"SELECT order_id FROM orders WHERE CAST(order_ts AS DATETIME) >= DATETIME '2026-03-01 00:00:00'",
		"SELECT order_id FROM orders WHERE EXTRACT(DATE FROM order_ts) = DATE '2026-03-01'",
		"SELECT order_id FROM orders WHERE EXTRACT(DATE FROM order_ts AT TIME ZONE 'America/Sao_Paulo') = DATE '2026-03-01'",
		"SELECT order_id FROM orders WHERE TIMESTAMP_TRUNC(order_ts, DAY) = TIMESTAMP '2026-03-01 00:00:00 UTC'",
		"SELECT order_id FROM orders WHERE DATE_TRUNC(DATE(order_ts), MONTH) = DATE '2026-03-01'",
		"SELECT order_id FROM orders WHERE TIMESTAMP_ADD(order_ts, INTERVAL 1 HOUR) >= TIMESTAMP '2026-03-01 00:00:00 UTC'",
		"SELECT order_id FROM orders WHERE TIMESTAMP_SUB(order_ts, INTERVAL 1 HOUR) >= TIMESTAMP '2026-03-01 00:00:00 UTC'",
		"SELECT kind FROM telemetry WHERE TIMESTAMP(event_dt) >= TIMESTAMP '2026-03-01 00:00:00 UTC'",
		"SELECT kind FROM telemetry WHERE DATETIME(event_dt) >= DATETIME '2026-03-01 00:00:00'",
		"SELECT o.order_id FROM orgs g JOIN orders o ON o.order_ts >= g.created_ts",
		"WITH c AS (SELECT order_id, order_ts FROM orders) SELECT order_id FROM c WHERE order_ts >= TIMESTAMP '2026-03-01'",
		"WITH d AS (SELECT order_id, DATE(order_ts) AS day FROM orders) SELECT order_id FROM d WHERE day = DATE '2026-03-01'",
		"SELECT DATE(order_ts) AS day, COUNT(*) FROM orders GROUP BY day HAVING day = DATE '2026-03-01'",
		"FROM orders |> WHERE order_ts >= TIMESTAMP '2026-03-01' |> SELECT order_id",
		"FROM orders |> EXTEND DATE(order_ts) AS day |> WHERE day = DATE '2026-03-01' |> SELECT order_id",
		"DELETE FROM orders WHERE order_ts < TIMESTAMP '2025-01-01'",
		"SELECT msg FROM raw_logs WHERE _PARTITIONDATE = DATE '2026-03-01'",
		"SELECT bucket_id FROM range_tbl WHERE bucket_id BETWEEN 10 AND 20",
		"SELECT bucket_id FROM range_tbl WHERE RANGE_CONTAINS(valid_range, DATE '2026-03-01') AND bucket_id = 10",
	}

	for _, q := range prunableQueries {
		fr := h.extractFlat(t, q)
		targets, states := sqlir.AnalyzeScanTargets(fr)
		require.NotEmpty(t, targets, q)
		foundPrunable := false
		for _, sc := range targets {
			if sc.PartitionRequired || sc.PartitionOptional {
				if states[sc.ScanID].PartSargable {
					foundPrunable = true
				}
			}
		}
		assert.True(t, foundPrunable, "expected sargable partition scan for %q", q)
	}

	nonPrunableQueries := []string{
		"SELECT order_id FROM orders WHERE DATETIME(order_ts) >= DATETIME '2026-03-01 00:00:00'",
		"SELECT order_id FROM orders WHERE EXTRACT(DATETIME FROM order_ts) >= DATETIME '2026-03-01 00:00:00'",
		"SELECT order_id FROM orders WHERE UNIX_SECONDS(order_ts) >= 1700000000",
		"SELECT order_id FROM orders WHERE COALESCE(order_ts, TIMESTAMP '2026-01-01') >= TIMESTAMP '2026-03-01'",
		"SELECT order_id FROM orders WHERE SAFE.DATE(order_ts) = DATE '2026-03-01'",
		"SELECT order_id FROM orders WHERE SAFE_CAST(order_ts AS DATE) = DATE '2026-03-01'",
		"SELECT order_id FROM orders WHERE EXTRACT(HOUR FROM order_ts) = 12",
		"SELECT order_id FROM orders WHERE EXTRACT(YEAR FROM order_ts) = 2026",
		"SELECT order_id FROM orders WHERE CAST(order_ts AS STRING) LIKE '2026%'",
		"SELECT order_id FROM orders WHERE TIMESTAMP_DIFF(CURRENT_TIMESTAMP(), order_ts, DAY) <= 7",
		"SELECT order_id FROM orders WHERE order_ts + INTERVAL 1 HOUR >= TIMESTAMP '2026-03-01'",
		"SELECT order_id FROM orders WHERE TIMESTAMP_ADD(order_ts, INTERVAL order_id HOUR) >= TIMESTAMP '2026-03-01'",
		"SELECT order_id FROM orders WHERE DATE(order_ts) = DATE '2026-03-01' OR status = 'OPEN'",
		"SELECT order_id FROM orders WHERE order_ts >= TIMESTAMP '2026-03-01' OR status = 'OPEN'",
		"SELECT order_id FROM orders WHERE order_ts >= ship_ts",
	}

	for _, q := range nonPrunableQueries {
		fr := h.extractFlat(t, q)
		targets, states := sqlir.AnalyzeScanTargets(fr)
		require.Len(t, targets, 1, q)
		st := states[targets[0].ScanID]
		assert.False(t, st.PartSargable, "expected non-sargable partition for %q", q)
		assert.True(t, st.PartReferenced, "expected referenced partition for %q", q)
	}
}

func TestScanOriginsLosslessCastsAndPartitionOnlyBlocking(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	// Lossless upcast INT32 -> INT64 / FLOAT64 / NUMERIC works in range_tbl if partition col were INT32,
	// and DATE -> DATETIME works on event_dt. SAFE_CAST must NOT unwrap.
	frUpcast := h.extractFlat(t, "SELECT kind FROM telemetry WHERE CAST(event_dt AS DATETIME) = DATETIME '2026-03-01 00:00:00'")
	assert.True(t, frUpcast.TableScans[0].PartitionSargable)

	frSafe := h.extractFlat(t, "SELECT kind FROM telemetry WHERE SAFE_CAST(event_dt AS DATETIME) = DATETIME '2026-03-01 00:00:00'")
	assert.False(t, frSafe.TableScans[0].PartitionSargable)
	assert.True(t, frSafe.TableScans[0].PartitionReferenced)

	// Temporal-wrapped column gives PartitionOnly credit: prunes partition, must NOT give clustering credit!
	frTemporalCluster := h.extractFlat(t, "SELECT event_ts FROM ts_clustered WHERE DATE(event_ts) = DATE '2026-03-01'")
	require.Len(t, frTemporalCluster.TableScans, 1)
	sc := frTemporalCluster.TableScans[0]
	assert.True(t, sc.PartitionSargable)
	assert.False(t, sc.IsClusterSargable(1), "temporal wrapper must NOT satisfy clustering")
	assert.True(t, sc.IsClusterReferenced(1))
}

func TestScanOriginsDeMorganAndWithExpr(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	// NOT (A OR B) <=> (NOT A) AND (NOT B) -> sargable!
	frDeMorganAnd := h.extractFlat(t, "SELECT order_id FROM orders WHERE NOT (order_ts < TIMESTAMP '2026-01-01' OR status = 'OPEN')")
	assert.True(t, frDeMorganAnd.TableScans[0].PartitionSargable)

	// NOT (A AND B) <=> (NOT A) OR (NOT B) -> NOT sargable!
	frDeMorganOr := h.extractFlat(t, "SELECT order_id FROM orders WHERE NOT (order_ts = TIMESTAMP '2026-01-01' AND status = 'OPEN')")
	assert.False(t, frDeMorganOr.TableScans[0].PartitionSargable)
	assert.True(t, frDeMorganOr.TableScans[0].PartitionReferenced)

	// ResolvedSubqueryExpr.InExpr sargability via SQL.
	frSubqIn := h.extractFlat(t, "SELECT order_id FROM orders WHERE order_ts IN (SELECT created_ts FROM orgs)")
	assert.True(t, frSubqIn.TableScans[0].PartitionSargable)

	// ResolvedWithExpr body unwrapping on FlatResolved.
	frWithExpr := &sqlir.FlatResolved{
		Exprs: []sqlir.FlatResolvedExpr{
			{Kind: uint16(googlesql.ResolvedNodeKindResolvedWithExpr), FirstChild: 1, SubtreeEnd: 5, AuxIdx: 0},
			{Kind: uint16(googlesql.ResolvedNodeKindResolvedFunctionCall), Parent: 0, FirstChild: 2, SubtreeEnd: 5, StrIdx: 1, AuxIdx: 0},
			{Kind: uint16(googlesql.ResolvedNodeKindResolvedColumnRef), Parent: 1, NextSibling: 3, SubtreeEnd: 3, ColID: 7},
			{Kind: uint16(googlesql.ResolvedNodeKindResolvedLiteral), Parent: 1, SubtreeEnd: 4},
		},
		Strings: []string{"", "$equal"},
		TableScans: []sqlir.TableScanInfo{
			{
				ScanID:            1,
				Meta:              h.ordersMeta(t),
				PartitionOptional: true,
				ColumnIDs:         []int32{1},
				TableColNames:     []string{"order_ts"},
			},
		},
		ComputedCols: []sqlir.ComputedColInfo{
			{ColID: 7, ExprID: 2},
		},
		FunctionCalls: []sqlir.FunctionCallInfo{
			{ExprID: 1, FuncKey: "$equal", ArgExprIDs: []uint32{2, 3}},
		},
		WithExprs: []sqlir.WithExprInfo{
			{ExprID: 0, BodyExprID: 1},
		},
		PredicateRoots: []sqlir.PredicateRootInfo{
			{ExprID: 0},
		},
	}
	// Seed ColID 7 directly via ColumnIDs on TableScanInfo? No: ColID 1 is order_ts and ColID 7 refers to order_ts?
	// Let's make Expr 2 reference ColID 1 directly inside the WithExpr body!
	frWithExpr.Exprs[2].ColID = 1
	statesWithExpr := sqlir.EvaluateScanPredicateStates(frWithExpr)
	assert.True(t, statesWithExpr[1].PartSargable)
	assert.True(t, frWithExpr.TableScans[0].PartitionSargable)
}

func TestScanOriginsClusteringRanksAndStructFields(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	// Secondary cluster without leading cluster.
	frSec := h.extractFlat(t, "SELECT plan FROM accounts WHERE region = 'US'")
	require.Len(t, frSec.TableScans, 1)
	scSec := frSec.TableScans[0]
	assert.False(t, scSec.IsClusterSargable(1))
	assert.False(t, scSec.IsClusterReferenced(1))
	assert.True(t, scSec.IsClusterSargable(2))
	assert.Equal(t, 2, scSec.LowestReferencedSecondaryCluster(3))

	// Leading cluster via LIKE / STARTS_WITH / IN.
	for _, q := range []string{
		"SELECT plan FROM accounts WHERE tenant_id LIKE 'acme%'",
		"SELECT plan FROM accounts WHERE STARTS_WITH(tenant_id, 'acme')",
		"SELECT plan FROM accounts WHERE tenant_id IN ('acme', 'globex')",
		"SELECT plan FROM accounts WHERE tenant_id IN (SELECT tenant_id FROM orgs)",
	} {
		fr := h.extractFlat(t, q)
		assert.True(t, fr.TableScans[0].IsClusterSargable(1), q)
	}

	// Nested STRUCT field path ctx.org_id and multi-level ctx.nested.team.
	frStruct := h.extractFlat(t, "SELECT ctx.nested.team FROM telemetry WHERE event_dt = DATE '2026-03-01' AND ctx.org_id = 42")
	require.Len(t, frStruct.TableScans, 1)
	assert.True(t, frStruct.TableScans[0].PartitionSargable)
	assert.True(t, frStruct.TableScans[0].IsClusterSargable(1))

	var foundNested bool
	for _, sf := range frStruct.StructFields {
		if sf.FieldPath == "ctx.nested.team" {
			foundNested = true
			assert.Equal(t, uint32(1), sf.ScanID)
			assert.True(t, sf.Nullable())
		}
	}
	assert.True(t, foundNested)
}

func TestScanOriginsSetOpsWildcardsAndFallbackSpans(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	// Set-op propagation across UNION ALL inside a CTE.
	setOpSQL := `
WITH u AS (
  SELECT order_id, order_ts FROM orders
  UNION ALL
  SELECT order_id, ship_ts AS order_ts FROM orders
)
SELECT order_id FROM u WHERE order_ts >= TIMESTAMP '2026-03-01'
`
	frSetOp := h.extractFlat(t, setOpSQL)
	require.Len(t, frSetOp.TableScans, 2)
	assert.True(t, frSetOp.TableScans[0].PartitionSargable)
	assert.False(t, frSetOp.TableScans[1].PartitionSargable, "second branch projects non-partition ship_ts")

	setOpBothSQL := `
WITH u AS (
  SELECT order_id, order_ts FROM orders
  UNION ALL
  SELECT order_id, order_ts FROM orders
)
SELECT order_id FROM u WHERE order_ts >= TIMESTAMP '2026-03-01'
`
	frSetOpBoth := h.extractFlat(t, setOpBothSQL)
	require.Len(t, frSetOpBoth.TableScans, 2)
	assert.True(t, frSetOpBoth.TableScans[0].PartitionSargable)
	assert.True(t, frSetOpBoth.TableScans[1].PartitionSargable)

	// Wildcard tables suppress optional partition and clustering, but preserve require_partition_filter.
	frWildOpt := h.extractFlat(t, "SELECT tenant_id FROM `proj.ds.events_*`")
	targetsOpt, _ := sqlir.AnalyzeScanTargets(frWildOpt)
	assert.Empty(t, targetsOpt)

	frWildReq := h.extractFlat(t, "SELECT event_dt FROM `proj.ds.strict_wild_*`")
	targetsReq, statesReq := sqlir.AnalyzeScanTargets(frWildReq)
	require.Len(t, targetsReq, 1)
	assert.True(t, targetsReq[0].PartitionRequired)
	assert.False(t, statesReq[targetsReq[0].ScanID].PartSargable)

	// ResolveFallbackTableSpans updates scans with !HasResolvedSpan.
	frFallback := &sqlir.FlatResolved{
		TableScans: []sqlir.TableScanInfo{
			{
				ScanID:          1,
				FullName:        "proj.ds.orders",
				HasResolvedSpan: false,
				Start:           0,
				End:             100,
			},
		},
	}
	sqlir.ResolveFallbackTableSpans(frFallback, []sqlir.FallbackTableSpan{
		{Name: "proj.ds.orders", Start: 21, End: 35},
	})
	assert.Equal(t, uint32(21), frFallback.TableScans[0].Start)
	assert.Equal(t, uint32(35), frFallback.TableScans[0].End)
}

func TestScanOriginsCorrelatedSubqueryNoOuterLeak(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	// Correlated scalar subquery in SELECT must not mark outer orders PartitionSargable.
	frScalar := h.extractFlat(
		t,
		"SELECT order_id, (SELECT COUNT(*) FROM orgs WHERE orders.order_ts >= TIMESTAMP '2026-03-01') AS cnt FROM orders",
	)
	require.Len(t, frScalar.TableScans, 2)
	assert.False(t, frScalar.TableScans[0].PartitionSargable)
	assert.False(t, frScalar.TableScans[0].PartitionReferenced)

	// Correlated OR EXISTS must not mark outer orders PartitionSargable.
	frOrExists := h.extractFlat(
		t,
		"SELECT order_id FROM orders WHERE status = 'A' OR EXISTS (SELECT 1 FROM orgs WHERE orders.order_ts >= TIMESTAMP '2026-03-01')",
	)
	require.Len(t, frOrExists.TableScans, 2)
	assert.False(t, frOrExists.TableScans[0].PartitionSargable)

	// Correlated NOT EXISTS must not mark outer orders PartitionSargable.
	frNotExists := h.extractFlat(
		t,
		"SELECT order_id FROM orders WHERE NOT EXISTS (SELECT 1 FROM orgs WHERE orders.order_ts >= TIMESTAMP '2026-03-01')",
	)
	require.Len(t, frNotExists.TableScans, 2)
	assert.False(t, frNotExists.TableScans[0].PartitionSargable)

	// Positive control: uncorrelated filter on scan owned inside EXISTS still credits inner scan.
	frInnerExists := h.extractFlat(
		t,
		"SELECT org_id FROM orgs WHERE EXISTS (SELECT 1 FROM orders WHERE orders.order_ts >= TIMESTAMP '2026-03-01')",
	)
	require.Len(t, frInnerExists.TableScans, 2)
	assert.True(t, frInnerExists.TableScans[1].PartitionSargable)

	// Aliased correlated column inside subquery must not credit outer orders scan.
	frAliasedCorr := h.extractFlat(
		t,
		"SELECT order_id FROM orders WHERE EXISTS (SELECT 1 FROM (SELECT orders.order_ts AS ots FROM orgs) AS sub WHERE sub.ots >= TIMESTAMP '2026-03-01')",
	)
	require.Len(t, frAliasedCorr.TableScans, 2)
	assert.False(t, frAliasedCorr.TableScans[0].PartitionSargable)

	// Correlated reference to outer CTE must not credit CTE's underlying orders scan.
	frCTECorr := h.extractFlat(
		t,
		"WITH c AS (SELECT order_id, order_ts FROM orders) SELECT c.order_id, (SELECT COUNT(*) FROM orgs WHERE c.order_ts >= TIMESTAMP '2026-03-01') AS cnt FROM c",
	)
	require.Len(t, frCTECorr.TableScans, 2)
	assert.False(t, frCTECorr.TableScans[0].PartitionSargable)

	// CTE referenced exclusively inside EXISTS still allows inner filter to credit CTE's orders scan.
	frCTEExclusive := h.extractFlat(
		t,
		"WITH c AS (SELECT order_id, order_ts FROM orders) SELECT org_id FROM orgs WHERE EXISTS (SELECT 1 FROM c WHERE c.order_ts >= TIMESTAMP '2026-03-01')",
	)
	require.Len(t, frCTEExclusive.TableScans, 2)
	assert.True(t, frCTEExclusive.TableScans[0].PartitionSargable)

	// Multi-hop CTE chain referenced exclusively inside EXISTS credits orders scan.
	frMultiHopExclusive := h.extractFlat(
		t,
		`WITH
  c0 AS (SELECT order_id, order_ts FROM orders),
  c1 AS (SELECT order_id, order_ts FROM c0)
SELECT org_id FROM orgs WHERE EXISTS (SELECT 1 FROM c1 WHERE c1.order_ts >= TIMESTAMP '2026-03-01')`,
	)
	require.Len(t, frMultiHopExclusive.TableScans, 2)
	assert.True(t, frMultiHopExclusive.TableScans[0].PartitionSargable)

	// Negative control: c0 also used in outer query must NOT get sargable credit from EXISTS over c1.
	frMultiHopShared := h.extractFlat(
		t,
		`WITH
  c0 AS (SELECT order_id, order_ts FROM orders),
  c1 AS (SELECT order_id, order_ts FROM c0)
SELECT c0.order_id FROM c0 WHERE EXISTS (SELECT 1 FROM c1 WHERE c0.order_ts >= TIMESTAMP '2026-03-01')`,
	)
	require.Len(t, frMultiHopShared.TableScans, 1)
	assert.False(t, frMultiHopShared.TableScans[0].PartitionSargable)
}

func TestScanOriginsWithRecursivePropagation(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	sql := `
WITH RECURSIVE r AS (
  SELECT order_id, order_ts, 1 AS lvl FROM orders
  UNION ALL
  SELECT order_id, order_ts, lvl + 1 FROM r WHERE lvl < 3
)
SELECT order_id FROM r WHERE order_ts >= TIMESTAMP '2026-03-01'
`
	fr := h.extractFlat(t, sql)
	require.Len(t, fr.RecursiveScans, 1)
	require.Len(t, fr.RecursiveRefs, 1)
	require.Len(t, fr.TableScans, 1)
	assert.True(t, fr.TableScans[0].PartitionSargable)

	// Verify ModeRequired propagation through recursive CTE vs nullable recursive term.
	frReq := h.extractFlat(
		t,
		`WITH RECURSIVE r AS (
  SELECT order_id, 1 AS lvl FROM orders
  UNION ALL
  SELECT order_id, lvl + 1 FROM r WHERE lvl < 3
)
SELECT order_id FROM r`,
	)
	require.Len(t, frReq.OutputColumns, 1)
	assert.True(t, frReq.OutputColumns[0].NotNull)
	assert.False(t, frReq.IsColumnNullable(frReq.OutputColumns[0].ColID))

	frNullable := h.extractFlat(
		t,
		`WITH RECURSIVE r AS (
  SELECT order_id, 1 AS lvl FROM orders
  UNION ALL
  SELECT CAST(NULL AS INT64), lvl + 1 FROM r WHERE lvl < 3
)
SELECT order_id FROM r`,
	)
	require.Len(t, frNullable.OutputColumns, 1)
	assert.False(t, frNullable.OutputColumns[0].NotNull)
	assert.True(t, frNullable.IsColumnNullable(frNullable.OutputColumns[0].ColID))

	// Chained WITH RECURSIVE r1 -> r2 propagates ModeRequired cleanly.
	frChainedReq := h.extractFlat(
		t,
		`WITH RECURSIVE
  r1 AS (
    SELECT order_id, 1 AS lvl FROM orders
    UNION ALL
    SELECT order_id, lvl + 1 FROM r1 WHERE lvl < 3
  ),
  r2 AS (
    SELECT order_id, lvl FROM r1
    UNION ALL
    SELECT order_id, lvl + 1 FROM r2 WHERE lvl < 5
  )
SELECT order_id FROM r2`,
	)
	require.Len(t, frChainedReq.OutputColumns, 1)
	assert.True(t, frChainedReq.OutputColumns[0].NotNull)
	assert.False(t, frChainedReq.IsColumnNullable(frChainedReq.OutputColumns[0].ColID))

	// Chained WITH RECURSIVE where r2 introduces NULL must remain nullable.
	frChainedNull := h.extractFlat(
		t,
		`WITH RECURSIVE
  r1 AS (
    SELECT order_id, 1 AS lvl FROM orders
    UNION ALL
    SELECT order_id, lvl + 1 FROM r1 WHERE lvl < 3
  ),
  r2 AS (
    SELECT order_id, lvl FROM r1
    UNION ALL
    SELECT CAST(NULL AS INT64), lvl + 1 FROM r2 WHERE lvl < 5
  )
SELECT order_id FROM r2`,
	)
	require.Len(t, frChainedNull.OutputColumns, 1)
	assert.False(t, frChainedNull.OutputColumns[0].NotNull)
	assert.True(t, frChainedNull.IsColumnNullable(frChainedNull.OutputColumns[0].ColID))

	// Chained WITH RECURSIVE preserves ModeRepeated ARRAY columns.
	frChainedArr := h.extractFlat(
		t,
		`WITH RECURSIVE
  r1 AS (
    SELECT order_id, tags, 1 AS lvl FROM orders
    UNION ALL
    SELECT order_id, tags, lvl + 1 FROM r1 WHERE lvl < 2
  ),
  r2 AS (
    SELECT order_id, tags, lvl FROM r1
    UNION ALL
    SELECT order_id, tags, lvl + 1 FROM r2 WHERE lvl < 4
  )
SELECT tags FROM r2`,
	)
	require.Len(t, frChainedArr.OutputColumns, 1)
	assert.Equal(t, catalog.ModeRepeated, frChainedArr.ColumnMode(frChainedArr.OutputColumns[0].ColID))
	assert.False(t, frChainedArr.IsColumnNullable(frChainedArr.OutputColumns[0].ColID))
	assert.True(t, frChainedArr.OutputColumns[0].NotNull)

	// Negative control: LEFT JOIN nullifying tags inside recursive term downgrades ModeRepeated to ModeNullable.
	frRecArrNullified := h.extractFlat(
		t,
		`WITH RECURSIVE
  r1 AS (
    SELECT order_id, tags, 1 AS lvl FROM orders
    UNION ALL
    SELECT r1.order_id, o.tags, r1.lvl + 1
    FROM r1 LEFT JOIN orders AS o ON r1.order_id = o.order_id
    WHERE r1.lvl < 3
  )
SELECT tags FROM r1`,
	)
	require.Len(t, frRecArrNullified.OutputColumns, 1)
	assert.Equal(t, catalog.ModeNullable, frRecArrNullified.ColumnMode(frRecArrNullified.OutputColumns[0].ColID))
	assert.True(t, frRecArrNullified.IsColumnNullable(frRecArrNullified.OutputColumns[0].ColID))
	assert.False(t, frRecArrNullified.OutputColumns[0].NotNull)
}

func TestScanOriginsRangeFunctionsIntraScan(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)

	// Intra-scan RANGE_CONTAINS(valid_range, dt) must NOT mark dt sargable.
	frIntraContains := h.extractFlat(t, "SELECT id FROM range_date_tbl WHERE RANGE_CONTAINS(valid_range, dt)")
	require.Len(t, frIntraContains.TableScans, 1)
	assert.False(t, frIntraContains.TableScans[0].PartitionSargable)
	assert.True(t, frIntraContains.TableScans[0].PartitionReferenced)

	// Intra-scan RANGE_OVERLAPS with same-table range must NOT mark dt sargable.
	frIntraOverlaps := h.extractFlat(
		t,
		"SELECT id FROM range_date_tbl WHERE RANGE_OVERLAPS(valid_range, RANGE(dt, DATE_ADD(dt, INTERVAL 1 DAY)))",
	)
	require.Len(t, frIntraOverlaps.TableScans, 1)
	assert.False(t, frIntraOverlaps.TableScans[0].PartitionSargable)

	// Constant RANGE_CONTAINS against partition column dt IS sargable.
	frConstContains := h.extractFlat(
		t,
		"SELECT id FROM range_date_tbl WHERE RANGE_CONTAINS(RANGE(DATE '2026-01-01', DATE '2026-01-31'), dt)",
	)
	require.Len(t, frConstContains.TableScans, 1)
	assert.True(t, frConstContains.TableScans[0].PartitionSargable)
}

func TestResolveFallbackTableSpansWrapAround(t *testing.T) {
	t.Parallel()

	fr := &sqlir.FlatResolved{
		TableScans: []sqlir.TableScanInfo{
			{ScanID: 1, FullName: "proj.ds.orders", HasResolvedSpan: false},
			{ScanID: 2, FullName: "proj.ds.orgs", HasResolvedSpan: false},
			{ScanID: 3, FullName: "proj.ds.accounts", HasResolvedSpan: false},
		},
	}

	astSpans := []sqlir.FallbackTableSpan{
		{Name: "proj.ds.orders", Start: 7, End: 13},
		{Name: "proj.ds.accounts", Start: 45, End: 53},
		{Name: "proj.ds.orgs", Start: 80, End: 84},
	}

	sqlir.ResolveFallbackTableSpans(fr, astSpans)
	assert.Equal(t, uint32(7), fr.TableScans[0].Start)
	assert.Equal(t, uint32(13), fr.TableScans[0].End)
	assert.Equal(t, uint32(80), fr.TableScans[1].Start)
	assert.Equal(t, uint32(84), fr.TableScans[1].End)
	assert.Equal(t, uint32(45), fr.TableScans[2].Start)
	assert.Equal(t, uint32(53), fr.TableScans[2].End)

	// Scans with HasResolvedSpan == true advance astIdx so subsequent unresolved same-table scans get their own span.
	frMixed := &sqlir.FlatResolved{
		TableScans: []sqlir.TableScanInfo{
			{ScanID: 1, FullName: "proj.ds.orders", HasResolvedSpan: true, Start: 7, End: 13},
			{ScanID: 2, FullName: "proj.ds.orders", HasResolvedSpan: false},
		},
	}
	sqlir.ResolveFallbackTableSpans(frMixed, []sqlir.FallbackTableSpan{
		{Name: "proj.ds.orders", Start: 7, End: 13},
		{Name: "proj.ds.orders", Start: 30, End: 36},
	})
	assert.Equal(t, uint32(7), frMixed.TableScans[0].Start)
	assert.Equal(t, uint32(13), frMixed.TableScans[0].End)
	assert.Equal(t, uint32(30), frMixed.TableScans[1].Start)
	assert.Equal(t, uint32(36), frMixed.TableScans[1].End)

	// Duplicate-table out-of-order scans must not collide on astSpans[0].
	frDupOutOfOrder := &sqlir.FlatResolved{
		TableScans: []sqlir.TableScanInfo{
			{ScanID: 1, FullName: "proj.ds.orders", HasResolvedSpan: false},
			{ScanID: 2, FullName: "proj.ds.orgs", HasResolvedSpan: false},
			{ScanID: 3, FullName: "proj.ds.orders", HasResolvedSpan: false},
		},
	}
	sqlir.ResolveFallbackTableSpans(frDupOutOfOrder, []sqlir.FallbackTableSpan{
		{Name: "proj.ds.orders", Start: 7, End: 13},
		{Name: "proj.ds.orders", Start: 30, End: 36},
		{Name: "proj.ds.orgs", Start: 50, End: 54},
	})
	assert.Equal(t, uint32(7), frDupOutOfOrder.TableScans[0].Start)
	assert.Equal(t, uint32(13), frDupOutOfOrder.TableScans[0].End)
	assert.Equal(t, uint32(50), frDupOutOfOrder.TableScans[1].Start)
	assert.Equal(t, uint32(54), frDupOutOfOrder.TableScans[1].End)
	assert.Equal(t, uint32(30), frDupOutOfOrder.TableScans[2].Start)
	assert.Equal(t, uint32(36), frDupOutOfOrder.TableScans[2].End)

	// Qualified base table scan must not bind to an earlier unqualified CTE span with the same short name.
	frCTECollision := &sqlir.FlatResolved{
		TableScans: []sqlir.TableScanInfo{
			{ScanID: 1, FullName: "proj.ds.orders", HasResolvedSpan: false},
		},
	}
	sqlir.ResolveFallbackTableSpans(frCTECollision, []sqlir.FallbackTableSpan{
		{Name: "orders", Start: 42, End: 48},
		{Name: "proj.ds.orders", Start: 69, End: 83},
	})
	assert.Equal(t, uint32(69), frCTECollision.TableScans[0].Start)
	assert.Equal(t, uint32(83), frCTECollision.TableScans[0].End)

	// Two-part dataset.table reference also prefers qualified span over CTE short name.
	frCTETwoPart := &sqlir.FlatResolved{
		TableScans: []sqlir.TableScanInfo{
			{ScanID: 1, FullName: "proj.ds.orders", HasResolvedSpan: false},
		},
	}
	sqlir.ResolveFallbackTableSpans(frCTETwoPart, []sqlir.FallbackTableSpan{
		{Name: "orders", Start: 42, End: 48},
		{Name: "ds.orders", Start: 69, End: 78},
	})
	assert.Equal(t, uint32(69), frCTETwoPart.TableScans[0].Start)
	assert.Equal(t, uint32(78), frCTETwoPart.TableScans[0].End)
}

func TestResolveFallbackTableSpansSyntheticDMLAndDefensiveCases(t *testing.T) {
	t.Parallel()

	// 1. CTE span + 2-way mixed-qual self-join without FlatAST filtering.
	frCTEAndJoin := &sqlir.FlatResolved{
		TableScans: []sqlir.TableScanInfo{
			{ScanID: 1, FullName: "proj.ds.orders", HasResolvedSpan: false},
			{ScanID: 2, FullName: "proj.ds.orders", HasResolvedSpan: false},
		},
	}
	sqlir.ResolveFallbackTableSpans(frCTEAndJoin, []sqlir.FallbackTableSpan{
		{Name: "orders", Start: 10, End: 16},
		{Name: "ds.orders", Start: 40, End: 49},
		{Name: "proj.ds.orders", Start: 60, End: 74},
	})
	assert.Equal(t, uint32(40), frCTEAndJoin.TableScans[0].Start)
	assert.Equal(t, uint32(49), frCTEAndJoin.TableScans[0].End)
	assert.Equal(t, uint32(60), frCTEAndJoin.TableScans[1].Start)
	assert.Equal(t, uint32(74), frCTEAndJoin.TableScans[1].End)

	// 2. Mixed-qual self-join interleaved with cross-dataset table.
	frInterleaved := &sqlir.FlatResolved{
		TableScans: []sqlir.TableScanInfo{
			{ScanID: 1, FullName: "proj.ds.orders", HasResolvedSpan: false},
			{ScanID: 2, FullName: "proj.other_ds.orders", HasResolvedSpan: false},
			{ScanID: 3, FullName: "proj.ds.orders", HasResolvedSpan: false},
		},
	}
	sqlir.ResolveFallbackTableSpans(frInterleaved, []sqlir.FallbackTableSpan{
		{Name: "orders", Start: 5, End: 11},
		{Name: "other_ds.orders", Start: 20, End: 35},
		{Name: "proj.ds.orders", Start: 45, End: 59},
	})
	assert.Equal(t, uint32(5), frInterleaved.TableScans[0].Start)
	assert.Equal(t, uint32(11), frInterleaved.TableScans[0].End)
	assert.Equal(t, uint32(20), frInterleaved.TableScans[1].Start)
	assert.Equal(t, uint32(35), frInterleaved.TableScans[1].End)
	assert.Equal(t, uint32(45), frInterleaved.TableScans[2].Start)
	assert.Equal(t, uint32(59), frInterleaved.TableScans[2].End)

	// 3. Unrelated non-matching candidate must not steal another table's span.
	frNoMatch := &sqlir.FlatResolved{
		TableScans: []sqlir.TableScanInfo{
			{ScanID: 1, FullName: "proj.ds.accounts", HasResolvedSpan: false, Start: 0, End: 100},
		},
	}
	sqlir.ResolveFallbackTableSpans(frNoMatch, []sqlir.FallbackTableSpan{
		{Name: "orgs", Start: 10, End: 14},
	})
	assert.Equal(t, uint32(0), frNoMatch.TableScans[0].Start)
	assert.Equal(t, uint32(100), frNoMatch.TableScans[0].End)

	// 4. Unnamed/anonymous scan with no name candidates still falls back to unused span.
	frAnon := &sqlir.FlatResolved{
		TableScans: []sqlir.TableScanInfo{
			{ScanID: 1, FullName: "", HasResolvedSpan: false, Start: 0, End: 100},
		},
	}
	sqlir.ResolveFallbackTableSpans(frAnon, []sqlir.FallbackTableSpan{
		{Name: "orgs", Start: 10, End: 14},
	})
	assert.Equal(t, uint32(10), frAnon.TableScans[0].Start)
	assert.Equal(t, uint32(14), frAnon.TableScans[0].End)

	// 5. IsDMLTarget role affinity binds target scan to target span even when source scan appears first in SQL.
	frDML := &sqlir.FlatResolved{
		Exprs: []sqlir.FlatResolvedExpr{
			{Role: uint8(sqlir.ResolvedRoleTargetScan)},
			{Role: uint8(sqlir.ResolvedRoleInputScan)},
		},
		TableScans: []sqlir.TableScanInfo{
			{ScanID: 1, NodeIdx: 0, FullName: "proj.ds.orders", HasResolvedSpan: false},
			{ScanID: 2, NodeIdx: 1, FullName: "proj.ds.orders", HasResolvedSpan: false},
		},
	}
	sqlir.ResolveFallbackTableSpans(frDML, []sqlir.FallbackTableSpan{
		{Name: "orders", Start: 5, End: 11, IsDMLTarget: false},
		{Name: "orders", Start: 40, End: 46, IsDMLTarget: true},
	})
	assert.Equal(t, uint32(40), frDML.TableScans[0].Start)
	assert.Equal(t, uint32(46), frDML.TableScans[0].End)
	assert.Equal(t, uint32(5), frDML.TableScans[1].Start)
	assert.Equal(t, uint32(11), frDML.TableScans[1].End)
}

func TestFlatResolvedParseLocationContractAndComplexParity(t *testing.T) {
	t.Parallel()

	h := newResolvedTestHarness(t)
	h.store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "other_ds", Table: "orders"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
		},
	})

	extract := func(sql string, withFlatAST bool, ao *googlesql.AnalyzerOptions, tf *googlesql.TypeFactory) *sqlir.FlatResolved {
		t.Helper()
		var (
			tokens []syntax.Token
			mask   syntax.TokenTriggerMask
		)
		if withFlatAST {
			tokens, mask = syntax.ScanWithFlags(sql)
		}
		type bundle struct {
			flatAST *sqlir.FlatAST
			out     *googlesql.AnalyzerOutput
			cat     *catalog.Catalog
		}
		res, aErr := wasm.WithLockErr(func() (bundle, error) {
			pOut, pErr := googlesql.ParseStatement(sql, h.po)
			if pErr != nil {
				return bundle{}, pErr
			}
			astStmt, sErr := pOut.Statement()
			if sErr != nil {
				return bundle{}, sErr
			}
			var flatAST *sqlir.FlatAST
			if withFlatAST {
				var fErr error
				flatAST, fErr = sqlir.ExtractFlatASTLocked(sql, astStmt, tokens, mask)
				if fErr != nil {
					return bundle{}, fErr
				}
			}
			cat, cErr := catalog.NewCatalogForAnalysis(h.store, nil, nil)
			if cErr != nil {
				return bundle{}, cErr
			}
			out, outErr := googlesql.AnalyzeStatementFromParserAST(astStmt, ao, sql, cat.GoogleSQLCatalog(), tf)
			if outErr != nil {
				return bundle{}, outErr
			}

			return bundle{flatAST: flatAST, out: out, cat: cat}, nil
		})
		require.NoError(t, aErr, sql)

		fr, fErr := sqlir.ExtractFlatResolvedOutput(sql, res.flatAST, res.out, res.cat)
		require.NoError(t, fErr, sql)

		return fr
	}

	assertScanParity := func(t *testing.T, name string, a, b *sqlir.FlatResolved) {
		t.Helper()
		assertTableScanSlicesEqual(t, name, a.TableScans, b.TableScans)
	}

	// Verify exact spans and sargability for CTE collision, cross-dataset, and mixed-qualification self-joins.
	frCTE := extract("WITH orders AS (SELECT 1 AS order_id) SELECT order_id FROM orders UNION ALL SELECT order_id FROM proj.ds.orders", true, h.ao, h.tf)
	require.Len(t, frCTE.TableScans, 1)
	assert.True(t, frCTE.TableScans[0].HasResolvedSpan)
	assert.Equal(t, "proj.ds.orders", "WITH orders AS (SELECT 1 AS order_id) SELECT order_id FROM orders UNION ALL SELECT order_id FROM proj.ds.orders"[frCTE.TableScans[0].Start:frCTE.TableScans[0].End])

	sqlCross := "SELECT (SELECT order_id FROM other_ds.orders LIMIT 1), a.order_id FROM orders AS a"
	frCross := extract(sqlCross, true, h.ao, h.tf)
	require.Len(t, frCross.TableScans, 2)
	assert.Equal(t, "orders", sqlCross[frCross.TableScans[0].Start:frCross.TableScans[0].End])
	assert.Equal(t, "other_ds.orders", sqlCross[frCross.TableScans[1].Start:frCross.TableScans[1].End])

	sqlSelf1 := "SELECT a.order_id, b.order_id FROM orders AS a JOIN proj.ds.orders AS b ON a.order_id = b.order_id WHERE b.order_ts >= TIMESTAMP '2026-01-01 00:00:00 UTC'"
	frSelf1 := extract(sqlSelf1, true, h.ao, h.tf)
	require.Len(t, frSelf1.TableScans, 2)
	assert.False(t, frSelf1.TableScans[0].PartitionSargable)
	assert.True(t, frSelf1.TableScans[1].PartitionSargable)
	assert.Equal(t, "orders", sqlSelf1[frSelf1.TableScans[0].Start:frSelf1.TableScans[0].End])
	assert.Equal(t, "proj.ds.orders", sqlSelf1[frSelf1.TableScans[1].Start:frSelf1.TableScans[1].End])

	sqlSelf2 := "SELECT a.order_id, b.order_id FROM proj.ds.orders AS a JOIN orders AS b ON a.order_id = b.order_id WHERE b.order_ts >= TIMESTAMP '2026-01-01 00:00:00 UTC'"
	frSelf2 := extract(sqlSelf2, true, h.ao, h.tf)
	require.Len(t, frSelf2.TableScans, 2)
	assert.False(t, frSelf2.TableScans[0].PartitionSargable)
	assert.True(t, frSelf2.TableScans[1].PartitionSargable)
	assert.Equal(t, "proj.ds.orders", sqlSelf2[frSelf2.TableScans[0].Start:frSelf2.TableScans[0].End])
	assert.Equal(t, "orders", sqlSelf2[frSelf2.TableScans[1].Start:frSelf2.TableScans[1].End])

	// Complex Iteration 7-13 queries: flatAST != nil vs flatAST == nil must produce identical TableScans.
	cases := []struct {
		name string
		sql  string
	}{
		{
			name: "plain pipe FROM orders INSERT INTO orders",
			sql:  "FROM orders |> WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z' |> SELECT order_id, order_ts |> INSERT INTO orders (order_id, order_ts)",
		},
		{
			name: "same-name CTE accounts FROM proj.ds.accounts pipe INSERT INTO accounts",
			sql:  "WITH accounts AS (SELECT tenant_id FROM proj.ds.accounts) FROM accounts |> SELECT tenant_id |> INSERT INTO accounts (tenant_id)",
		},
		{
			name: "FORK same-table INSERT and second INSERT",
			sql:  "FROM orders |> SELECT order_id, order_ts |> FORK (|> INSERT INTO orders (order_id, order_ts)), (|> SELECT 'x' AS msg, order_ts AS ts_col |> INSERT INTO raw_logs (msg, ts_col))",
		},
		{
			name: "TEE same-table INSERT",
			sql:  "FROM orders |> WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z' |> SELECT order_id, order_ts |> TEE (|> INSERT INTO orders (order_id, order_ts)) |> SELECT order_id",
		},
		{
			name: "IF same-table INSERT",
			sql:  "FROM orders |> WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z' |> SELECT order_id, order_ts |> IF TRUE THEN (|> INSERT INTO orders (order_id, order_ts)) ELSE (|> SELECT order_id)",
		},
		{
			name: "DELETE self-subquery on orders",
			sql:  "DELETE FROM orders WHERE order_id IN (SELECT order_id FROM orders)",
		},
		{
			name: "UPDATE self-subquery on orders",
			sql:  "UPDATE orders SET status = 'X' WHERE order_id IN (SELECT order_id FROM orders)",
		},
		{
			name: "MERGE self-join on orders",
			sql:  "MERGE INTO orders t USING orders s ON t.order_id = s.order_id WHEN MATCHED THEN DELETE",
		},
		{
			name: "FORK diff target accounts preserves orders scans",
			sql:  "FROM orgs |> SELECT tenant_id |> FORK (|> JOIN (SELECT order_id, order_ts FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') o1 ON o1.order_id = 1 |> SELECT tenant_id |> INSERT INTO accounts (tenant_id)), (|> JOIN orders o2 ON o2.order_id = 2 |> SELECT o2.order_id)",
		},
		{
			name: "FORK same target orders preserves source orders scans",
			sql:  "FROM orgs |> SELECT tenant_id |> FORK (|> JOIN (SELECT order_id, order_ts FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') o1 ON o1.order_id = 1 |> SELECT order_id, order_ts |> INSERT INTO orders (order_id, order_ts)), (|> JOIN orders o2 ON o2.order_id = 2 |> SELECT o2.order_id)",
		},
		{
			name: "TEE diff target accounts preserves orders scans",
			sql:  "FROM orgs |> SELECT tenant_id |> TEE (|> JOIN (SELECT order_id, order_ts FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') o1 ON o1.order_id = 1 |> SELECT tenant_id |> INSERT INTO accounts (tenant_id)) |> JOIN orders o2 ON o2.order_id = 2 |> SELECT o2.order_id",
		},
		{
			name: "SELECT scalar subquery over FROM table subquery with SELECT subquery",
			sql:  "SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS max_id, t.order_id FROM (SELECT (SELECT MIN(order_id) FROM orders) AS min_id, order_id FROM orders) AS t",
		},
		{
			name: "FROM subquery JOIN subquery with outer SELECT subquery",
			sql:  "SELECT (SELECT 1 FROM orders) AS a, x.order_id FROM (SELECT order_id FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') x JOIN (SELECT order_id FROM orders) y ON x.order_id = y.order_id",
		},
		{
			name: "pipe PIVOT over FROM table subquery",
			sql:  "FROM (SELECT status, order_id FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') |> PIVOT(COUNT(order_id) FOR status IN ('A', 'B'))",
		},
		{
			name: "nested SELECT scalar subqueries three levels deep same table orders",
			sql:  "SELECT (SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orders) FROM orders",
		},
		{
			name: "classic SELECT scalar subquery over FROM pipe SELECT scalar subquery",
			sql:  "SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS max_id, order_id FROM (FROM orders |> SELECT (SELECT MIN(order_id) FROM orders) AS min_id, order_id)",
		},
		{
			name: "classic SELECT MAX piped into LIMIT then AGGREGATE",
			sql:  "(SELECT MAX((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS m FROM orders) |> LIMIT 1 |> AGGREGATE MAX((SELECT MIN(order_id) FROM orders)) AS m2",
		},
		{
			name: "classic SELECT OVER piped into EXTEND then WINDOW",
			sql:  "(SELECT SUM(order_id) OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s FROM orders) |> EXTEND (SELECT 1 FROM orders) AS x |> WINDOW SUM(s) OVER (ORDER BY (SELECT MIN(order_id) FROM orders)) AS s2",
		},
		{
			name: "QUALIFY scalar subquery followed by named WINDOW w scalar subquery",
			sql:  "SELECT SUM(order_id) OVER w AS s FROM orders QUALIFY ROW_NUMBER() OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) = 1 WINDOW w AS (ORDER BY (SELECT MIN(order_id) FROM orders))",
		},
		{
			name: "two named windows referenced out of definition order",
			sql:  "SELECT SUM(order_id) OVER w2 AS a, COUNT(*) OVER w1 AS b FROM orders WINDOW w1 AS (ORDER BY (SELECT MIN(order_id) FROM orders)), w2 AS (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z'))",
		},
		{
			name: "ARRAY_AGG subquery arg and subquery ORDER BY",
			sql:  "SELECT ARRAY_AGG((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') ORDER BY (SELECT MIN(order_id) FROM orders)) AS arr FROM orders",
		},
		{
			name: "SUM subquery arg OVER ORDER BY subquery and scalar subquery",
			sql:  "SELECT SUM((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) OVER (ORDER BY (SELECT MIN(order_id) FROM orders)) AS s, (SELECT MAX(order_id) FROM orders) AS m FROM orders",
		},
		{
			name: "depth-2 WINDOW w inside scalar subquery",
			sql:  "SELECT (SELECT SUM(order_id) OVER w FROM orders WINDOW w AS (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z'))) AS s FROM orgs",
		},
		{
			name: "outer SELECT over pipe EXTEND then SET",
			sql:  "SELECT (SELECT 1 FROM orders) AS outer_x, s FROM (FROM orders |> EXTEND 0 AS s |> SET s = (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z'))",
		},
		{
			name: "MERGE USING depth-2 and WHEN EXISTS depth-2 and UPDATE SET depth-2",
			sql:  "MERGE orders t USING (SELECT (SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orgs) AS oid FROM orgs) s ON t.order_id = s.oid WHEN MATCHED AND EXISTS (SELECT (SELECT 1 FROM orders) FROM orgs) THEN UPDATE SET status = (SELECT (SELECT 'X' FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orgs)",
		},
	}

	for _, tc := range cases {
		frWithAST := extract(tc.sql, true, h.ao, h.tf)
		frNoAST := extract(tc.sql, false, h.ao, h.tf)
		assertScanParity(t, tc.name, frWithAST, frNoAST)
	}

	// Verify UPDATE ... SET ... FROM ... WHERE ... when FEATURE_DML_UPDATE_WITH_JOIN is enabled.
	updateJoinLang := catalog.DefaultLSPLanguageOptions()
	var featErr error
	wasm.WithLock(func() {
		featErr = updateJoinLang.EnableLanguageFeature(googlesql.LanguageFeatureFeatureDmlUpdateWithJoin)
	})
	require.NoError(t, featErr)

	aoJoin, tfJoin, err := wasm.NewAnalyzerOptions(updateJoinLang)
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		sql  string
	}{
		{
			name: "UPDATE SET FROM subquery and WHERE EXISTS scalar subquery",
			sql:  "UPDATE orders SET status = src.status FROM (SELECT order_id, status FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') src WHERE orders.order_id = src.order_id AND EXISTS (SELECT 1 FROM orders)",
		},
		{
			name: "UPDATE SET scalar subquery FROM orgs and WHERE EXISTS scalar subquery",
			sql:  "UPDATE orders SET status = (SELECT MAX(status) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orgs WHERE EXISTS (SELECT 1 FROM orders)",
		},
	} {
		frWithAST := extract(tc.sql, true, aoJoin, tfJoin)
		frNoAST := extract(tc.sql, false, aoJoin, tfJoin)
		assertScanParity(t, tc.name, frWithAST, frNoAST)
	}

	// Verify REWRITE_PIPE_IF=true (with default REWRITE_GENERALIZED_QUERY_STMT) vs false multiset parity
	// on TEE/IF pipe INSERT queries under SetRecordParseLocations(true), and exact slice parity when
	// flatAST is enabled vs disabled under the same rewrite configuration.
	aoNoRew, tfNoRew, err := wasm.NewAnalyzerOptions()
	require.NoError(t, err)
	wasm.WithLock(func() {
		featErr = aoNoRew.EnableRewrite(googlesql.ResolvedASTRewriteRewritePipeIf, false)
		if featErr == nil {
			featErr = aoNoRew.EnableRewrite(googlesql.ResolvedASTRewriteRewriteGeneralizedQueryStmt, false)
		}
	})
	require.NoError(t, featErr)

	for _, tc := range []struct {
		name string
		sql  string
	}{
		{
			name: "REWRITE_PIPE_IF parity TEE pipe INSERT with orders subquery followed by outer pipe INSERT",
			sql:  "FROM orgs |> SELECT tenant_id |> TEE (|> JOIN (SELECT order_id FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') o ON TRUE |> SELECT tenant_id |> INSERT INTO accounts (tenant_id)) |> INSERT INTO accounts (tenant_id)",
		},
		{
			name: "REWRITE_PIPE_IF parity TEE pipe IF CAST(0x0e AS BOOL) INSERT followed by outer pipe INSERT",
			sql:  "FROM orgs |> SELECT tenant_id |> TEE (|> IF CAST(0x0e AS BOOL) THEN (|> JOIN (SELECT order_id FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') o ON TRUE |> SELECT tenant_id |> INSERT INTO accounts (tenant_id)) ELSE (|> SELECT tenant_id)) |> INSERT INTO accounts (tenant_id)",
		},
	} {
		frRew := extract(tc.sql, true, h.ao, h.tf)
		frRewNoAST := extract(tc.sql, false, h.ao, h.tf)
		assertScanParity(t, tc.name+" (rewrites flatAST parity)", frRew, frRewNoAST)

		frNoRew := extract(tc.sql, false, aoNoRew, tfNoRew)
		frNoRewWithAST := extract(tc.sql, true, aoNoRew, tfNoRew)
		assertScanParity(t, tc.name+" (no-rewrites flatAST parity)", frNoRewWithAST, frNoRew)

		assertTableScanMultisetEqual(t, tc.name, frRew.TableScans, frNoRew.TableScans)
	}
}

func sortTableScansCopy(scans []sqlir.TableScanInfo) []sqlir.TableScanInfo {
	out := slices.Clone(scans)
	slices.SortFunc(out, func(a, b sqlir.TableScanInfo) int {
		return cmp.Or(
			cmp.Compare(a.Start, b.Start),
			cmp.Compare(a.End, b.End),
			cmp.Compare(a.FullName, b.FullName),
		)
	})
	return out
}

func assertTableScanSlicesEqual(t *testing.T, name string, a, b []sqlir.TableScanInfo) {
	t.Helper()
	require.Len(t, b, len(a), name)
	for i := range a {
		assert.True(t, a[i].HasResolvedSpan, "%s scan=%d", name, i)
		assert.True(t, b[i].HasResolvedSpan, "%s scan=%d", name, i)
		assert.Equal(t, a[i].FullName, b[i].FullName, "%s scan=%d", name, i)
		assert.Equal(t, a[i].Start, b[i].Start, "%s scan=%d", name, i)
		assert.Equal(t, a[i].End, b[i].End, "%s scan=%d", name, i)
		assert.Equal(t, a[i].PartitionSargable, b[i].PartitionSargable, "%s scan=%d", name, i)
		assert.Equal(t, a[i].PartitionReferenced, b[i].PartitionReferenced, "%s scan=%d", name, i)
		assert.Equal(t, a[i].ClusterSargableMask, b[i].ClusterSargableMask, "%s scan=%d", name, i)
		assert.Equal(t, a[i].ClusterRefMask, b[i].ClusterRefMask, "%s scan=%d", name, i)
	}
}

func assertTableScanMultisetEqual(t *testing.T, name string, a, b []sqlir.TableScanInfo) {
	t.Helper()
	assertTableScanSlicesEqual(t, name, sortTableScansCopy(a), sortTableScansCopy(b))
}
