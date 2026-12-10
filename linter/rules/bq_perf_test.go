package rules_test

import (
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter/rules"
)

func setupPerfTestStore(t *testing.T) *catalog.Store {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// 1. Required-partition table.
	reqMeta := &catalog.TableMeta{
		Ref:                    catalog.TableRef{Project: "proj", Dataset: "ds", Table: "req_orders"},
		Type:                   catalog.TableTypeTable,
		RequirePartitionFilter: true,
		TimePartitioning: &catalog.TimePartitioning{
			Type:                   "DAY",
			Field:                  "order_ts",
			RequirePartitionFilter: true,
		},
		Schema: []catalog.ColumnMeta{
			{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "order_ts", Type: "TIMESTAMP", Mode: catalog.ModeRequired},
			{Name: "ship_ts", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
			{Name: "status", Type: "STRING", Mode: catalog.ModeNullable},
		},
	}
	reqMeta.Normalize(reqMeta.Ref)
	store.PutTable(reqMeta)

	// 2. Optional-partition table.
	optMeta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "opt_orders"},
		Type: catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{
			Type:  "DAY",
			Field: "order_ts",
		},
		Schema: []catalog.ColumnMeta{
			{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "order_ts", Type: "TIMESTAMP", Mode: catalog.ModeRequired},
			{Name: "ship_ts", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
			{Name: "status", Type: "STRING", Mode: catalog.ModeNullable},
		},
	}
	optMeta.Normalize(optMeta.Ref)
	store.PutTable(optMeta)

	// 3. Ingestion-time partitioned table.
	ingMeta := &catalog.TableMeta{
		Ref:              catalog.TableRef{Project: "proj", Dataset: "ds", Table: "raw_logs"},
		Type:             catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{Type: "DAY"},
		Schema: []catalog.ColumnMeta{
			{Name: "msg", Type: "STRING", Mode: catalog.ModeNullable},
		},
	}
	ingMeta.Normalize(ingMeta.Ref)
	store.PutTable(ingMeta)

	// 4. Clustered table (multi-column).
	accMeta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "accounts"},
		Type: catalog.TableTypeTable,
		Clustering: &catalog.ClusteringInfo{
			Fields: []string{"tenant_id", "region"},
		},
		Schema: []catalog.ColumnMeta{
			{Name: "tenant_id", Type: "STRING", Mode: catalog.ModeRequired},
			{Name: "region", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "plan", Type: "STRING", Mode: catalog.ModeNullable},
		},
	}
	accMeta.Normalize(accMeta.Ref)
	store.PutTable(accMeta)

	// 5. Dual partitioned + nested-struct clustered table.
	telMeta := &catalog.TableMeta{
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
				},
			},
		},
	}
	telMeta.Normalize(telMeta.Ref)
	store.PutTable(telMeta)

	// 6. Dimension table for joins.
	orgMeta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "orgs"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "org_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "tenant_id", Type: "STRING", Mode: catalog.ModeRequired},
			{Name: "created_ts", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	}
	orgMeta.Normalize(orgMeta.Ref)
	store.PutTable(orgMeta)

	return store
}

func extractFlatResolvedForSQL(t *testing.T, store *catalog.Store, stmtSQL string) *sqlir.FlatResolved {
	t.Helper()

	require.NoError(t, wasm.Init())
	po, err := wasm.NewParserOptions()
	require.NoError(t, err)
	ao, tf, err := wasm.NewAnalyzerOptions()
	require.NoError(t, err)

	tokens, mask := syntax.ScanWithFlags(stmtSQL)

	fr, err := wasm.WithLockErr(func() (*sqlir.FlatResolved, error) {
		cat, catErr := catalog.NewCatalogForAnalysis(store, nil, nil)
		if catErr != nil {
			return nil, catErr
		}

		resLoc, rErr := googlesql.NewParseResumeLocationFromString(stmtSQL)
		if rErr != nil {
			return nil, rErr
		}

		pOut, pErr := googlesql.ParseNextScriptStatement(resLoc, po)
		if pErr != nil {
			return nil, pErr
		}

		astStmt, sErr := pOut.Statement()
		if sErr != nil {
			return nil, sErr
		}

		flatAST, fErr := sqlir.ExtractFlatASTLocked(stmtSQL, astStmt, tokens, mask)
		if fErr != nil {
			return nil, fErr
		}

		aOut, aErr := googlesql.AnalyzeStatementFromParserAST(astStmt, ao, stmtSQL, cat.GoogleSQLCatalog(), tf)
		if aErr != nil {
			return nil, aErr
		}

		return sqlir.ExtractFlatResolvedOutputLocked(stmtSQL, flatAST, aOut, cat)
	})
	wasm.MaybeNudgeGC()
	require.NoError(t, err, "SQL: %s", stmtSQL)

	return fr
}

