package analysis_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goccy/go-googlesql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter"
	"github.com/paulourio/bqlang/linter/rules"
)

func newLintTestEngine(t *testing.T) *analysis.Engine {
	t.Helper()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// 1. Optional-partitioned table (time partitioning, requirePartitionFilter = false).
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
			{Name: "order_ts", Type: "TIMESTAMP", Mode: catalog.ModeRequired},
			{Name: "ship_ts", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
			{Name: "status", Type: "STRING", Mode: catalog.ModeNullable},
		},
	})

	// 2. Ingestion-time partitioned table without requirePartitionFilter.
	store.PutTable(&catalog.TableMeta{
		Ref:              catalog.TableRef{Project: "proj", Dataset: "ds", Table: "raw_logs"},
		Type:             catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{Type: "DAY"},
		Schema: []catalog.ColumnMeta{
			{Name: "msg", Type: "STRING", Mode: catalog.ModeNullable},
		},
	})

	// 3. Clustered table (multi-column: tenant_id, region) without partitioning.
	store.PutTable(&catalog.TableMeta{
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
	})

	// 4. Nested-struct clustered + partitioned table.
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
				},
			},
		},
	})

	// 5. Flat dimension table for joins.
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "orgs"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "org_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "tenant_id", Type: "STRING", Mode: catalog.ModeRequired},
			{Name: "created_ts", Type: "TIMESTAMP", Mode: catalog.ModeNullable},
		},
	})

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	return eng
}

func diagCodes(diags []analysis.Diagnostic) []string {
	codes := make([]string, 0, len(diags))
	for _, d := range diags {
		codes = append(codes, d.Code)
	}

	return codes
}

func TestMissingPartitionFilterLintRules(t *testing.T) {
	t.Parallel()

	eng := newLintTestEngine(t)
	ctx := t.Context()

	t.Run("missing filter on optional partitioned table", func(t *testing.T) {
		t.Parallel()
		eng.OpenDocument("file:///p_missing.sql", "SELECT order_id FROM orders WHERE status = 'PAID'", 1, nil)
		diags, err := eng.Diagnostics(ctx, "file:///p_missing.sql")
		require.NoError(t, err)
		require.Len(t, diags, 1)
		assert.Equal(t, analysis.DiagCodeMissingPartitionFilter, diags[0].Code)
		assert.Equal(t, analysis.SeverityWarning, diags[0].Severity)
		assert.Contains(t, diags[0].Message, "order_ts")
	})

	t.Run("missing filter on ingestion-time partitioned table", func(t *testing.T) {
		t.Parallel()
		eng.OpenDocument("file:///p_ing_miss.sql", "SELECT msg FROM raw_logs", 1, nil)
		diags, err := eng.Diagnostics(ctx, "file:///p_ing_miss.sql")
		require.NoError(t, err)
		require.Len(t, diags, 1)
		assert.Equal(t, analysis.DiagCodeMissingPartitionFilter, diags[0].Code)
		assert.Contains(t, diags[0].Message, "_PARTITIONTIME/_PARTITIONDATE")

		eng.OpenDocument("file:///p_ing_ok.sql", "SELECT msg FROM raw_logs WHERE _PARTITIONDATE = DATE '2026-03-01'", 1, nil)
		diagsOK, err := eng.Diagnostics(ctx, "file:///p_ing_ok.sql")
		require.NoError(t, err)
		assert.Empty(t, diagsOK)
	})

	t.Run("satisfied via WHERE, JOIN ON, CTE, BETWEEN, OR, BigQuery temporal wrappers, and Pipe syntax", func(t *testing.T) {
		t.Parallel()
		validQueries := []string{
			"SELECT order_id FROM orders WHERE order_ts >= TIMESTAMP '2026-03-01 00:00:00 UTC'",
			"SELECT order_id FROM orders WHERE order_ts BETWEEN TIMESTAMP '2026-03-01' AND TIMESTAMP '2026-03-02'",
			"SELECT order_id FROM orders WHERE order_ts = TIMESTAMP '2026-03-01' OR order_ts = TIMESTAMP '2026-03-02'",
			"SELECT DATE(order_ts) AS day, COUNT(*) AS n FROM orders WHERE DATE(order_ts) BETWEEN DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY) AND DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY) AND status = 'PAID' GROUP BY day ORDER BY day",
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
			"SELECT kind FROM telemetry WHERE TIMESTAMP(event_dt) >= TIMESTAMP '2026-03-01 00:00:00 UTC' AND ctx.org_id = 42",
			"SELECT kind FROM telemetry WHERE DATETIME(event_dt) >= DATETIME '2026-03-01 00:00:00' AND ctx.org_id = 42",
			"SELECT o.order_id FROM orgs g JOIN orders o ON o.order_ts >= g.created_ts",
			"WITH c AS (SELECT order_id, order_ts FROM orders) SELECT order_id FROM c WHERE order_ts >= TIMESTAMP '2026-03-01'",
			"WITH d AS (SELECT order_id, DATE(order_ts) AS day FROM orders) SELECT order_id FROM d WHERE day = DATE '2026-03-01'",
			"SELECT DATE(order_ts) AS day, COUNT(*) AS n FROM orders GROUP BY day HAVING day = DATE '2026-03-01'",
			"FROM orders |> WHERE order_ts >= TIMESTAMP '2026-03-01' |> SELECT order_id",
			"FROM orders |> EXTEND DATE(order_ts) AS day |> WHERE day = DATE '2026-03-01' |> SELECT order_id",
			"DELETE FROM orders WHERE order_ts < TIMESTAMP '2025-01-01'",
		}

		for i, q := range validQueries {
			uri := fmt.Sprintf("file:///p_valid_%d.sql", i)
			eng.OpenDocument(uri, q, 1, nil)
			diags, err := eng.Diagnostics(ctx, uri)
			require.NoError(t, err, q)
			assert.Empty(t, diags, "expected no lint warnings for %q", q)
		}

		// Offline cost summary also marks DATE(order_ts) BETWEEN ... as PartitionFiltered.
		costURI := "file:///p_cost_date_between.sql"
		eng.OpenDocument(
			costURI,
			"SELECT DATE(order_ts) AS day, COUNT(*) FROM orders WHERE DATE(order_ts) BETWEEN DATE_SUB(CURRENT_DATE(), INTERVAL 7 DAY) AND DATE_SUB(CURRENT_DATE(), INTERVAL 1 DAY) GROUP BY day",
			1,
			nil,
		)
		costSum, err := eng.DocumentCost(ctx, costURI)
		require.NoError(t, err)
		require.Len(t, costSum.Statements, 1)
		assert.True(t, costSum.Statements[0].PartitionFiltered)
	})

	t.Run("non-prunable expressions, unpruned OR, and intra-table comparison", func(t *testing.T) {
		t.Parallel()
		nonPrunable := []string{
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

		for i, q := range nonPrunable {
			uri := fmt.Sprintf("file:///p_nonprune_%d.sql", i)
			eng.OpenDocument(uri, q, 1, nil)
			diags, err := eng.Diagnostics(ctx, uri)
			require.NoError(t, err, q)
			require.Len(t, diags, 1, "expected non-prunable warning for %q", q)
			assert.Equal(t, analysis.DiagCodeMissingPartitionFilter, diags[0].Code)
			assert.Contains(t, strings.ToLower(diags[0].Message), "cannot prune partitions", q)
		}
	})
}

func TestClusteringFilterLintRules(t *testing.T) {
	t.Parallel()

	eng := newLintTestEngine(t)
	ctx := t.Context()

	t.Run("unused clustering columns emit BQP003", func(t *testing.T) {
		t.Parallel()
		eng.OpenDocument("file:///c_missing.sql", "SELECT plan FROM accounts WHERE plan = 'PRO'", 1, nil)
		diags, err := eng.Diagnostics(ctx, "file:///c_missing.sql")
		require.NoError(t, err)
		require.Len(t, diags, 1)
		assert.Equal(t, analysis.DiagCodeClusteringFilter, diags[0].Code)
		assert.Equal(t, analysis.SeverityWarning, diags[0].Severity)
		assert.Contains(t, diags[0].Message, "(tenant_id, region)")
		assert.Contains(t, diags[0].Message, "tenant_id")
	})

	t.Run("secondary cluster column without leading column emits prefix warning", func(t *testing.T) {
		t.Parallel()
		eng.OpenDocument("file:///c_prefix.sql", "SELECT plan FROM accounts WHERE region = 'US'", 1, nil)
		diags, err := eng.Diagnostics(ctx, "file:///c_prefix.sql")
		require.NoError(t, err)
		require.Len(t, diags, 1)
		assert.Equal(t, analysis.DiagCodeClusteringFilter, diags[0].Code)
		assert.Contains(t, diags[0].Message, "without leading cluster column tenant_id")
	})

	t.Run("non-prunable wrapper on leading cluster column", func(t *testing.T) {
		t.Parallel()
		eng.OpenDocument("file:///c_nonsarg.sql", "SELECT plan FROM accounts WHERE LOWER(tenant_id) = 'acme'", 1, nil)
		diags, err := eng.Diagnostics(ctx, "file:///c_nonsarg.sql")
		require.NoError(t, err)
		require.Len(t, diags, 1)
		assert.Equal(t, analysis.DiagCodeClusteringFilter, diags[0].Code)
		assert.Contains(t, strings.ToLower(diags[0].Message), "cannot prune storage blocks")
	})

	t.Run("satisfied via WHERE, JOIN ON, JOIN USING, IN, LIKE, STARTS_WITH, nested STRUCT, DML, and Pipe", func(t *testing.T) {
		t.Parallel()
		validQueries := []string{
			"SELECT plan FROM accounts WHERE tenant_id = 'acme'",
			"SELECT plan FROM accounts WHERE tenant_id IN ('acme', 'globex')",
			"SELECT plan FROM accounts WHERE tenant_id IN UNNEST(@tenants)",
			"SELECT plan FROM accounts WHERE tenant_id IN (SELECT tenant_id FROM orgs)",
			"SELECT plan FROM accounts WHERE tenant_id LIKE 'acme%'",
			"SELECT plan FROM accounts WHERE STARTS_WITH(tenant_id, 'acme')",
			"SELECT a.plan FROM orgs g JOIN accounts a ON g.tenant_id = a.tenant_id",
			"SELECT a.plan FROM orgs JOIN accounts a USING (tenant_id)",
			"SELECT kind FROM telemetry WHERE event_dt = DATE '2026-03-01' AND ctx.org_id = 42",
			"SELECT t.kind FROM orgs g JOIN telemetry t ON g.org_id = t.ctx.org_id WHERE t.event_dt = DATE '2026-03-01'",
			"WITH c AS (SELECT event_dt, ctx.org_id AS oid, kind FROM telemetry) SELECT kind FROM c WHERE event_dt = DATE '2026-03-01' AND oid = 7",
			"FROM accounts |> WHERE tenant_id = 'acme' |> SELECT plan",
			"UPDATE accounts SET plan = 'ENT' WHERE tenant_id = 'acme'",
			"MERGE INTO accounts t USING orgs s ON t.tenant_id = s.tenant_id WHEN MATCHED THEN UPDATE SET plan = 'ENT'",
		}

		for i, q := range validQueries {
			uri := "file:///c_valid_" + string(rune('a'+i)) + ".sql"
			eng.OpenDocument(uri, q, 1, nil)
			diags, err := eng.Diagnostics(ctx, uri)
			require.NoError(t, err, q)
			assert.Empty(t, diags, "expected no lint warnings for %q", q)
		}
	})

	t.Run("partitioned and clustered table emits both warnings when unfiltered and respects severities", func(t *testing.T) {
		t.Parallel()
		uri := "file:///both.sql"
		eng.OpenDocument(uri, "SELECT kind FROM telemetry", 1, nil)

		diags, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{
			analysis.DiagCodeMissingPartitionFilter,
			analysis.DiagCodeClusteringFilter,
		}, diagCodes(diags))

		// Reconfigure severities without re-parsing: missing_partition = error, clustering = off.
		custom := bqconfig.DefaultLSPOptions()
		custom.DefaultProject = "proj"
		custom.DefaultDataset = "ds"
		custom.MissingPartitionFilterSeverity = bqconfig.SeverityError
		custom.ClusteringFilterSeverity = bqconfig.SeverityOff
		require.NoError(t, eng.UpdateDocumentConfig(uri, &analysis.DocumentConfig{Options: custom}))

		diags2, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		require.Len(t, diags2, 1)
		assert.Equal(t, analysis.DiagCodeMissingPartitionFilter, diags2[0].Code)
		assert.Equal(t, analysis.SeverityError, diags2[0].Severity)
	})
}

