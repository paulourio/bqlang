package analysis_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

func TestCostFormattingHelpers(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "0 B", analysis.FormatBytes(0))
	assert.Equal(t, "512 B", analysis.FormatBytes(512))
	assert.Equal(t, "1.00 KiB", analysis.FormatBytes(1024))
	assert.Equal(t, "256.0 MiB", analysis.FormatBytes(256<<20))
	assert.Equal(t, "1.50 GiB", analysis.FormatBytes(3*(1<<29)))
	assert.Equal(t, "2.00 TiB", analysis.FormatBytes(2*analysis.BytesPerTiB))

	assert.Equal(t, "$0.00", analysis.FormatUSD(0))
	assert.Equal(t, "<$0.01", analysis.FormatUSD(0.0007))
	assert.Equal(t, "$0.01", analysis.FormatUSD(0.006))
	assert.Equal(t, "$6.25", analysis.FormatUSD(6.25))

	assert.Equal(t, "€0.00", analysis.FormatCost(0, "€"))
	assert.Equal(t, "<€0.01", analysis.FormatCost(0.0007, "€"))
	assert.Equal(t, "€6.25", analysis.FormatCost(6.25, "€"))
	assert.Equal(t, "R$6.25", analysis.FormatCost(6.25, "R$"))
	assert.Equal(t, "CHF6.25", analysis.FormatCost(6.25, "  CHF  "))
	assert.Equal(t, "$6.25", analysis.FormatCost(6.25, ""))
	assert.Equal(t, "$6.25", analysis.FormatCost(6.25, "€\n"))
	assert.Equal(t, "$6.25", analysis.FormatCost(6.25, "123456789"))

	assert.InDelta(t, 6.25, analysis.EstimateCostUSD(analysis.BytesPerTiB, 6.25), 1e-9)
	assert.InDelta(t, 0.0, analysis.EstimateCostUSD(0, 6.25), 1e-9)

	assert.Equal(t, "42", analysis.FormatRowCount(42))
	assert.Equal(t, "1,000", analysis.FormatRowCount(1000))
	assert.Equal(t, "1,250,000", analysis.FormatRowCount(1250000))
}

func makeSizedTable(tbl string, numRows, numBytes int64, partitioned bool) *catalog.TableMeta {
	rows := catalog.FlexInt64(numRows)
	bytes := catalog.FlexInt64(numBytes)
	meta := &catalog.TableMeta{
		Ref:      catalog.TableRef{Project: "proj", Dataset: "ds", Table: tbl},
		Type:     catalog.TableTypeTable,
		NumRows:  &rows,
		NumBytes: &bytes,
		Schema: []catalog.ColumnMeta{
			{Name: "id", Type: "INT64", Mode: catalog.ModeRequired},
			{Name: "dt", Type: "DATE", Mode: catalog.ModeNullable},
		},
	}
	if partitioned {
		meta.TimePartitioning = &catalog.TimePartitioning{
			Type:  "DAY",
			Field: "dt",
		}
	}
	meta.Normalize(meta.Ref)

	return meta
}