func TestBQP001RequirePartitionFilter(t *testing.T) {
	t.Parallel()

	store := setupPerfTestStore(t)

	t.Run("missing filter emits BQP001", func(t *testing.T) {
		t.Parallel()
		fr := extractFlatResolvedForSQL(t, store, "SELECT order_id FROM req_orders WHERE status = 'PAID'")
		findings := rules.EvalBQPerf(fr, true, true, true)
		require.Len(t, findings, 1)
		assert.Equal(t, "BQP001", findings[0].Code)
		assert.Equal(t, "table proj.ds.req_orders requires a filter on partition column order_ts", findings[0].Message)
		assert.Equal(t, "req_orders", fr.SQL[findings[0].Span.Start:findings[0].Span.End])
	})

	t.Run("non-prunable filter emits prunable BQP001 message", func(t *testing.T) {
		t.Parallel()
		fr := extractFlatResolvedForSQL(t, store, "SELECT order_id FROM req_orders WHERE UNIX_SECONDS(order_ts) >= 1700000000")
		findings := rules.EvalBQPerf(fr, true, true, true)
		require.Len(t, findings, 1)
		assert.Equal(t, "BQP001", findings[0].Code)
		assert.Equal(t,
			"table proj.ds.req_orders requires a prunable filter on partition column order_ts; avoid non-prunable expressions, same-table column comparisons, or unpruned OR branches",
			findings[0].Message,
		)
	})

	t.Run("sargable filter emits zero findings", func(t *testing.T) {
		t.Parallel()
		fr := extractFlatResolvedForSQL(t, store, "SELECT order_id FROM req_orders WHERE DATE(order_ts) = DATE '2026-03-01'")
		assert.Empty(t, rules.EvalBQPerf(fr, true, true, true))
	})
}

func TestBQP002MissingPartitionFilter(t *testing.T) {
	t.Parallel()

	store := setupPerfTestStore(t)

	t.Run("missing filter emits BQP002", func(t *testing.T) {
		t.Parallel()
		fr := extractFlatResolvedForSQL(t, store, "SELECT order_id FROM opt_orders WHERE status = 'PAID'")
		findings := rules.EvalBQPerf(fr, true, true, true)
		require.Len(t, findings, 1)
		assert.Equal(t, "BQP002", findings[0].Code)
		assert.Equal(t, "table proj.ds.opt_orders is partitioned by order_ts; filter or join on order_ts to prune partitions", findings[0].Message)
	})

	t.Run("non-prunable filter emits cannot-prune BQP002 message", func(t *testing.T) {
		t.Parallel()
		fr := extractFlatResolvedForSQL(t, store, "SELECT order_id FROM opt_orders WHERE order_ts >= ship_ts")
		findings := rules.EvalBQPerf(fr, true, true, true)
		require.Len(t, findings, 1)
		assert.Equal(t, "BQP002", findings[0].Code)
		assert.Equal(t,
			"filter on partition column order_ts of table proj.ds.opt_orders cannot prune partitions; avoid non-prunable expressions, same-table column comparisons, or unpruned OR branches",
			findings[0].Message,
		)
	})

	t.Run("ingestion-time table missing vs satisfied", func(t *testing.T) {
		t.Parallel()
		frMiss := extractFlatResolvedForSQL(t, store, "SELECT msg FROM raw_logs")
		findings := rules.EvalBQPerf(frMiss, true, true, true)
		require.Len(t, findings, 1)
		assert.Equal(t, "BQP002", findings[0].Code)
		assert.Contains(t, findings[0].Message, "_PARTITIONTIME/_PARTITIONDATE")

		frOK := extractFlatResolvedForSQL(t, store, "SELECT msg FROM raw_logs WHERE _PARTITIONDATE = DATE '2026-03-01'")
		assert.Empty(t, rules.EvalBQPerf(frOK, true, true, true))
	})
}