func TestCollectScanLintIssuesFromFlatComplexParityAndDefensiveFallback(t *testing.T) {
	t.Parallel()

	require.NoError(t, wasm.Init())

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	ordersBytes := catalog.FlexInt64(1 << 30)
	ordersMeta := &catalog.TableMeta{
		Ref:                    catalog.TableRef{Project: "proj", Dataset: "ds", Table: "orders"},
		Type:                   catalog.TableTypeTable,
		NumBytes:               &ordersBytes,
		RequirePartitionFilter: true,
		TimePartitioning: &catalog.TimePartitioning{
			Type:                   "DAY",
			Field:                  "order_ts",
			RequirePartitionFilter: true,
		},
		Schema: []catalog.ColumnMeta{
			{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "order_ts", Type: "TIMESTAMP", Mode: catalog.ModeRequired},
			{Name: "status", Type: "STRING", Mode: catalog.ModeNullable},
		},
	}
	ordersMeta.Normalize(ordersMeta.Ref)
	store.PutTable(ordersMeta)
	store.PutTable(&catalog.TableMeta{
		Ref:              catalog.TableRef{Project: "proj", Dataset: "ds", Table: "raw_logs"},
		Type:             catalog.TableTypeTable,
		TimePartitioning: &catalog.TimePartitioning{Type: "DAY", RequirePartitionFilter: true},
		Schema: []catalog.ColumnMeta{
			{Name: "msg", Type: "STRING", Mode: catalog.ModeNullable},
		},
	})
	store.PutTable(&catalog.TableMeta{
		Ref:        catalog.TableRef{Project: "proj", Dataset: "ds", Table: "accounts"},
		Type:       catalog.TableTypeTable,
		Clustering: &catalog.ClusteringInfo{Fields: []string{"tenant_id", "region"}},
		Schema: []catalog.ColumnMeta{
			{Name: "tenant_id", Type: "STRING", Mode: catalog.ModeRequired},
			{Name: "region", Type: "STRING", Mode: catalog.ModeNullable},
		},
	})
	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "orgs"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "tenant_id", Type: "STRING", Mode: catalog.ModeRequired},
		},
	})

	po, err := wasm.NewParserOptions()
	require.NoError(t, err)
	aoDefault, tfDefault, err := wasm.NewAnalyzerOptions()
	require.NoError(t, err)

	aoNoRew, tfNoRew, err := wasm.NewAnalyzerOptions()
	require.NoError(t, err)
	var setErr error
	wasm.WithLock(func() {
		setErr = aoNoRew.EnableRewrite(googlesql.ResolvedASTRewriteRewritePipeIf, false)
		if setErr == nil {
			setErr = aoNoRew.EnableRewrite(googlesql.ResolvedASTRewriteRewriteGeneralizedQueryStmt, false)
		}
	})
	require.NoError(t, setErr)

	collectIssues := func(sql string, withFlatAST bool, ao *googlesql.AnalyzerOptions, tf *googlesql.TypeFactory) []rules.Finding {
		t.Helper()
		var (
			tokens []syntax.Token
			mask   syntax.TokenTriggerMask
		)
		if withFlatAST {
			tokens, mask = syntax.ScanWithFlags(sql)
		}
		fr, bErr := wasm.WithLockErr(func() (*sqlir.FlatResolved, error) {
			pOut, pErr := googlesql.ParseStatement(sql, po)
			if pErr != nil {
				return nil, pErr
			}
			astStmt, sErr := pOut.Statement()
			if sErr != nil {
				return nil, sErr
			}
			var flatAST *sqlir.FlatAST
			if withFlatAST {
				var fErr error
				flatAST, fErr = sqlir.ExtractFlatASTLocked(sql, astStmt, tokens, mask)
				if fErr != nil {
					return nil, fErr
				}
			}
			cat, cErr := catalog.NewCatalogForAnalysis(store, nil, nil)
			if cErr != nil {
				return nil, cErr
			}
			aOut, aErr := googlesql.AnalyzeStatementFromParserAST(astStmt, ao, sql, cat.GoogleSQLCatalog(), tf)
			if aErr != nil {
				return nil, aErr
			}

			return sqlir.ExtractFlatResolvedOutputLocked(sql, flatAST, aOut, cat)
		})
		require.NoError(t, bErr, sql)

		return rules.EvalBQPerf(fr, true, true, true)
	}

	queries := []string{
		"WITH orders AS (SELECT tenant_id FROM orgs) FROM orders |> SELECT 1 AS order_id, TIMESTAMP '2026-01-01 00:00:00Z' AS order_ts |> INSERT INTO orders (order_id, order_ts)",
		"WITH accounts AS (SELECT msg AS tenant_id FROM raw_logs) FROM accounts |> SELECT tenant_id |> INSERT INTO accounts (tenant_id)",
		"FROM orders |> WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z' |> SELECT order_id, order_ts |> INSERT INTO orders (order_id, order_ts)",
		"WITH orders AS (SELECT order_id FROM orders) SELECT order_id FROM orders",
		"WITH RECURSIVE r AS (SELECT order_id FROM orders UNION ALL SELECT order_id + 1 FROM r WHERE order_id < 5) SELECT order_id FROM r",
		"FROM accounts |> SELECT tenant_id, region |> IF NOT TRUE THEN (|> SELECT tenant_id, region |> INSERT INTO accounts (tenant_id, region)) ELSE (|> SELECT tenant_id |> INSERT INTO accounts (tenant_id))",
		"FROM accounts |> SELECT tenant_id, region |> IF CAST(FALSE AS BOOL) THEN (|> SELECT tenant_id, region |> INSERT INTO accounts (tenant_id, region)) ELSE (|> SELECT tenant_id |> INSERT INTO accounts (tenant_id))",
		"FROM orgs |> SELECT tenant_id |> FORK (|> JOIN (SELECT order_id, order_ts FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') o1 ON o1.order_id = 1 |> SELECT tenant_id |> INSERT INTO accounts (tenant_id)), (|> JOIN orders o2 ON o2.order_id = 2 |> SELECT o2.order_id)",
		"FROM orgs |> SELECT tenant_id |> FORK (|> JOIN (SELECT order_id, order_ts FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') o1 ON o1.order_id = 1 |> SELECT order_id, order_ts |> INSERT INTO orders (order_id, order_ts)), (|> JOIN orders o2 ON o2.order_id = 2 |> SELECT o2.order_id)",
		"FROM orgs |> SELECT tenant_id |> TEE (|> JOIN (SELECT order_id, order_ts FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') o1 ON o1.order_id = 1 |> SELECT tenant_id |> INSERT INTO accounts (tenant_id)) |> JOIN orders o2 ON o2.order_id = 2 |> SELECT o2.order_id",
		"FROM orgs |> SELECT tenant_id |> TEE (|> JOIN (SELECT order_id, order_ts FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') o1 ON o1.order_id = 1 |> SELECT order_id, order_ts |> INSERT INTO orders (order_id, order_ts)) |> JOIN orders o2 ON o2.order_id = 2 |> SELECT o2.order_id",
		"SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS max_id FROM orders",
		"SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS max_id FROM orders WHERE EXISTS (SELECT 1 FROM orders)",
		"SELECT order_id FROM orders WHERE EXISTS (SELECT 1 FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')",
		"SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS max_id, COUNT(*) AS cnt FROM orders GROUP BY order_id HAVING EXISTS (SELECT 1 FROM orders)",
		"SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS max_id FROM orders ORDER BY (SELECT MIN(order_id) FROM orders)",
		"SELECT COUNT(*) AS cnt FROM orders GROUP BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')",
		"SELECT order_id FROM orders WHERE EXISTS (SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orders)",
		"SELECT (SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orders) FROM orders",
		"FROM orders |> SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS max_id",
		"SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS max_id, order_id FROM (FROM orders |> SELECT (SELECT MIN(order_id) FROM orders) AS min_id, order_id)",
		"SELECT (SELECT 1 FROM orders) AS outer_x FROM (FROM orders |> EXTEND (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS m)",
		"WITH cte AS (FROM orders |> EXTEND (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS m) SELECT (SELECT 1 FROM orders) AS outer_x FROM cte",
		"(SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS m FROM orgs) |> FORK (|> SELECT (SELECT MIN(order_id) FROM orders) AS n), (|> SELECT m)",
		"SELECT (SELECT 1 FROM orders) AS outer_x FROM (FROM orders |> AGGREGATE MAX((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS m)",
		"SELECT (SELECT 1 FROM orders) AS outer_x FROM (FROM orders |> WINDOW SUM(order_id) OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s)",
		"SELECT SUM(order_id) OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s FROM orders ORDER BY (SELECT MIN(order_id) FROM orders)",
		"SELECT SUM(order_id) OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s FROM orders QUALIFY ROW_NUMBER() OVER (ORDER BY (SELECT MIN(order_id) FROM orders)) = 1",
		"SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS max_id FROM orders QUALIFY ROW_NUMBER() OVER (ORDER BY (SELECT MIN(order_id) FROM orders)) = 1",
		"UPDATE orders SET order_id = (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') WHERE EXISTS (SELECT 1 FROM orders)",
		"SELECT (SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orders WHERE EXISTS (SELECT 1 FROM orders)",
		"FROM orgs |> SELECT tenant_id |> IF CAST(0 AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF SAFE_CAST(0 AS BOOLEAN) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF CAST('false' AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF SAFE_CAST('false' AS BOOLEAN) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF CAST('TRUE' AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF SAFE_CAST('invalid' AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF CAST(0x0e AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF CAST(0x1E AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF CAST(0xdead AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF CAST(-0x1e AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF CAST(0x0 AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF CAST(r'false' AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF CAST(R'TRUE' AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF SAFE_CAST(r'invalid' AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF CAST(CAST(0 AS INT64) AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF CAST(SAFE_CAST('false' AS STRING) AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF CAST(CAST(1 AS INT64) AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"SELECT (SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orgs) AS x FROM orders WHERE EXISTS (SELECT (SELECT 1 FROM orders) FROM orgs)",
		"SELECT SUM(order_id) OVER w AS s FROM orders QUALIFY ROW_NUMBER() OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) = 1 WINDOW w AS (ORDER BY (SELECT MIN(order_id) FROM orders))",
		"SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS m, ARRAY_AGG(order_id ORDER BY (SELECT MIN(order_id) FROM orders)) AS ids FROM orders",
		"SELECT SUM(order_id) OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s, (SELECT MIN(order_id) FROM orders) AS m FROM orders",
		"SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS max_id, MAX((SELECT MIN(order_id) FROM orders)) AS min_id FROM orders",
		"SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS m, SUM((SELECT MIN(order_id) FROM orders)) AS s FROM orders",
		"SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS a, COALESCE((SELECT MIN(order_id) FROM orders), 0) AS b FROM orders",
		"SELECT SUM((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) OVER () AS s, (SELECT MIN(order_id) FROM orders) AS m FROM orders",
		"SELECT (SELECT 1 FROM orders) AS outer_x, s FROM (FROM orders |> SELECT order_id, SUM(order_id) OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s)",
		"SELECT (SELECT 1 FROM orders) AS a, s FROM (FROM orders |> EXTEND SUM(order_id) OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s)",
		"SELECT (SELECT 1 FROM orders) AS outer_x, s FROM (FROM orders |> WINDOW SUM(order_id) OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s)",
		"SELECT (SELECT 1 FROM orders) AS outer_x, m FROM (FROM orders |> AGGREGATE MAX((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS m)",
		"FROM orders |> AGGREGATE SUM((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s GROUP BY (SELECT MIN(order_id) FROM orders) AS g",
		"SELECT (SELECT (SELECT 1 FROM orders) FROM orgs) AS a, (SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orgs) AS b FROM orgs",
		"SELECT tenant_id FROM orgs WHERE EXISTS (SELECT (SELECT 1 FROM orders) FROM orgs) AND EXISTS (SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orgs)",
		"MERGE orders t USING (SELECT order_id, order_ts FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') s ON t.order_id = s.order_id WHEN MATCHED AND EXISTS (SELECT (SELECT 1 FROM orders) FROM orgs) THEN UPDATE SET order_id = (SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orgs)",
		"MERGE orders t USING (SELECT (SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orgs) AS oid FROM orgs) s ON t.order_id = s.oid WHEN MATCHED AND EXISTS (SELECT (SELECT 1 FROM orders) FROM orgs) THEN UPDATE SET order_id = (SELECT (SELECT 1 FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orgs)",
		"UPDATE orders SET order_id = (SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orgs) WHERE EXISTS (SELECT (SELECT 1 FROM orders) FROM orgs)",
		"SELECT MAX((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS m FROM orders HAVING ARRAY_LENGTH(ARRAY_AGG(order_id ORDER BY (SELECT MIN(order_id) FROM orders))) > 0",
		"SELECT MAX((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS m FROM orders ORDER BY ARRAY_LENGTH(ARRAY_AGG(order_id ORDER BY (SELECT MIN(order_id) FROM orders)))",
		"SELECT MAX((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS m, ARRAY_AGG(order_id ORDER BY (SELECT MIN(order_id) FROM orders)) AS arr FROM orders",
		"SELECT ARRAY_AGG((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') ORDER BY (SELECT MIN(order_id) FROM orders)) AS arr FROM orders",
		"SELECT SUM((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) OVER (ORDER BY (SELECT MIN(order_id) FROM orders)) AS s, (SELECT MAX(order_id) FROM orders) AS m FROM orders",
		"SELECT order_id, SUM(MAX((SELECT MIN(order_id) FROM orders))) OVER (ORDER BY order_id) AS s FROM orders GROUP BY order_id ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')",
		"SELECT SUM(order_id) OVER w AS s1, COUNT(*) OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s2 FROM orders WINDOW w AS (ORDER BY (SELECT MIN(order_id) FROM orders))",
		"SELECT SUM(order_id) OVER w2 AS a, COUNT(*) OVER w1 AS b FROM orders WINDOW w1 AS (ORDER BY (SELECT MIN(order_id) FROM orders)), w2 AS (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z'))",
		"SELECT COUNT(*) OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s2 FROM orders QUALIFY SUM(order_id) OVER w > 0 WINDOW w AS (ORDER BY (SELECT MIN(order_id) FROM orders))",
		"SELECT (SELECT 1 FROM orders) AS x, SUM(order_id) OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s FROM orders WHERE (SELECT MIN(order_id) FROM orders) > 0",
		"SELECT (SELECT 1 FROM orders) AS outer_x, s FROM (FROM orders |> EXTEND 0 AS s |> SET s = (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z'))",
		"SELECT MAX((SELECT 1 FROM orders)) AS outer_m, ANY_VALUE(m) AS m2 FROM (FROM orders |> AGGREGATE MAX((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS m |> SET m = m + 1)",
		"SELECT SUM(1) OVER (ORDER BY (SELECT 1 FROM orders)) AS outer_w, s FROM (FROM orders |> WINDOW SUM(order_id) OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s |> ORDER BY s)",
		"SELECT SUM(1) OVER (ORDER BY (SELECT 1 FROM orders)) AS outer_w, MAX(s) AS sum_s FROM (FROM orders |> WINDOW SUM(order_id) OVER (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS s)",
		"SELECT MAX((SELECT 1 FROM orders)) AS outer_m, ANY_VALUE(m) AS inner_m FROM (FROM orders |> AGGREGATE MAX((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS m)",
		"SELECT MAX((SELECT 1 FROM orders)) AS outer_m, ANY_VALUE(m) AS inner_m FROM (FROM orders |> AGGREGATE MAX((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS m |> ORDER BY m)",
		"SELECT MAX((SELECT 1 FROM orders)) AS outer_m, ANY_VALUE(m) AS inner_m FROM (FROM orders |> AGGREGATE MAX((SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z')) AS m |> LIMIT 5)",
		"FROM orgs |> SELECT tenant_id |> IF CAST(+CAST(0 AS INT64) AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		"FROM orgs |> SELECT tenant_id |> IF CAST(+(+CAST(1 AS INT64)) AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)",
		`FROM orgs |> SELECT tenant_id |> IF CAST('\x66alse' AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)`,
		`FROM orgs |> SELECT tenant_id |> IF CAST('\x74rue' AS BOOL) THEN (|> JOIN orders o1 ON o1.order_id = 1) ELSE (|> JOIN orders o2 ON o2.order_id = 2)`,
		"FROM (SELECT status, order_id FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') |> PIVOT(COUNT(order_id) FOR status IN ('A', 'B'))",
		"SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS max_id, t.order_id FROM (SELECT (SELECT MIN(order_id) FROM orders) AS min_id, order_id FROM orders) AS t",
		"SELECT (SELECT 1 FROM orders) AS a, x.order_id FROM (SELECT order_id FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') x JOIN (SELECT order_id FROM orders) y ON x.order_id = y.order_id",
		"SELECT (SELECT SUM(order_id) OVER w FROM orders WINDOW w AS (ORDER BY (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z'))) AS s FROM orgs",
	}

	for _, sql := range queries {
		issuesWithAST := collectIssues(sql, true, aoDefault, tfDefault)
		issuesNoAST := collectIssues(sql, false, aoDefault, tfDefault)
		assert.Equal(t, issuesWithAST, issuesNoAST, "lint issues must match between flatAST!=nil and flatAST==nil for %q", sql)
		issuesNoRew := collectIssues(sql, false, aoNoRew, tfNoRew)
		assert.ElementsMatch(t, issuesWithAST, issuesNoRew, "lint issues must match with REWRITE_PIPE_IF and REWRITE_GENERALIZED_QUERY_STMT=false for %q", sql)
	}

	// Verify UPDATE ... SET ... FROM ... WHERE ... when FEATURE_DML_UPDATE_WITH_JOIN is enabled.
	updateJoinLang := catalog.DefaultLSPLanguageOptions()
	wasm.WithLock(func() {
		setErr = updateJoinLang.EnableLanguageFeature(googlesql.LanguageFeatureFeatureDmlUpdateWithJoin)
	})
	require.NoError(t, setErr)
	aoUpd, tfUpd, err := wasm.NewAnalyzerOptions(updateJoinLang)
	require.NoError(t, err)
	for _, sql := range []string{
		"UPDATE orders SET order_id = src.order_id FROM (SELECT order_id FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') src WHERE orders.order_id = src.order_id AND EXISTS (SELECT 1 FROM orders)",
		"UPDATE orders SET order_id = (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') FROM orgs WHERE EXISTS (SELECT 1 FROM orders)",
	} {
		issuesWithAST := collectIssues(sql, true, aoUpd, tfUpd)
		issuesNoAST := collectIssues(sql, false, aoUpd, tfUpd)
		assert.Equal(t, issuesWithAST, issuesNoAST, "lint issues must match for UPDATE FROM %q", sql)
	}

	// Verify Engine Cost & Diagnostics consistency on complex sargable vs non-sargable queries.
	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	costFilteredSQL := "SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS max_id FROM orders WHERE order_ts >= TIMESTAMP '2026-01-01 00:00:00Z'"
	eng.OpenDocument("file:///cost_filtered.sql", costFilteredSQL, 1, &analysis.DocumentConfig{Store: store, Options: opts})
	costFiltered, err := eng.DocumentCost(t.Context(), "file:///cost_filtered.sql")
	require.NoError(t, err)
	require.Len(t, costFiltered.Statements, 1)
	assert.True(t, costFiltered.Statements[0].PartitionFiltered)

	diagsFiltered, err := eng.Diagnostics(t.Context(), "file:///cost_filtered.sql")
	require.NoError(t, err)
	assert.Empty(t, diagsFiltered)

	// Self-subquery with filtered inner orders scan and unfiltered outer orders scan:
	// table-level cost deduplication reports PartitionFiltered=true when any scan of orders is filtered,
	// while Diagnostics still flags the unfiltered outer scan.
	costUnfilteredSQL := "SELECT (SELECT MAX(order_id) FROM orders WHERE order_ts = TIMESTAMP '2026-01-01 00:00:00Z') AS max_id FROM orders"
	eng.OpenDocument("file:///cost_unfiltered.sql", costUnfilteredSQL, 1, &analysis.DocumentConfig{Store: store, Options: opts})
	costUnfiltered, err := eng.DocumentCost(t.Context(), "file:///cost_unfiltered.sql")
	require.NoError(t, err)
	require.Len(t, costUnfiltered.Statements, 1)
	assert.True(t, costUnfiltered.Statements[0].PartitionFiltered)

	diagsUnfiltered, err := eng.Diagnostics(t.Context(), "file:///cost_unfiltered.sql")
	require.NoError(t, err)
	require.Len(t, diagsUnfiltered, 1)
	assert.Equal(t, analysis.DiagCodeRequirePartitionFilter, diagsUnfiltered[0].Code)

	costPureUnfilteredSQL := "SELECT order_id FROM orders"
	eng.OpenDocument("file:///cost_pure_unfiltered.sql", costPureUnfilteredSQL, 1, &analysis.DocumentConfig{Store: store, Options: opts})
	costPureUnfiltered, err := eng.DocumentCost(t.Context(), "file:///cost_pure_unfiltered.sql")
	require.NoError(t, err)
	require.Len(t, costPureUnfiltered.Statements, 1)
	assert.False(t, costPureUnfiltered.Statements[0].PartitionFiltered)

	diagsPureUnfiltered, err := eng.Diagnostics(t.Context(), "file:///cost_pure_unfiltered.sql")
	require.NoError(t, err)
	require.Len(t, diagsPureUnfiltered, 1)
	assert.Equal(t, analysis.DiagCodeRequirePartitionFilter, diagsPureUnfiltered[0].Code)

	// Defensive !HasResolvedSpan fallback: single-scan FlatResolved without resolved span still resolves via FlatAST scope refs.
	defensiveSQL := "SELECT order_id FROM orders"
	defTokens, defMask := syntax.ScanWithFlags(defensiveSQL)
	flatAST, fErr := wasm.WithLockErr(func() (*sqlir.FlatAST, error) {
		pOut, parseErr := googlesql.ParseStatement(defensiveSQL, po)
		if parseErr != nil {
			return nil, parseErr
		}
		astStmt, stmtErr := pOut.Statement()
		if stmtErr != nil {
			return nil, stmtErr
		}

		return sqlir.ExtractFlatASTLocked(defensiveSQL, astStmt, defTokens, defMask)
	})
	require.NoError(t, fErr)

	var astSpans []sqlir.FallbackTableSpan
	for _, ref := range flatAST.Scope().TableRefs() {
		astSpans = append(astSpans, sqlir.FallbackTableSpan{
			Name:  strings.ToLower(strings.Join(ref.Parts, ".")),
			Start: ref.Start,
			End:   ref.End,
		})
	}

	frNoSpan := &sqlir.FlatResolved{
		SQL: defensiveSQL,
		TableScans: []sqlir.TableScanInfo{
			{
				ScanID:            1,
				FullName:          "proj.ds.orders",
				Meta:              ordersMeta,
				PartitionRequired: true,
				PartitionField:    "order_ts",
				HasResolvedSpan:   false,
				Start:             0,
				End:               uint32(len(defensiveSQL)),
			},
		},
	}
	sqlir.ResolveFallbackTableSpans(frNoSpan, astSpans)
	fallbackIssues := rules.EvalBQPerf(frNoSpan, true, false, false)
	require.Len(t, fallbackIssues, 1)
	assert.Equal(t, bqconfig.RuleCodeBQP001, fallbackIssues[0].Code)
	assert.Equal(t, "orders", defensiveSQL[fallbackIssues[0].Span.Start:fallbackIssues[0].Span.End])
}