func TestOfflineCostCodeLensDiagnosticsAndHover(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.CostWarningThresholdUSD = 5.0
	opts.CostDiagnosticSeverity = bqconfig.SeverityWarning

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// 1 TiB table => $6.25 full scan (exceeds $5.00 threshold).
	store.PutTable(makeSizedTable("big_events", 5000000, analysis.BytesPerTiB, true))
	// 1 GiB table => <$0.01 full scan.
	store.PutTable(makeSizedTable("small_users", 1000, 1<<30, false))

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	uri := "file:///queries/report.sql"
	sqlText := "SELECT a.id FROM proj.ds.big_events AS a JOIN proj.ds.big_events AS b ON a.id = b.id WHERE a.dt = DATE '2026-01-01';\nSELECT id FROM proj.ds.small_users;\n"
	eng.OpenDocument(uri, sqlText, 1, &analysis.DocumentConfig{Store: store, Options: opts})

	summary, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, summary.Statements, 2)

	// Self-join deduplicates big_events to 1 TiB (not 2 TiB) and detects partition filtering.
	st0 := summary.Statements[0]
	assert.Equal(t, analysis.CostSourceOffline, st0.Source)
	assert.Equal(t, analysis.BytesPerTiB, st0.BytesProcessed)
	assert.InDelta(t, 6.25, st0.EstimatedCostUSD, 1e-6)
	assert.True(t, st0.PartitionFiltered)
	assert.True(t, st0.ExceedsThreshold)
	assert.Contains(t, st0.Label, "⚠ Est. ≤ 1.00 TiB ($6.25, offline, partition-filtered)")

	st1 := summary.Statements[1]
	assert.Equal(t, int64(1<<30), st1.BytesProcessed)
	assert.False(t, st1.ExceedsThreshold)
	assert.Equal(t, "Est. ≤ 1.00 GiB ($0.01, offline)", st1.Label)

	// CodeLens returns one lens per statement.
	lenses, err := eng.CodeLenses(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, lenses, 2)
	assert.Equal(t, 0, lenses[0].Range.Start.Line)
	assert.Equal(t, 1, lenses[1].Range.Start.Line)
	assert.Equal(t, analysis.CommandRefreshCost, lenses[0].Command.Command)

	// Threshold diagnostic emitted only for statement 0.
	diags, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)
	var costDiags []analysis.Diagnostic
	for _, d := range diags {
		if d.Code == "estimated_cost" {
			costDiags = append(costDiags, d)
		}
	}
	require.Len(t, costDiags, 1)
	assert.Equal(t, analysis.SeverityWarning, costDiags[0].Severity)
	assert.Equal(t, 0, costDiags[0].Range.Start.Line)
	assert.Contains(t, costDiags[0].Message, "1.00 TiB")
	assert.Contains(t, costDiags[0].Message, "$5.00")

	// Table hover shows humanized row count, humanized bytes, and full scan cost.
	hover, err := eng.Hover(t.Context(), uri, syntax.Position{Line: 0, Character: 26})
	require.NoError(t, err)
	require.NotNil(t, hover)
	assert.Contains(t, hover.Contents.Value, "5,000,000 rows · 1.00 TiB (full scan $6.25)")

	// Dry-run result overrides offline estimate and clears warning if pruned below threshold.
	store.PutDryRun("proj", "ds", "SELECT a.id FROM proj.ds.big_events AS a JOIN proj.ds.big_events AS b ON a.id = b.id WHERE a.dt = DATE '2026-01-01'", &catalog.DryRunResult{
		TotalBytesProcessed: 50 << 20,
		TotalBytesBilled:    50 << 20,
		Accuracy:            "PRECISE",
		StatementType:       "SELECT",
	})
	eng.InvalidateCost()

	summary2, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, summary2.Statements, 2)
	assert.Equal(t, analysis.CostSourceDryRun, summary2.Statements[0].Source)
	assert.Equal(t, int64(50<<20), summary2.Statements[0].BytesProcessed)
	assert.False(t, summary2.Statements[0].ExceedsThreshold)
	assert.Equal(t, "Est. 50.00 MiB (<$0.01)", summary2.Statements[0].Label)

	diags2, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)
	for _, d := range diags2 {
		assert.NotEqual(t, "estimated_cost", d.Code, "pruned dry-run should clear cost warning")
	}
}

func TestCostSettingsDisableSurfaces(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.CostCodeLensEnabled = false
	opts.CostHoverEnabled = false
	opts.CostDiagnosticSeverity = bqconfig.SeverityOff
	opts.CostWarningThresholdBytes = 1

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.PutTable(makeSizedTable("events", 1000, 1<<30, false))

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	uri := "file:///queries/disabled.sql"
	eng.OpenDocument(uri, "SELECT id FROM proj.ds.events", 1, &analysis.DocumentConfig{Store: store, Options: opts})

	lenses, err := eng.CodeLenses(t.Context(), uri)
	require.NoError(t, err)
	assert.Empty(t, lenses)

	diags, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)
	for _, d := range diags {
		assert.NotEqual(t, "estimated_cost", d.Code)
	}

	hover, err := eng.Hover(t.Context(), uri, syntax.Position{Line: 0, Character: 24})
	require.NoError(t, err)
	require.NotNil(t, hover)
	assert.NotContains(t, hover.Contents.Value, "full scan")
	assert.Contains(t, hover.Contents.Value, "1000 rows")
}

func TestDryRunTargetsSkipsJinjaPlaceholders(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	uri := "file:///models/jinja.sql"
	eng.OpenDocument(uri, "SELECT id FROM {{ ref('orders') }} WHERE x = 1", 1, &analysis.DocumentConfig{Store: store, Options: opts})

	_, _, queries, ok := eng.DryRunTargets(uri)
	assert.False(t, ok)
	assert.Empty(t, queries)
}

func TestDocumentCostReportsInvalidSQLError(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	uri := "file:///queries/invalid.sql"
	eng.OpenDocument(uri, "SELECT FROM broken_table", 1, &analysis.DocumentConfig{Store: store, Options: opts})

	summary, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	assert.Equal(t, analysis.CostStatusError, summary.Status)
	assert.Equal(t, 1, summary.ErrorCount)
	assert.Equal(t, "Invalid SQL (Ln 1)", summary.Summary)
	assert.NotEmpty(t, summary.ErrorMessage)
	require.Len(t, summary.Errors, 1)
	assert.Equal(t, "syntax", summary.Errors[0].Source)
	assert.Equal(t, 1, summary.Errors[0].Line)
}