func TestBQP003ClusteringAndDualEmission(t *testing.T) {
	t.Parallel()

	store := setupPerfTestStore(t)

	t.Run("missing cluster filter", func(t *testing.T) {
		t.Parallel()
		fr := extractFlatResolvedForSQL(t, store, "SELECT plan FROM accounts WHERE plan = 'PRO'")
		findings := rules.EvalBQPerf(fr, true, true, true)
		require.Len(t, findings, 1)
		assert.Equal(t, "BQP003", findings[0].Code)
		assert.Equal(t,
			"table proj.ds.accounts is clustered by (tenant_id, region); filter or join on tenant_id to prune storage blocks",
			findings[0].Message,
		)
	})

	t.Run("secondary cluster column without lead", func(t *testing.T) {
		t.Parallel()
		fr := extractFlatResolvedForSQL(t, store, "SELECT plan FROM accounts WHERE region = 'US'")
		findings := rules.EvalBQPerf(fr, true, true, true)
		require.Len(t, findings, 1)
		assert.Equal(t, "BQP003", findings[0].Code)
		assert.Equal(t,
			"table proj.ds.accounts is clustered by (tenant_id, region); filtering or joining on region without leading cluster column tenant_id reduces block pruning",
			findings[0].Message,
		)
	})

	t.Run("non-prunable wrapper on leading cluster column", func(t *testing.T) {
		t.Parallel()
		fr := extractFlatResolvedForSQL(t, store, "SELECT plan FROM accounts WHERE LOWER(tenant_id) = 'acme'")
		findings := rules.EvalBQPerf(fr, true, true, true)
		require.Len(t, findings, 1)
		assert.Equal(t, "BQP003", findings[0].Code)
		assert.Equal(t,
			"filter on leading cluster column tenant_id of table proj.ds.accounts cannot prune storage blocks; avoid wrapping tenant_id in functions, casts, or unpruned OR branches",
			findings[0].Message,
		)
	})

	t.Run("dual partition and clustering emission and CTE/JOIN satisfaction", func(t *testing.T) {
		t.Parallel()
		frMiss := extractFlatResolvedForSQL(t, store, "SELECT kind FROM telemetry")
		findings := rules.EvalBQPerf(frMiss, true, true, true)
		require.Len(t, findings, 2)
		assert.Equal(t, []string{"BQP002", "BQP003"}, []string{findings[0].Code, findings[1].Code})

		frSatisfied := extractFlatResolvedForSQL(
			t,
			store,
			"WITH c AS (SELECT event_dt, ctx.org_id AS oid, kind FROM telemetry) SELECT kind FROM c WHERE event_dt = DATE '2026-03-01' AND oid = 7",
		)
		assert.Empty(t, rules.EvalBQPerf(frSatisfied, true, true, true))

		frJoin := extractFlatResolvedForSQL(
			t,
			store,
			"SELECT t.kind FROM orgs g JOIN telemetry t ON g.org_id = t.ctx.org_id WHERE t.event_dt = DATE '2026-03-01'",
		)
		assert.Empty(t, rules.EvalBQPerf(frJoin, true, true, true))
	})

	t.Run("StmtContext shares single ScanTargets pass across BQP001-BQP003", func(t *testing.T) {
		t.Parallel()
		fr := extractFlatResolvedForSQL(t, store, "SELECT kind FROM telemetry")
		var emitted []rules.Finding
		ctx := &rules.StmtContext{
			StmtSQL:  fr.SQL,
			Resolved: []*sqlir.FlatResolved{fr},
			ReportFn: func(f rules.Finding) {
				emitted = append(emitted, f)
			},
		}

		for _, b := range rules.BuiltinRules() {
			if b.CheckStmt == nil {
				continue
			}

			if b.Code != "BQP001" && b.Code != "BQP002" && b.Code != "BQP003" {
				continue
			}

			ctx.CurrentCode = b.Code
			b.CheckStmt(ctx)
		}

		require.Len(t, emitted, 2)
		assert.Equal(t, "BQP002", emitted[0].Code)
		assert.Equal(t, "BQP003", emitted[1].Code)
	})
}