func TestEngineCanonicalCodesAndDiagnosticMetadata(t *testing.T) {
	t.Parallel()

	eng := newLintTestEngine(t)
	ctx := t.Context()

	src := "SELECT kind FROM telemetry\n"
	uri := "file:///meta.sql"
	eng.OpenDocument(uri, src, 1, nil)

	diags, err := eng.Diagnostics(ctx, uri)
	require.NoError(t, err)
	require.Len(t, diags, 2)

	assert.Equal(t, "BQP002", diags[0].Code)
	assert.Equal(t, bqconfig.SlugMissingPartitionFilter, diags[0].Slug)
	assert.NotEmpty(t, diags[0].DocURL)
	require.NotNil(t, diags[0].NoqaEdit)
	assert.Contains(t, diags[0].NoqaEdit.NewText, "BQP002")

	assert.Equal(t, "BQP003", diags[1].Code)
	assert.Equal(t, bqconfig.SlugClusteringFilter, diags[1].Slug)
	assert.NotEmpty(t, diags[1].DocURL)
	require.NotNil(t, diags[1].NoqaEdit)
	assert.Contains(t, diags[1].NoqaEdit.NewText, "BQP003")

	// Applying NoqaEdit sequentially suppresses both diagnostics cleanly.
	ed1 := diags[0].NoqaEdit
	step1 := src[:ed1.Start] + ed1.NewText + src[ed1.End:]
	require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{Text: step1}}))
	diags1, err := eng.Diagnostics(ctx, uri)
	require.NoError(t, err)
	require.Len(t, diags1, 1)
	assert.Equal(t, "BQP003", diags1[0].Code)
	require.NotNil(t, diags1[0].NoqaEdit)

	ed2 := diags1[0].NoqaEdit
	step2 := step1[:ed2.Start] + ed2.NewText + step1[ed2.End:]
	require.NoError(t, eng.ChangeDocument(uri, 3, []syntax.TextChange{{Text: step2}}))
	diags2, err := eng.Diagnostics(ctx, uri)
	require.NoError(t, err)
	assert.Empty(t, diags2)
}