func TestCurrencySymbolReachesAllSurfacesAndInvalidatesCache(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.CostWarningThresholdUSD = 5.0
	opts.CostDiagnosticSeverity = bqconfig.SeverityWarning

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// 1 TiB table => 6.25 full scan (exceeds 5.00 threshold).
	store.PutTable(makeSizedTable("big_events", 5000000, analysis.BytesPerTiB, false))
	// 1 GiB table => 0.01 full scan.
	store.PutTable(makeSizedTable("small_users", 1000, 1<<30, false))

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	uri := "file:///queries/currency.sql"
	sqlText := "SELECT id FROM proj.ds.big_events;\nSELECT id FROM proj.ds.small_users;\n"
	eng.OpenDocument(uri, sqlText, 1, &analysis.DocumentConfig{Store: store, Options: opts})

	// Initial estimate uses default "$".
	summary1, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, summary1.Statements, 2)
	assert.Equal(t, "$6.26", summary1.FormattedCost)
	assert.Equal(t, "$6.25", summary1.Statements[0].FormattedCost)
	assert.Contains(t, summary1.Statements[0].Label, "$6.25")
	assert.Contains(t, summary1.Summary, "$6.26")

	// Update ONLY CostCurrencySymbol without reopening the document.
	euroOpts := opts.Clone()
	euroOpts.CostCurrencySymbol = "€"
	require.NoError(t, eng.UpdateDocumentConfig(uri, &analysis.DocumentConfig{Store: store, Options: euroOpts}))

	summary2, err := eng.DocumentCost(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, summary2.Statements, 2)
	assert.Equal(t, "€6.26", summary2.FormattedCost)
	assert.Equal(t, "€6.25", summary2.Statements[0].FormattedCost)
	assert.Equal(t, "€0.01", summary2.Statements[1].FormattedCost)
	assert.Contains(t, summary2.Statements[0].Label, "€6.25")
	assert.Contains(t, summary2.Statements[1].Label, "€0.01")
	assert.Contains(t, summary2.Summary, "€6.26")
	assert.NotContains(t, summary2.Summary, "$")

	lenses, err := eng.CodeLenses(t.Context(), uri)
	require.NoError(t, err)
	require.Len(t, lenses, 2)
	assert.Contains(t, lenses[0].Command.Title, "€6.25")
	assert.Contains(t, lenses[1].Command.Title, "€0.01")

	diags, err := eng.Diagnostics(t.Context(), uri)
	require.NoError(t, err)
	var costDiags []analysis.Diagnostic
	for _, d := range diags {
		if d.Code == analysis.DiagCodeEstimatedCost {
			costDiags = append(costDiags, d)
		}
	}
	require.Len(t, costDiags, 1)
	assert.Contains(t, costDiags[0].Message, "€6.25")
	assert.Contains(t, costDiags[0].Message, "€5.00")
	assert.NotContains(t, costDiags[0].Message, "$")

	hover, err := eng.Hover(t.Context(), uri, syntax.Position{Line: 0, Character: 24})
	require.NoError(t, err)
	require.NotNil(t, hover)
	assert.Contains(t, hover.Contents.Value, "full scan €6.25")
	assert.NotContains(t, hover.Contents.Value, "$")
}