func TestBQPTruncateTableIteration8(t *testing.T) {
	t.Parallel()

	store := setupPerfTestStore(t)

	checkWithStmtCtx := func(fr *sqlir.FlatResolved) []rules.Finding {
		var emitted []rules.Finding
		ctx := &rules.StmtContext{
			StmtSQL:  fr.SQL,
			Resolved: []*sqlir.FlatResolved{fr},
			ReportFn: func(f rules.Finding) {
				emitted = append(emitted, f)
			},
		}

		for _, b := range rules.BuiltinRules() {
			if b.CheckStmt == nil {
				continue
			}

			if b.Code != "BQP001" && b.Code != "BQP002" && b.Code != "BQP003" {
				continue
			}

			ctx.CurrentCode = b.Code
			b.CheckStmt(ctx)
		}

		return emitted
	}

	t.Run("unconditional TRUNCATE TABLE suppresses BQP001, BQP002, and BQP003", func(t *testing.T) {
		t.Parallel()

		frOpt := extractFlatResolvedForSQL(t, store, "TRUNCATE TABLE opt_orders;")
		assert.Empty(t, rules.EvalBQPerf(frOpt, true, true, true))
		assert.Empty(t, checkWithStmtCtx(frOpt))

		frTel := extractFlatResolvedForSQL(t, store, "TRUNCATE TABLE telemetry;")
		assert.Empty(t, rules.EvalBQPerf(frTel, true, true, true))
		assert.Empty(t, checkWithStmtCtx(frTel))

		frReq := extractFlatResolvedForSQL(t, store, "TRUNCATE TABLE req_orders;")
		assert.Empty(t, rules.EvalBQPerf(frReq, true, true, true))
		assert.Empty(t, checkWithStmtCtx(frReq))
	})

	t.Run("conditional TRUNCATE TABLE WHERE still evaluates BQP001, BQP002, and BQP003", func(t *testing.T) {
		t.Parallel()

		frReqBad := extractFlatResolvedForSQL(t, store, "TRUNCATE TABLE req_orders WHERE status = 'A';")
		evalReqBad := rules.EvalBQPerf(frReqBad, true, true, true)
		require.Len(t, evalReqBad, 1)
		assert.Equal(t, "BQP001", evalReqBad[0].Code)

		frNonPart := extractFlatResolvedForSQL(t, store, "TRUNCATE TABLE opt_orders WHERE status = 'A';")
		evalNonPart := rules.EvalBQPerf(frNonPart, true, true, true)
		require.Len(t, evalNonPart, 1)
		assert.Equal(t, "BQP002", evalNonPart[0].Code)
		require.Len(t, checkWithStmtCtx(frNonPart), 1)

		frSarg := extractFlatResolvedForSQL(t, store, "TRUNCATE TABLE opt_orders WHERE order_ts < TIMESTAMP '2025-01-01';")
		assert.Empty(t, rules.EvalBQPerf(frSarg, true, true, true))
		assert.Empty(t, checkWithStmtCtx(frSarg))

		frTelBad := extractFlatResolvedForSQL(t, store, "TRUNCATE TABLE telemetry WHERE kind = 'A';")
		evalTelBad := rules.EvalBQPerf(frTelBad, true, true, true)
		require.Len(t, evalTelBad, 2)
		assert.Equal(t, []string{"BQP002", "BQP003"}, []string{evalTelBad[0].Code, evalTelBad[1].Code})

		frTelGood := extractFlatResolvedForSQL(t, store, "TRUNCATE TABLE telemetry WHERE event_dt = DATE '2026-03-01' AND ctx.org_id = 7;")
		assert.Empty(t, rules.EvalBQPerf(frTelGood, true, true, true))
	})
}