func TestEngineNoqaAndBqlintSuppression(t *testing.T) {
	t.Parallel()

	eng := newLintTestEngine(t)
	ctx := t.Context()

	t.Run("inline noqa canonical code and legacy slug", func(t *testing.T) {
		t.Parallel()
		uri := "file:///noqa_legacy.sql"
		eng.OpenDocument(uri, "SELECT kind FROM telemetry -- noqa: missing_partition_filter, BQP003\n", 1, nil)
		diags, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.Empty(t, diags)
	})

	t.Run("jinja comment noqa suppresses BQP003", func(t *testing.T) {
		t.Parallel()
		uri := "file:///noqa_jinja.sql.j2"
		sql := "SELECT plan FROM accounts WHERE plan = 'PRO' {# noqa: BQP003 #}\n"
		eng.OpenDocument(uri, sql, 1, nil)
		diags, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.Empty(t, diags)
	})

	t.Run("bqlint ignore-next-line suppresses BQP002", func(t *testing.T) {
		t.Parallel()
		uri := "file:///bqlint_next.sql"
		sql := "-- bqlint: ignore-next-line BQP002\nSELECT order_id FROM orders\n"
		eng.OpenDocument(uri, sql, 1, nil)
		diags, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.Empty(t, diags)
	})

	t.Run("bqlint skip suppresses lint rules while keeping syntax and semantic", func(t *testing.T) {
		t.Parallel()
		uri := "file:///bqlint_skip.sql"
		sql := "-- bqlint: skip\nSELECT order_id FROM orders;\nSELECT bad_col FROM orders;\n"
		eng.OpenDocument(uri, sql, 1, nil)
		diags, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		require.Len(t, diags, 1)
		assert.Equal(t, analysis.DiagCodeSemantic, diags[0].Code)
		assert.Equal(t, analysis.SeverityError, diags[0].Severity)
	})
}