func TestOfflineCostSkipsNonReadDDLAndInsertTargets(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.BigQueryAPIEnabled = false
	opts.CostEstimationEnabled = true

	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	bigTbl := makeSizedTable("big_part", 1_000_000, 100<<30, true)
	bigTbl.RequirePartitionFilter = true
	bigTbl.TimePartitioning.RequirePartitionFilter = true
	bigTbl.Normalize(bigTbl.Ref)
	store.PutTable(bigTbl)

	smallTbl := makeSizedTable("small_src", 100, 1<<20, false)
	smallTbl.Normalize(smallTbl.Ref)
	store.PutTable(smallTbl)

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	docCfg := &analysis.DocumentConfig{Store: store, Options: opts}

	zeroCostSQLs := []struct {
		name string
		sql  string
	}{
		{"clone", "CREATE TABLE proj.ds.dst CLONE proj.ds.big_part;"},
		{"snapshot", "CREATE SNAPSHOT TABLE proj.ds.snap CLONE proj.ds.big_part;"},
		{"copy", "CREATE TABLE proj.ds.copied COPY proj.ds.big_part;"},
		{"truncate", "TRUNCATE TABLE proj.ds.big_part;"},
		{"create_view", "CREATE VIEW proj.ds.v AS SELECT id, dt FROM proj.ds.big_part;"},
		{"create_mv", "CREATE MATERIALIZED VIEW proj.ds.mv PARTITION BY dt AS SELECT dt, COUNT(*) AS n FROM proj.ds.big_part GROUP BY dt;"},
		{"create_tvf", "CREATE TABLE FUNCTION proj.ds.tvf() AS (SELECT id, dt FROM proj.ds.big_part);"},
		{"create_search_index", "CREATE SEARCH INDEX idx ON proj.ds.big_part (ALL COLUMNS);"},
		{"create_rap", "CREATE ROW ACCESS POLICY rap ON proj.ds.big_part GRANT TO ('user:a@example.com') FILTER USING (id > 0);"},
		{"insert_values", "INSERT INTO proj.ds.big_part (id, dt) VALUES (1, DATE '2026-03-01');"},
	}

	for i, tc := range zeroCostSQLs {
		uri := fmt.Sprintf("file:///zero_cost_%d.sql", i)
		eng.OpenDocument(uri, tc.sql, 1, docCfg)
		summary, costErr := eng.DocumentCost(t.Context(), uri)
		require.NoError(t, costErr)
		assert.Empty(t, summary.Statements, "expected zero offline cost statements for %s (%s), got %+v", tc.name, tc.sql, summary.Statements)
		eng.CloseDocument(uri)
	}

	// INSERT INTO big_part SELECT ... FROM small_src bills only small_src (1 MiB).
	uriIns := "file:///insert_select_cost.sql"
	eng.OpenDocument(uriIns, "INSERT INTO proj.ds.big_part (id, dt) SELECT id, dt FROM proj.ds.small_src;", 1, docCfg)
	insSum, err := eng.DocumentCost(t.Context(), uriIns)
	require.NoError(t, err)
	require.Len(t, insSum.Statements, 1)
	assert.Equal(t, int64(1<<20), insSum.Statements[0].BytesProcessed)
	eng.CloseDocument(uriIns)

	// MERGE WHEN MATCHED AND <partition> marks PartitionFiltered=true;
	// MERGE ON <partition> with unguarded WHEN NOT MATCHED BY SOURCE marks PartitionFiltered=false.
	uriMergeOK := "file:///merge_when_cost.sql"
	eng.OpenDocument(uriMergeOK, "MERGE INTO proj.ds.big_part t USING proj.ds.small_src s ON t.id = s.id WHEN MATCHED AND t.dt = DATE '2026-03-01' THEN DELETE;", 1, docCfg)
	mOK, err := eng.DocumentCost(t.Context(), uriMergeOK)
	require.NoError(t, err)
	require.Len(t, mOK.Statements, 1)
	assert.True(t, mOK.Statements[0].PartitionFiltered)
	eng.CloseDocument(uriMergeOK)

	uriMergeBad := "file:///merge_unguarded_cost.sql"
	eng.OpenDocument(uriMergeBad, "MERGE INTO proj.ds.big_part t USING proj.ds.small_src s ON t.id = s.id AND t.dt = DATE '2026-03-01' WHEN NOT MATCHED BY SOURCE THEN DELETE;", 1, docCfg)
	mBad, err := eng.DocumentCost(t.Context(), uriMergeBad)
	require.NoError(t, err)
	require.Len(t, mBad.Statements, 1)
	assert.False(t, mBad.Statements[0].PartitionFiltered)
	eng.CloseDocument(uriMergeBad)
}

// TestTableHoverUsesStatementPrice checks that a table hover prices a full
// scan with the cost directives of the statement it sits in.
func TestTableHoverUsesStatementPrice(t *testing.T) {
	t.Parallel()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	store, err := catalog.NewStore(opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.PutTable(makeSizedTable("big_events", 5000000, analysis.BytesPerTiB, false))

	eng, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	const uri = "file:///queries/priced.sql"
	text := "SELECT id FROM proj.ds.big_events;\n" +
		"-- bqlang: cost.price_per_tib = 12.5\n" +
		"SELECT id FROM proj.ds.big_events;\n"
	require.NoError(t, eng.OpenDocument(uri, text, 1, &analysis.DocumentConfig{Store: store, Options: opts}))

	for line, want := range map[int]string{0: "(full scan $6.25)", 2: "(full scan $12.50)"} {
		hover, err := eng.Hover(t.Context(), uri, syntax.Position{Line: line, Character: 24})
		require.NoError(t, err)
		require.NotNil(t, hover, "line %d", line)
		assert.Contains(t, hover.Contents.Value, want, "line %d", line)
	}
}