func TestBQPUnnestJoinAndPureUnnestBQP006(t *testing.T) {
	t.Parallel()

	store := setupPerfTestStore(t)

	t.Run("BQP001-BQP002 explain JOIN UNNEST ON non-pruning while WHERE/IN UNNEST prune", func(t *testing.T) {
		t.Parallel()

		for _, okSQL := range []string{
			"SELECT o.order_id FROM req_orders AS o WHERE o.order_ts IN UNNEST([TIMESTAMP '2026-01-01 00:00:00']);",
			"SELECT o.order_id, d FROM req_orders AS o LEFT JOIN UNNEST([1, 2]) AS d WHERE o.order_ts = TIMESTAMP '2026-01-01 00:00:00';",
		} {
			fr := extractFlatResolvedForSQL(t, store, okSQL)
			assert.Empty(t, rules.EvalBQPerf(fr, true, true, true), "unexpected BQP001-003 for %s", okSQL)
		}

		for _, reqSQL := range []string{
			"SELECT o.order_id, d FROM req_orders AS o JOIN UNNEST([TIMESTAMP '2026-01-01 00:00:00']) AS d ON o.order_ts = d;",
			"SELECT o.order_id FROM req_orders AS o JOIN UNNEST([STRUCT(TIMESTAMP '2026-01-01 00:00:00' AS order_ts)]) USING (order_ts);",
			"SELECT o.order_id, d FROM req_orders AS o LEFT JOIN UNNEST([TIMESTAMP '2026-01-01 00:00:00']) AS d ON o.order_ts = d;",
			"FROM req_orders AS o |> JOIN UNNEST([TIMESTAMP '2026-01-01 00:00:00']) AS d ON o.order_ts = d |> SELECT o.order_id;",
		} {
			fr := extractFlatResolvedForSQL(t, store, reqSQL)
			findings := rules.EvalBQPerf(fr, true, true, true)
			require.Len(t, findings, 1, "expected BQP001 for %s", reqSQL)
			assert.Equal(t, "BQP001", findings[0].Code)
			assert.Contains(t, findings[0].Message, "JOIN UNNEST(...) ON")
			assert.Contains(t, findings[0].Message, "WHERE or use IN UNNEST(...)")
		}

		frOpt := extractFlatResolvedForSQL(
			t,
			store,
			"SELECT o.order_id, d FROM opt_orders AS o JOIN UNNEST([TIMESTAMP '2026-01-01 00:00:00']) AS d ON o.order_ts = d;",
		)
		optFindings := rules.EvalBQPerf(frOpt, true, true, true)
		require.Len(t, optFindings, 1)
		assert.Equal(t, "BQP002", optFindings[0].Code)
		assert.Contains(t, optFindings[0].Message, "JOIN UNNEST(...) ON")
		assert.Contains(t, optFindings[0].Message, "move the filter to WHERE or use IN UNNEST(...)")
	})

	t.Run("BQP006 skips pure FROM UNNEST scopes in AST and resolved modes while preserving table controls", func(t *testing.T) {
		t.Parallel()

		for _, okSQL := range []string{
			"SELECT x.event_date FROM UNNEST([STRUCT(DATE '2026-01-01' AS event_date)]) AS x WHERE FORMAT_DATE('%Y', x.event_date) = '2026';",
			"FROM UNNEST([STRUCT(DATE '2026-01-01' AS event_date)]) AS x |> WHERE FORMAT_DATE('%Y', x.event_date) = '2026' |> SELECT x.event_date;",
			"SELECT a.event_date FROM UNNEST([STRUCT(DATE '2026-01-01' AS event_date)]) AS a JOIN UNNEST([DATE '2026-01-01']) AS b ON FORMAT_DATE('%Y', a.event_date) = FORMAT_DATE('%Y', b);",
			"WITH u AS (SELECT x.event_date FROM UNNEST([STRUCT(DATE '2026-01-01' AS event_date)]) AS x WHERE FORMAT_DATE('%Y', x.event_date) = '2026') SELECT u.event_date FROM u;",
		} {
			assert.Empty(t, runSingleRuleOnSQL(t, "BQP006", okSQL, nil, nil, nil), "unexpected AST BQP006 for %s", okSQL)
			assert.Empty(t, runSingleRuleOnSQL(t, "BQP006", okSQL, store, nil, nil), "unexpected resolved BQP006 for %s", okSQL)
		}

		// Control: table + UNNEST non-sargable predicate still fires BQP006 in AST mode and yields in resolved mode.
		tableWithUnnest := "SELECT o.order_id, d FROM opt_orders AS o CROSS JOIN UNNEST([1, 2]) AS d WHERE FORMAT_TIMESTAMP('%Y', o.order_ts) = '2026';"
		assert.Len(t, runSingleRuleOnSQL(t, "BQP006", tableWithUnnest, nil, nil, nil), 1)
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP006", tableWithUnnest, store, nil, nil))

		// Control: correlated UNNEST subquery inside a table query still flags outer table column in AST mode and yields in resolved mode.
		corrSub := "SELECT o.order_id FROM opt_orders AS o WHERE EXISTS (SELECT 1 FROM UNNEST([1]) AS d WHERE FORMAT_TIMESTAMP('%Y', o.order_ts) = '2026');"
		assert.Len(t, runSingleRuleOnSQL(t, "BQP006", corrSub, nil, nil, nil), 1)
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP006", corrSub, store, nil, nil))
	})
}