func TestEngineLintConfigAndFiveLevelPrecedence(t *testing.T) {
	t.Parallel()

	eng := newLintTestEngine(t)
	ctx := t.Context()

	t.Run("lint enabled false disables lint rules but keeps semantic errors", func(t *testing.T) {
		t.Parallel()
		loaded := &bqconfig.LoadedConfig{
			Lint: &bqconfig.LintOptions{
				Enabled: false,
				Select:  []string{"DEFAULT"},
			},
			LintDefined: bqconfig.LintDefinedFields{
				Enabled: true,
			},
		}
		uri := "file:///lint_disabled.sql"
		eng.OpenDocument(uri, "SELECT order_id FROM orders;\nSELECT bad_col FROM orders;\n", 1, &analysis.DocumentConfig{
			LoadedConfig: loaded,
		})
		diags, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		require.Len(t, diags, 1)
		assert.Equal(t, analysis.DiagCodeSemantic, diags[0].Code)
	})

	t.Run("5-level precedence and per_file_ignores", func(t *testing.T) {
		t.Parallel()
		loaded := &bqconfig.LoadedConfig{
			BaseDir: "/repo",
			LSP: &bqconfig.LSPOptions{
				DefaultProject:                 "proj",
				DefaultDataset:                 "ds",
				BigQueryAPIEnabled:             false,
				DiagnosticsEnabled:             true,
				MissingPartitionFilterSeverity: bqconfig.SeverityInfo,
				ClusteringFilterSeverity:       bqconfig.SeverityError,
			},
			LSPDefined: bqconfig.LSPDefinedFields{
				MissingPartitionFilterSeverity: true,
				ClusteringFilterSeverity:       true,
			},
			Lint: &bqconfig.LintOptions{
				Enabled: true,
				Select:  []string{"DEFAULT"},
				Severity: map[string]bqconfig.Severity{
					"BQP003": bqconfig.SeverityHint, // overrides legacy [lsp].clustering_filter_severity
				},
				PerFileIgnores: map[string][]string{
					"tests/**/*.sql": {"BQP002"},
				},
			},
			LintDefined: bqconfig.LintDefinedFields{
				Enabled:  true,
				Select:   true,
				Severity: true,
			},
		}
		clientLSP := &bqconfig.LSPOptions{
			MissingPartitionFilterSeverity: bqconfig.SeverityError, // overridden by FileLSP info
		}
		clientLSPDef := bqconfig.LSPDefinedFields{MissingPartitionFilterSeverity: true}

		modelsURI := "file:///repo/models/bar.sql"
		eng.OpenDocument(modelsURI, "SELECT kind FROM telemetry", 1, &analysis.DocumentConfig{
			LoadedConfig:     loaded,
			ClientLSP:        clientLSP,
			ClientLSPDefined: clientLSPDef,
		})
		diagsModel, err := eng.Diagnostics(ctx, modelsURI)
		require.NoError(t, err)
		require.Len(t, diagsModel, 2)
		assert.Equal(t, "BQP002", diagsModel[0].Code)
		assert.Equal(t, analysis.SeverityInformation, diagsModel[0].Severity)
		assert.Equal(t, "BQP003", diagsModel[1].Code)
		assert.Equal(t, analysis.SeverityHint, diagsModel[1].Severity)

		testsURI := "file:///repo/tests/foo.sql"
		eng.OpenDocument(testsURI, "SELECT kind FROM telemetry", 1, &analysis.DocumentConfig{
			LoadedConfig:     loaded,
			ClientLSP:        clientLSP,
			ClientLSPDefined: clientLSPDef,
		})
		diagsTest, err := eng.Diagnostics(ctx, testsURI)
		require.NoError(t, err)
		require.Len(t, diagsTest, 1)
		assert.Equal(t, "BQP003", diagsTest[0].Code)
		assert.Equal(t, analysis.SeverityHint, diagsTest[0].Severity)
	})

	t.Run("lint select and ignore filter rules", func(t *testing.T) {
		t.Parallel()
		loaded := &bqconfig.LoadedConfig{
			Lint: &bqconfig.LintOptions{
				Enabled:      true,
				Select:       []string{"BQP002", "BQP003"},
				ExtendIgnore: []string{"BQP003"},
			},
			LintDefined: bqconfig.LintDefinedFields{
				Enabled:      true,
				Select:       true,
				ExtendIgnore: true,
			},
		}
		uri := "file:///lint_select_ignore.sql"
		eng.OpenDocument(uri, "SELECT kind FROM telemetry", 1, &analysis.DocumentConfig{
			LoadedConfig: loaded,
		})
		diags, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		require.Len(t, diags, 1)
		assert.Equal(t, "BQP002", diags[0].Code)
	})
}

func TestEngineDMLTargetPathUnresolvedRefParity(t *testing.T) {
	t.Parallel()

	eng := newLintTestEngine(t)
	ctx := t.Context()

	script := strings.Join([]string{
		"BEGIN",
		"  SELECT id FROM missing_tbl;",
		"  INSERT INTO missing_tbl (id) VALUES (1);",
		"  UPDATE missing_tbl SET id = 2 WHERE TRUE;",
		"  DELETE FROM missing_tbl WHERE id = 2;",
		"  MERGE INTO missing_tbl t USING orgs s ON t.id = s.org_id WHEN NOT MATCHED THEN INSERT (id) VALUES (s.org_id);",
		"  TRUNCATE TABLE missing_tbl;",
		"  SELECT bad_col FROM orders WHERE order_ts >= TIMESTAMP '2026-01-01';",
		"END;",
	}, "\n")

	uri := "file:///dml_unresolved.sql"
	eng.OpenDocument(uri, script, 1, nil)

	refs, err := eng.UnresolvedTableRefs(uri)
	require.NoError(t, err)
	require.Len(t, refs, 1)
	assert.Equal(t, "missing_tbl", refs[0].Table)

	diags, err := eng.Diagnostics(ctx, uri)
	require.NoError(t, err)
	require.Len(t, diags, 1)
	assert.Equal(t, analysis.DiagCodeSemantic, diags[0].Code)
	assert.Equal(t, 7, diags[0].Range.Start.Line)
	assert.Contains(t, diags[0].Message, "Unrecognized name: bad_col")
}

func TestEngineDiagnosticsDeepClone(t *testing.T) {
	t.Parallel()

	eng := newLintTestEngine(t)
	ctx := t.Context()

	uri := "file:///deep_clone.sql"
	eng.OpenDocument(uri, "SELECT kind FROM telemetry\n", 1, nil)

	diags1, err := eng.Diagnostics(ctx, uri)
	require.NoError(t, err)
	require.Len(t, diags1, 2)
	require.NotNil(t, diags1[0].NoqaEdit)

	origNewText := diags1[0].NoqaEdit.NewText
	origStart := diags1[0].NoqaEdit.Start
	origEnd := diags1[0].NoqaEdit.End

	diags1[0].Code = "MUTATED_CODE"
	diags1[0].NoqaEdit.NewText = "MUTATED_NOQA"
	diags1[0].NoqaEdit.Start = 99999
	diags1[0].NoqaEdit.End = 99999
	if len(diags1[0].Tags) > 0 {
		diags1[0].Tags[0] = 99
	}
	if len(diags1[0].Fixes) > 0 {
		diags1[0].Fixes[0].Description = "MUTATED_FIX"
		if len(diags1[0].Fixes[0].Edits) > 0 {
			diags1[0].Fixes[0].Edits[0].NewText = "MUTATED_EDIT"
		}
	}

	diags2, err := eng.Diagnostics(ctx, uri)
	require.NoError(t, err)
	require.Len(t, diags2, 2)
	assert.Equal(t, "BQP002", diags2[0].Code)
	require.NotNil(t, diags2[0].NoqaEdit)
	assert.Equal(t, origNewText, diags2[0].NoqaEdit.NewText)
	assert.Equal(t, origStart, diags2[0].NoqaEdit.Start)
	assert.Equal(t, origEnd, diags2[0].NoqaEdit.End)
	assert.NotSame(t, diags1[0].NoqaEdit, diags2[0].NoqaEdit)
}

func TestEngineDefaultOptsAndClientLSPPrecedence(t *testing.T) {
	t.Parallel()

	newStore := func(t *testing.T) *catalog.Store {
		t.Helper()
		storeOpts := bqconfig.DefaultLSPOptions()
		storeOpts.DefaultProject = "proj"
		storeOpts.DefaultDataset = "ds"
		storeOpts.BigQueryAPIEnabled = false

		store, err := catalog.NewStore(storeOpts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		store.PutTable(&catalog.TableMeta{
			Ref:                    catalog.TableRef{Project: "proj", Dataset: "ds", Table: "req_orders"},
			Type:                   catalog.TableTypeTable,
			RequirePartitionFilter: true,
			TimePartitioning: &catalog.TimePartitioning{
				Type:  "DAY",
				Field: "order_ts",
			},
			Schema: []catalog.ColumnMeta{
				{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
				{Name: "order_ts", Type: "TIMESTAMP", Mode: catalog.ModeRequired},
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
					},
				},
			},
		})

		sizedBytes := catalog.FlexInt64(10 << 30)
		store.PutTable(&catalog.TableMeta{
			Ref:      catalog.TableRef{Project: "proj", Dataset: "ds", Table: "sized_orders"},
			Type:     catalog.TableTypeTable,
			NumBytes: &sizedBytes,
			TimePartitioning: &catalog.TimePartitioning{
				Type:  "DAY",
				Field: "order_ts",
			},
			Schema: []catalog.ColumnMeta{
				{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
				{Name: "order_ts", Type: "TIMESTAMP", Mode: catalog.ModeRequired},
			},
		})

		return store
	}

	ctx := t.Context()

	t.Run("ClientLSP overrides Engine defaultOpts when LoadedConfig and Options are nil", func(t *testing.T) {
		t.Parallel()
		store := newStore(t)

		warningOpts := bqconfig.DefaultLSPOptions()
		warningOpts.DefaultProject = "proj"
		warningOpts.DefaultDataset = "ds"
		warningOpts.BigQueryAPIEnabled = false
		warningOpts.RequirePartitionFilterSeverity = bqconfig.SeverityWarning
		warningOpts.MissingPartitionFilterSeverity = bqconfig.SeverityWarning
		warningOpts.ClusteringFilterSeverity = bqconfig.SeverityWarning

		eng, err := analysis.NewEngine(store, warningOpts)
		require.NoError(t, err)

		clientLSP := &bqconfig.LSPOptions{
			RequirePartitionFilterSeverity: bqconfig.SeverityError,
			MissingPartitionFilterSeverity: bqconfig.SeverityError,
		}
		clientLSPDef := bqconfig.LSPDefinedFields{
			RequirePartitionFilterSeverity: true,
			MissingPartitionFilterSeverity: true,
		}

		reqURI := "file:///client_override_req.sql"
		eng.OpenDocument(reqURI, "SELECT order_id FROM req_orders", 1, &analysis.DocumentConfig{
			ClientLSP:        clientLSP,
			ClientLSPDefined: clientLSPDef,
		})
		reqDiags, err := eng.Diagnostics(ctx, reqURI)
		require.NoError(t, err)
		require.Len(t, reqDiags, 1)
		assert.Equal(t, analysis.DiagCodeRequirePartitionFilter, reqDiags[0].Code)
		assert.Equal(t, analysis.SeverityError, reqDiags[0].Severity)

		telURI := "file:///client_override_tel.sql"
		eng.OpenDocument(telURI, "SELECT kind FROM telemetry", 1, &analysis.DocumentConfig{
			ClientLSP:        clientLSP,
			ClientLSPDefined: clientLSPDef,
		})
		telDiags, err := eng.Diagnostics(ctx, telURI)
		require.NoError(t, err)
		require.Len(t, telDiags, 2)
		assert.Equal(t, analysis.DiagCodeMissingPartitionFilter, telDiags[0].Code)
		assert.Equal(t, analysis.SeverityError, telDiags[0].Severity)
		assert.Equal(t, analysis.DiagCodeClusteringFilter, telDiags[1].Code)
		assert.Equal(t, analysis.SeverityWarning, telDiags[1].Severity)
	})

	t.Run("Engine defaultOpts applies over rule defaults when LoadedConfig Options and ClientLSP are nil", func(t *testing.T) {
		t.Parallel()
		store := newStore(t)

		errorOpts := bqconfig.DefaultLSPOptions()
		errorOpts.DefaultProject = "proj"
		errorOpts.DefaultDataset = "ds"
		errorOpts.BigQueryAPIEnabled = false
		errorOpts.RequirePartitionFilterSeverity = bqconfig.SeverityError
		errorOpts.MissingPartitionFilterSeverity = bqconfig.SeverityError
		errorOpts.ClusteringFilterSeverity = bqconfig.SeverityError

		eng, err := analysis.NewEngine(store, errorOpts)
		require.NoError(t, err)

		reqURI := "file:///default_opts_nil.sql"
		eng.OpenDocument(reqURI, "SELECT order_id FROM req_orders", 1, nil)
		reqDiags, err := eng.Diagnostics(ctx, reqURI)
		require.NoError(t, err)
		require.Len(t, reqDiags, 1)
		assert.Equal(t, analysis.DiagCodeRequirePartitionFilter, reqDiags[0].Code)
		assert.Equal(t, analysis.SeverityError, reqDiags[0].Severity)

		telURI := "file:///default_opts_empty_cfg.sql"
		eng.OpenDocument(telURI, "SELECT kind FROM telemetry", 1, &analysis.DocumentConfig{})
		telDiags, err := eng.Diagnostics(ctx, telURI)
		require.NoError(t, err)
		require.Len(t, telDiags, 2)
		assert.Equal(t, analysis.DiagCodeMissingPartitionFilter, telDiags[0].Code)
		assert.Equal(t, analysis.SeverityError, telDiags[0].Severity)
		assert.Equal(t, analysis.DiagCodeClusteringFilter, telDiags[1].Code)
		assert.Equal(t, analysis.SeverityError, telDiags[1].Severity)
	})

	t.Run("Explicit DocumentConfig.Options still overrides ClientLSP when LoadedConfig is nil", func(t *testing.T) {
		t.Parallel()
		store := newStore(t)

		warningOpts := bqconfig.DefaultLSPOptions()
		warningOpts.DefaultProject = "proj"
		warningOpts.DefaultDataset = "ds"
		warningOpts.BigQueryAPIEnabled = false

		eng, err := analysis.NewEngine(store, warningOpts)
		require.NoError(t, err)

		explicitOpts := bqconfig.DefaultLSPOptions()
		explicitOpts.DefaultProject = "proj"
		explicitOpts.DefaultDataset = "ds"
		explicitOpts.BigQueryAPIEnabled = false
		explicitOpts.MissingPartitionFilterSeverity = bqconfig.SeverityInfo
		explicitOpts.ClusteringFilterSeverity = bqconfig.SeverityInfo

		clientLSP := &bqconfig.LSPOptions{
			MissingPartitionFilterSeverity: bqconfig.SeverityError,
			ClusteringFilterSeverity:       bqconfig.SeverityError,
		}
		clientLSPDef := bqconfig.LSPDefinedFields{
			MissingPartitionFilterSeverity: true,
			ClusteringFilterSeverity:       true,
		}

		uri := "file:///explicit_opts_override.sql"
		eng.OpenDocument(uri, "SELECT kind FROM telemetry", 1, &analysis.DocumentConfig{
			Options:          explicitOpts,
			ClientLSP:        clientLSP,
			ClientLSPDefined: clientLSPDef,
		})
		diags, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		require.Len(t, diags, 2)
		assert.Equal(t, analysis.SeverityInformation, diags[0].Severity)
		assert.Equal(t, analysis.SeverityInformation, diags[1].Severity)
	})

	t.Run("LoadedConfig without lsp section preserves Engine defaultOpts", func(t *testing.T) {
		t.Parallel()
		store := newStore(t)

		errorOpts := bqconfig.DefaultLSPOptions()
		errorOpts.DefaultProject = "proj"
		errorOpts.DefaultDataset = "ds"
		errorOpts.BigQueryAPIEnabled = false
		errorOpts.RequirePartitionFilterSeverity = bqconfig.SeverityError
		errorOpts.MissingPartitionFilterSeverity = bqconfig.SeverityError
		errorOpts.ClusteringFilterSeverity = bqconfig.SeverityError

		eng, err := analysis.NewEngine(store, errorOpts)
		require.NoError(t, err)

		dir := t.TempDir()
		lintOnlyPath := filepath.Join(dir, bqconfig.LegacyFileName)
		require.NoError(t, os.WriteFile(lintOnlyPath, []byte("[lint]\nenabled = true\n"), 0o600))
		loader, err := bqconfig.NewLoader(lintOnlyPath)
		require.NoError(t, err)
		sqlPath := filepath.Join(dir, "query.sql")
		lintOnlyCfg, err := loader.ConfigFor(sqlPath, false)
		require.NoError(t, err)
		require.False(t, lintOnlyCfg.LSPDefined.Any())

		// Without [lsp] or ClientLSP, Engine defaultOpts (SeverityError) applies.
		reqURI := "file://" + filepath.ToSlash(filepath.Join(dir, "req.sql"))
		eng.OpenDocument(reqURI, "SELECT order_id FROM req_orders", 1, &analysis.DocumentConfig{
			FilePath:     sqlPath,
			LoadedConfig: lintOnlyCfg,
		})
		reqDiags, err := eng.Diagnostics(ctx, reqURI)
		require.NoError(t, err)
		require.Len(t, reqDiags, 1)
		assert.Equal(t, analysis.DiagCodeRequirePartitionFilter, reqDiags[0].Code)
		assert.Equal(t, analysis.SeverityError, reqDiags[0].Severity)

		telURI := "file://" + filepath.ToSlash(filepath.Join(dir, "tel.sql"))
		eng.OpenDocument(telURI, "SELECT kind FROM telemetry", 1, &analysis.DocumentConfig{
			FilePath:     sqlPath,
			LoadedConfig: lintOnlyCfg,
		})
		telDiags, err := eng.Diagnostics(ctx, telURI)
		require.NoError(t, err)
		require.Len(t, telDiags, 2)
		assert.Equal(t, analysis.DiagCodeMissingPartitionFilter, telDiags[0].Code)
		assert.Equal(t, analysis.SeverityError, telDiags[0].Severity)
		assert.Equal(t, analysis.DiagCodeClusteringFilter, telDiags[1].Code)
		assert.Equal(t, analysis.SeverityError, telDiags[1].Severity)

		// ClientLSP overrides Engine defaultOpts when LoadedConfig has no [lsp] section.
		clientLSP := &bqconfig.LSPOptions{
			MissingPartitionFilterSeverity: bqconfig.SeverityHint,
		}
		clientLSPDef := bqconfig.LSPDefinedFields{
			MissingPartitionFilterSeverity: true,
		}
		require.NoError(t, eng.UpdateDocumentConfig(telURI, &analysis.DocumentConfig{
			FilePath:         sqlPath,
			LoadedConfig:     lintOnlyCfg,
			ClientLSP:        clientLSP,
			ClientLSPDefined: clientLSPDef,
		}))
		clientDiags, err := eng.Diagnostics(ctx, telURI)
		require.NoError(t, err)
		require.Len(t, clientDiags, 2)
		assert.Equal(t, analysis.DiagCodeMissingPartitionFilter, clientDiags[0].Code)
		assert.Equal(t, analysis.SeverityHint, clientDiags[0].Severity)
		assert.Equal(t, analysis.DiagCodeClusteringFilter, clientDiags[1].Code)
		assert.Equal(t, analysis.SeverityError, clientDiags[1].Severity)

		// Explicit [lsp] in .bqfmt.toml overrides both ClientLSP and Engine defaultOpts.
		lspOverridePath := filepath.Join(dir, "override.toml")
		require.NoError(t, os.WriteFile(lspOverridePath, []byte(
			"[lint]\nenabled = true\n\n[lsp]\nmissing_partition_filter_severity = \"info\"\n",
		), 0o600))
		overrideLoader, err := bqconfig.NewLoader(lspOverridePath)
		require.NoError(t, err)
		withLSPCfg, err := overrideLoader.ConfigFor(sqlPath, false)
		require.NoError(t, err)
		require.True(t, withLSPCfg.LSPDefined.MissingPartitionFilterSeverity)

		require.NoError(t, eng.UpdateDocumentConfig(telURI, &analysis.DocumentConfig{
			FilePath:         sqlPath,
			LoadedConfig:     withLSPCfg,
			ClientLSP:        clientLSP,
			ClientLSPDefined: clientLSPDef,
		}))
		fileDiags, err := eng.Diagnostics(ctx, telURI)
		require.NoError(t, err)
		require.Len(t, fileDiags, 2)
		assert.Equal(t, analysis.DiagCodeMissingPartitionFilter, fileDiags[0].Code)
		assert.Equal(t, analysis.SeverityInformation, fileDiags[0].Severity)
		assert.Equal(t, analysis.DiagCodeClusteringFilter, fileDiags[1].Code)
		assert.Equal(t, analysis.SeverityError, fileDiags[1].Severity)
	})

	t.Run("ClientLSP DiagnosticsEnabled overrides Engine defaultOpts when Options is nil", func(t *testing.T) {
		t.Parallel()
		store := newStore(t)

		enabledOpts := bqconfig.DefaultLSPOptions()
		enabledOpts.DefaultProject = "proj"
		enabledOpts.DefaultDataset = "ds"
		enabledOpts.BigQueryAPIEnabled = false
		enabledOpts.DiagnosticsEnabled = true

		engEnabled, err := analysis.NewEngine(store, enabledOpts)
		require.NoError(t, err)

		uriDisable := "file:///client_diag_disable.sql"
		engEnabled.OpenDocument(uriDisable, "SELECT kind FROM telemetry", 1, &analysis.DocumentConfig{
			ClientLSP: &bqconfig.LSPOptions{
				DiagnosticsEnabled: false,
			},
			ClientLSPDefined: bqconfig.LSPDefinedFields{
				DiagnosticsEnabled: true,
			},
		})
		disabledDiags, err := engEnabled.Diagnostics(ctx, uriDisable)
		require.NoError(t, err)
		assert.Empty(t, disabledDiags)

		// Clearing ClientLSP restores Engine defaultOpts.DiagnosticsEnabled = true.
		require.NoError(t, engEnabled.UpdateDocumentConfig(uriDisable, &analysis.DocumentConfig{}))
		restoredDiags, err := engEnabled.Diagnostics(ctx, uriDisable)
		require.NoError(t, err)
		require.Len(t, restoredDiags, 2)

		// Conversely, Engine defaultOpts.DiagnosticsEnabled=false is overridden by ClientLSP=true.
		disabledOpts := bqconfig.DefaultLSPOptions()
		disabledOpts.DefaultProject = "proj"
		disabledOpts.DefaultDataset = "ds"
		disabledOpts.BigQueryAPIEnabled = false
		disabledOpts.DiagnosticsEnabled = false

		engDisabled, err := analysis.NewEngine(store, disabledOpts)
		require.NoError(t, err)

		uriEnable := "file:///client_diag_enable.sql"
		engDisabled.OpenDocument(uriEnable, "SELECT kind FROM telemetry", 1, &analysis.DocumentConfig{
			ClientLSP: &bqconfig.LSPOptions{
				DiagnosticsEnabled: true,
			},
			ClientLSPDefined: bqconfig.LSPDefinedFields{
				DiagnosticsEnabled: true,
			},
		})
		enabledDiags, err := engDisabled.Diagnostics(ctx, uriEnable)
		require.NoError(t, err)
		require.Len(t, enabledDiags, 2)
		assert.Equal(t, analysis.DiagCodeMissingPartitionFilter, enabledDiags[0].Code)
		assert.Equal(t, analysis.DiagCodeClusteringFilter, enabledDiags[1].Code)
	})

	t.Run("ClientLSP cost and default project dataset override Engine defaultOpts when Options is nil", func(t *testing.T) {
		t.Parallel()
		store := newStore(t)

		baseOpts := bqconfig.DefaultLSPOptions()
		baseOpts.DefaultProject = "other_proj"
		baseOpts.DefaultDataset = "other_ds"
		baseOpts.BigQueryAPIEnabled = false
		baseOpts.CostEstimationEnabled = true
		baseOpts.CostDiagnosticSeverity = bqconfig.SeverityWarning
		baseOpts.CostWarningThresholdBytes = 1 << 30 // 1 GiB

		eng, err := analysis.NewEngine(store, baseOpts)
		require.NoError(t, err)

		sql := "SELECT order_id FROM sized_orders WHERE order_ts >= TIMESTAMP '2026-01-01 00:00:00Z'"
		uri := "file:///client_cost_override.sql"
		eng.OpenDocument(uri, sql, 1, &analysis.DocumentConfig{
			ClientLSP: &bqconfig.LSPOptions{
				DefaultProject:         "proj",
				DefaultDataset:         "ds",
				CostDiagnosticSeverity: bqconfig.SeverityError,
			},
			ClientLSPDefined: bqconfig.LSPDefinedFields{
				DefaultProject:         true,
				DefaultDataset:         true,
				CostDiagnosticSeverity: true,
			},
		})

		diags, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		require.Len(t, diags, 1)
		assert.Equal(t, analysis.DiagCodeEstimatedCost, diags[0].Code)
		assert.Equal(t, analysis.SeverityError, diags[0].Severity)

		// Raising CostWarningThresholdBytes via ClientLSP above 10 GiB suppresses estimated_cost.
		require.NoError(t, eng.UpdateDocumentConfig(uri, &analysis.DocumentConfig{
			ClientLSP: &bqconfig.LSPOptions{
				DefaultProject:            "proj",
				DefaultDataset:            "ds",
				CostDiagnosticSeverity:    bqconfig.SeverityError,
				CostWarningThresholdBytes: 20 << 30,
			},
			ClientLSPDefined: bqconfig.LSPDefinedFields{
				DefaultProject:            true,
				DefaultDataset:            true,
				CostDiagnosticSeverity:    true,
				CostWarningThresholdBytes: true,
			},
		}))
		suppressedDiags, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.Empty(t, suppressedDiags)
	})
}

func TestIsTempScopeAndReplayAcrossEdits(t *testing.T) {
	t.Parallel()

	eng := newLintTestEngine(t)
	ctx := t.Context()

	t.Run("CREATE TEMP TABLE preserves IsTemp=true across didChange cache replay", func(t *testing.T) {
		t.Parallel()

		line2 := "SELECT * FROM tmp_orders;" //nolint:unqueryvet // SQL test fixture
		sql := strings.Join([]string{
			"CREATE TEMP TABLE tmp_orders AS SELECT order_id FROM orders WHERE order_ts >= TIMESTAMP '2026-01-01';",
			line2,
		}, "\n")
		uri := "file:///istemp_replay_temp.sql"
		eng.OpenDocument(uri, sql, 1, nil)

		diags1, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.NotContains(t, diagCodes(diags1), "BQP004")

		// Edit line 2 so statement 1 hits resolvedCache and replays temp table metadata.
		require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{
			Range: &syntax.Range{
				Start: syntax.Position{Line: 1, Character: len(line2)},
				End:   syntax.Position{Line: 1, Character: len(line2)},
			},
			Text: " -- replay",
		}}))

		diags2, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.NotContains(t, diagCodes(diags2), "BQP004")
	})

	t.Run("persistent CREATE TABLE is not marked IsTemp and emits BQP004 on open and replay", func(t *testing.T) {
		t.Parallel()

		line2 := "SELECT * FROM proj.ds.perm_tbl;" //nolint:unqueryvet // SQL test fixture
		sql := strings.Join([]string{
			"CREATE TABLE proj.ds.perm_tbl (id INT64, txt STRING);",
			line2,
		}, "\n")
		uri := "file:///istemp_replay_perm.sql"
		eng.OpenDocument(uri, sql, 1, nil)

		diags1, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.Contains(t, diagCodes(diags1), "BQP004")

		require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{
			Range: &syntax.Range{
				Start: syntax.Position{Line: 1, Character: len(line2)},
				End:   syntax.Position{Line: 1, Character: len(line2)},
			},
			Text: " -- replay",
		}}))

		diags2, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.Contains(t, diagCodes(diags2), "BQP004")
	})

	t.Run("CREATE TABLE then CREATE OR REPLACE TABLE updates overlay schema on open and replay", func(t *testing.T) {
		t.Parallel()

		lastLine := "SELECT * FROM ds.mut_tbl;" //nolint:unqueryvet // SQL test fixture
		sql := strings.Join([]string{
			"CREATE TABLE ds.mut_tbl (a INT64);",
			"SELECT a FROM ds.mut_tbl;",
			"CREATE OR REPLACE TABLE ds.mut_tbl (a INT64, b STRING);",
			"SELECT b FROM ds.mut_tbl;",
			lastLine,
		}, "\n")
		uri := "file:///create_or_replace_perm.sql"
		eng.OpenDocument(uri, sql, 1, nil)

		diags1, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.NotContains(t, diagCodes(diags1), analysis.DiagCodeSemantic)
		assert.Contains(t, diagCodes(diags1), "BQP004")

		require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{
			Range: &syntax.Range{
				Start: syntax.Position{Line: 4, Character: len(lastLine)},
				End:   syntax.Position{Line: 4, Character: len(lastLine)},
			},
			Text: " -- replay",
		}}))

		diags2, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.NotContains(t, diagCodes(diags2), analysis.DiagCodeSemantic)
		assert.Contains(t, diagCodes(diags2), "BQP004")
	})

	t.Run("CREATE TEMP TABLE then CREATE OR REPLACE TEMP TABLE updates overlay schema and exempts BQP004 on open and replay", func(t *testing.T) {
		t.Parallel()

		lastLine := "SELECT * FROM tmp_mut;" //nolint:unqueryvet // SQL test fixture
		sql := strings.Join([]string{
			"CREATE TEMP TABLE tmp_mut (a INT64);",
			"SELECT a FROM tmp_mut;",
			"CREATE OR REPLACE TEMP TABLE tmp_mut (a INT64, b STRING);",
			"SELECT b FROM tmp_mut;",
			lastLine,
		}, "\n")
		uri := "file:///create_or_replace_temp.sql"
		eng.OpenDocument(uri, sql, 1, nil)

		diags1, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.NotContains(t, diagCodes(diags1), analysis.DiagCodeSemantic)
		assert.NotContains(t, diagCodes(diags1), "BQP004")

		require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{
			Range: &syntax.Range{
				Start: syntax.Position{Line: 4, Character: len(lastLine)},
				End:   syntax.Position{Line: 4, Character: len(lastLine)},
			},
			Text: " -- replay",
		}}))

		diags2, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.NotContains(t, diagCodes(diags2), analysis.DiagCodeSemantic)
		assert.NotContains(t, diagCodes(diags2), "BQP004")
	})

	t.Run("CREATE TABLE flipped to CREATE TEMP TABLE invalidates overlay digest", func(t *testing.T) {
		t.Parallel()

		line1 := "CREATE TABLE ds.flip_tbl (a INT64);"
		line2 := "SELECT * FROM ds.flip_tbl;" //nolint:unqueryvet // SQL test fixture
		newLine2 := "SELECT * FROM flip_tbl;" //nolint:unqueryvet // SQL test fixture
		sql := strings.Join([]string{
			line1,
			line2,
		}, "\n")
		uri := "file:///flip_istemp.sql"
		eng.OpenDocument(uri, sql, 1, nil)

		diags1, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.NotContains(t, diagCodes(diags1), analysis.DiagCodeSemantic)
		assert.Contains(t, diagCodes(diags1), "BQP004")

		require.NoError(t, eng.ChangeDocument(uri, 2, []syntax.TextChange{{
			Range: &syntax.Range{
				Start: syntax.Position{Line: 0, Character: 0},
				End:   syntax.Position{Line: 0, Character: len(line1)},
			},
			Text: "CREATE TEMP TABLE flip_tbl (a INT64);",
		}}))

		// Update line 2 to reference flip_tbl and verify BQP004 disappears.
		require.NoError(t, eng.ChangeDocument(uri, 3, []syntax.TextChange{{
			Range: &syntax.Range{
				Start: syntax.Position{Line: 1, Character: 0},
				End:   syntax.Position{Line: 1, Character: len(line2)},
			},
			Text: newLine2,
		}}))

		diags2, err := eng.Diagnostics(ctx, uri)
		require.NoError(t, err)
		assert.NotContains(t, diagCodes(diags2), analysis.DiagCodeSemantic)
		assert.NotContains(t, diagCodes(diags2), "BQP004")
	})
}