func TestBQPNonScanDDLDMLAndMergePruning(t *testing.T) {
	t.Parallel()

	store := setupPerfTestStore(t)

	// Add an unpartitioned staging table and a required+clustered table with vector column.
	srcMeta := &catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "unpart_src"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "customer_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "status", Type: "STRING", Mode: catalog.ModeNullable},
			{Name: "emb", Type: "FLOAT64", Mode: catalog.ModeRepeated},
			{Name: "order_ts", Type: "TIMESTAMP", Mode: catalog.ModeRequired},
			{Name: "ship_ts", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	}
	srcMeta.Normalize(srcMeta.Ref)
	store.PutTable(srcMeta)

	reqClust := &catalog.TableMeta{
		Ref:                    catalog.TableRef{Project: "proj", Dataset: "ds", Table: "req_clustered"},
		Type:                   catalog.TableTypeTable,
		RequirePartitionFilter: true,
		TimePartitioning: &catalog.TimePartitioning{
			Type:                   "DAY",
			Field:                  "order_ts",
			RequirePartitionFilter: true,
		},
		Clustering: &catalog.ClusteringInfo{
			Fields: []string{"customer_id", "status"},
		},
		Schema: srcMeta.Schema,
	}
	reqClust.Normalize(reqClust.Ref)
	store.PutTable(reqClust)

	t.Run("non-read DDL and deferred definitions suppress BQP001-BQP003", func(t *testing.T) {
		t.Parallel()

		for _, sql := range []string{
			"CREATE TABLE proj.ds.cloned CLONE proj.ds.req_clustered;",
			"CREATE TABLE IF NOT EXISTS proj.ds.cloned CLONE proj.ds.req_clustered FOR SYSTEM_TIME AS OF TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 1 HOUR);",
			"CREATE SNAPSHOT TABLE proj.ds.snap CLONE proj.ds.req_clustered;",
			"CREATE TABLE proj.ds.copied COPY proj.ds.req_clustered;",
			"CREATE SEARCH INDEX idx_s ON proj.ds.req_clustered (ALL COLUMNS);",
			"CREATE VECTOR INDEX idx_v ON proj.ds.req_clustered (emb) OPTIONS (index_type = 'IVF');",
			"ALTER SEARCH INDEX idx_s ON proj.ds.req_clustered REBUILD;",
			"ALTER VECTOR INDEX idx_v ON proj.ds.req_clustered REBUILD;",
			"CREATE ROW ACCESS POLICY rap ON proj.ds.req_clustered GRANT TO ('user:a@example.com') FILTER USING (status = 'ACTIVE');",
			"CREATE VIEW proj.ds.v_req AS SELECT order_id, order_ts FROM proj.ds.req_clustered;",
			"CREATE MATERIALIZED VIEW proj.ds.mv_req PARTITION BY d AS SELECT DATE(order_ts) AS d, COUNT(*) AS n FROM proj.ds.req_clustered GROUP BY d;",
			"CREATE TABLE FUNCTION proj.ds.tvf_req() AS (SELECT order_id, order_ts FROM proj.ds.req_clustered);",
		} {
			fr := extractFlatResolvedForSQL(t, store, sql)
			assert.Empty(t, rules.EvalBQPerf(fr, true, true, true), "unexpected BQP001-003 for: %s", sql)
		}
	})

	t.Run("INSERT target scan suppresses BQP001-BQP003 while source scans are still checked", func(t *testing.T) {
		t.Parallel()

		for _, okSQL := range []string{
			"INSERT INTO proj.ds.req_clustered (order_id, customer_id, status, emb, order_ts, ship_ts) VALUES (1, 10, 'OK', [1.0], TIMESTAMP '2026-03-01 00:00:00Z', NULL);",
			"INSERT INTO proj.ds.req_clustered (order_id, customer_id, status, emb, order_ts, ship_ts) SELECT order_id, customer_id, status, emb, order_ts, ship_ts FROM proj.ds.unpart_src;",
			"INSERT INTO proj.ds.req_clustered (order_id, customer_id, status, emb, order_ts, ship_ts) SELECT order_id, customer_id, status, emb, order_ts, ship_ts FROM proj.ds.req_clustered WHERE order_ts = TIMESTAMP '2026-03-01 00:00:00Z' AND customer_id = 42;",
			"FROM proj.ds.unpart_src |> SELECT order_id, customer_id, status, emb, order_ts, ship_ts |> INSERT INTO proj.ds.req_clustered (order_id, customer_id, status, emb, order_ts, ship_ts);",
		} {
			fr := extractFlatResolvedForSQL(t, store, okSQL)
			assert.Empty(t, rules.EvalBQPerf(fr, true, true, true), "unexpected BQP001-003 for: %s", okSQL)
		}

		// Negative control: unfiltered SELECT source inside INSERT must still report BQP001 and BQP003.
		badSrc := "INSERT INTO proj.ds.unpart_src (order_id, customer_id, status, emb, order_ts, ship_ts) SELECT order_id, customer_id, status, emb, order_ts, ship_ts FROM proj.ds.req_clustered;"
		findings := rules.EvalBQPerf(extractFlatResolvedForSQL(t, store, badSrc), true, true, true)
		require.Len(t, findings, 2)
		assert.Equal(t, []string{"BQP001", "BQP003"}, []string{findings[0].Code, findings[1].Code})
	})

	t.Run("MERGE WHEN pruning and unguarded WHEN NOT MATCHED BY SOURCE", func(t *testing.T) {
		t.Parallel()

		for _, okSQL := range []string{
			"MERGE INTO proj.ds.req_clustered AS t USING proj.ds.unpart_src AS s ON t.order_id = s.order_id WHEN MATCHED AND t.order_ts = TIMESTAMP '2026-03-01 00:00:00Z' AND t.customer_id = 42 THEN UPDATE SET status = s.status;",
			"MERGE INTO proj.ds.req_clustered AS t USING proj.ds.unpart_src AS s ON FALSE WHEN NOT MATCHED AND s.order_ts = TIMESTAMP '2026-03-01 00:00:00Z' THEN INSERT (order_id, customer_id, status, emb, order_ts, ship_ts) VALUES (s.order_id, s.customer_id, s.status, s.emb, s.order_ts, s.ship_ts) WHEN NOT MATCHED BY SOURCE AND t.order_ts = TIMESTAMP '2026-03-01 00:00:00Z' AND t.customer_id = 42 THEN DELETE;",
			"MERGE INTO proj.ds.req_clustered AS t USING proj.ds.unpart_src AS s ON t.order_id = s.order_id AND t.order_ts = TIMESTAMP '2026-03-01 00:00:00Z' AND t.customer_id = 42 WHEN MATCHED THEN UPDATE SET status = s.status WHEN NOT MATCHED BY SOURCE AND t.order_ts = TIMESTAMP '2026-03-01 00:00:00Z' AND t.customer_id = 42 THEN DELETE;",
		} {
			fr := extractFlatResolvedForSQL(t, store, okSQL)
			assert.Empty(t, rules.EvalBQPerf(fr, true, true, true), "unexpected BQP001-003 for: %s", okSQL)
		}

		// Negative control 1: ON filter cannot prune an unguarded WHEN NOT MATCHED BY SOURCE.
		unguarded := "MERGE INTO proj.ds.req_clustered AS t USING proj.ds.unpart_src AS s ON t.order_id = s.order_id AND t.order_ts = TIMESTAMP '2026-03-01 00:00:00Z' WHEN NOT MATCHED BY SOURCE THEN DELETE;"
		uFindings := rules.EvalBQPerf(extractFlatResolvedForSQL(t, store, unguarded), true, true, true)
		require.Len(t, uFindings, 2)
		assert.Equal(t, []string{"BQP001", "BQP003"}, []string{uFindings[0].Code, uFindings[1].Code})

		// Negative control 2: WHEN MATCHED filter alone cannot prune when WHEN NOT MATCHED BY TARGET uses a non-FALSE ON.
		withInsert := "MERGE INTO proj.ds.req_clustered AS t USING proj.ds.unpart_src AS s ON t.order_id = s.order_id WHEN MATCHED AND t.order_ts = TIMESTAMP '2026-03-01 00:00:00Z' AND t.customer_id = 42 THEN UPDATE SET status = s.status WHEN NOT MATCHED THEN INSERT (order_id, customer_id, status, emb, order_ts, ship_ts) VALUES (s.order_id, s.customer_id, s.status, s.emb, s.order_ts, s.ship_ts);"
		iFindings := rules.EvalBQPerf(extractFlatResolvedForSQL(t, store, withInsert), true, true, true)
		require.Len(t, iFindings, 2)
		assert.Equal(t, []string{"BQP001", "BQP003"}, []string{iFindings[0].Code, iFindings[1].Code})
	})

	t.Run("BQP004 allows scalar CTE inside INSERT INTO target", func(t *testing.T) {
		t.Parallel()

		sql := "INSERT INTO proj.ds.opt_orders (order_id, order_ts, ship_ts, status) WITH cte AS (SELECT 1 AS order_id, TIMESTAMP '2026-03-01 00:00:00Z' AS order_ts, CAST(NULL AS TIMESTAMP) AS ship_ts, 'OK' AS status) SELECT * FROM cte;"
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP004", sql, store, map[string]any{"allow_ctes": true}, nil))
	})

	t.Run("BQP016 flags explicit require_partition_filter = FALSE on CLONE and LIKE", func(t *testing.T) {
		t.Parallel()

		for _, badSQL := range []string{
			"CREATE TABLE proj.ds.cloned CLONE proj.ds.req_clustered OPTIONS (require_partition_filter = FALSE);",
			"CREATE TABLE proj.ds.liked LIKE proj.ds.req_clustered OPTIONS (require_partition_filter = FALSE);",
		} {
			got := runSingleRuleOnSQL(t, "BQP016", badSQL, nil, nil, nil)
			require.Len(t, got, 1, "expected BQP016 for: %s", badSQL)
			assert.Equal(t, "BQP016", got[0].Code)
		}

		// Control: CLONE/LIKE without explicit FALSE does not fire AST-only BQP016.
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP016", "CREATE TABLE proj.ds.cloned CLONE proj.ds.req_clustered;", nil, nil, nil))
		assert.Empty(t, runSingleRuleOnSQL(t, "BQP016", "CREATE TABLE proj.ds.liked LIKE proj.ds.req_clustered;", nil, nil, nil))
	})
}