func TestM12SQLFluffAndMetaDiagnosticsInEngine(t *testing.T) {
	t.Parallel()

	eng := newLintTestEngine(t)
	ctx := t.Context()

	sql := strings.Join([]string{
		"SELECT a.order_id, status FROM orders AS a INNER JOIN orgs AS b ON a.order_id = b.org_id WHERE a.order_ts >= TIMESTAMP '2026-01-01';",
		"SELECT order_id FROM orders WHERE order_ts >= TIMESTAMP '2026-01-01' AND status = NULL;",
		"SELECT 1 AS c FROM orgs AS unused; -- noqa: BQP004",
	}, "\n") + "\n"

	uri := "file:///m12_engine.sql"
	eng.OpenDocument(uri, sql, 1, nil)
	diags, err := eng.Diagnostics(ctx, uri)
	require.NoError(t, err)

	byCode := make(map[string]analysis.Diagnostic)
	for _, d := range diags {
		byCode[d.Code] = d
	}

	require.Contains(t, byCode, "CV05")
	assert.Equal(t, analysis.SeverityError, byCode["CV05"].Severity)

	require.Contains(t, byCode, "RF02")
	require.Len(t, byCode["RF02"].Fixes, 1)
	assert.Equal(t, "a.", byCode["RF02"].Fixes[0].Edits[0].NewText)

	require.Contains(t, byCode, "AL05")
	assert.Contains(t, byCode["AL05"].Tags, linter.TagUnnecessary)

	require.Contains(t, byCode, "BQL001")
	assert.Contains(t, byCode["BQL001"].Tags, linter.TagUnnecessary)
}

func TestEngineLinterWithOffsetSortParity(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	store.PutTable(&catalog.TableMeta{
		Ref:  catalog.TableRef{Project: "proj", Dataset: "ds", Table: "users"},
		Type: catalog.TableTypeTable,
		Schema: []catalog.ColumnMeta{
			{Name: "user_id", Type: "INT64", Mode: catalog.ModeRequired},
		},
	})

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	l, err := linter.New(
		linter.WithDefaultConfig(&bqconfig.LoadedConfig{LSP: opts}),
		linter.WithStore(store),
		linter.WithResolve(bqconfig.ResolveModeTrue),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	sql := "SELECT 1 AS x FROM users AS offset, UNNEST([1, 2]) AS u WITH OFFSET;\n"
	uri := "file:///with_offset_parity.sql"
	eng.OpenDocument(uri, sql, 1, nil)

	engDiags, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)

	lintDiags, err := l.Check(t.Context(), sql, linter.CheckOptions{Filename: "/with_offset_parity.sql"})
	require.NoError(t, err)

	require.Len(t, engDiags, len(lintDiags))
	require.Len(t, engDiags, 4)
	assert.Equal(t, []string{"AL05", "BQC002", "semantic", "AL04"}, diagCodes(engDiags))

	for i := range lintDiags {
		assert.Equal(t, lintDiags[i].Code, engDiags[i].Code, "index %d code mismatch", i)
		assert.Equal(t, lintDiags[i].Range.Start.Line, engDiags[i].Range.Start.Line, "index %d start line mismatch", i)
		assert.Equal(t, lintDiags[i].Range.Start.Character, engDiags[i].Range.Start.Character, "index %d start char mismatch", i)
		assert.Equal(t, lintDiags[i].Range.End.Line, engDiags[i].Range.End.Line, "index %d end line mismatch", i)
		assert.Equal(t, lintDiags[i].Range.End.Character, engDiags[i].Range.End.Character, "index %d end char mismatch", i)
		assert.Equal(t, lintDiags[i].Message, engDiags[i].Message, "index %d message mismatch", i)
	}
}
