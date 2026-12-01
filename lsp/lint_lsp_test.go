package lsp_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/lsp"
)

func TestLSPLintDiagnosticsAndSettingsIntegration(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	schemaDir := filepath.Join(wsDir, "schemas")
	require.NoError(t, os.MkdirAll(schemaDir, 0o750))

	tableJSON := `{
		"tableReference": {"projectId": "my-proj", "datasetId": "analytics", "tableId": "orders"},
		"type": "TABLE",
		"timePartitioning": {"type": "DAY", "field": "order_dt"},
		"clustering": {"fields": ["customer_id", "channel"]},
		"schema": {
			"fields": [
				{"name": "order_dt", "type": "DATE", "mode": "REQUIRED"},
				{"name": "customer_id", "type": "STRING", "mode": "REQUIRED"},
				{"name": "channel", "type": "STRING", "mode": "NULLABLE"},
				{"name": "amount", "type": "NUMERIC", "mode": "NULLABLE"}
			]
		}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(schemaDir, "my-proj.analytics.orders.json"), []byte(tableJSON), 0o600))

	c := startTestServer(t, lsp.ServerOptions{})
	initOpts, err := json.Marshal(map[string]any{
		"defaultProject":                 "my-proj",
		"defaultDataset":                 "analytics",
		"schemaDirs":                     []string{schemaDir},
		"bigqueryApiEnabled":             false,
		"missingPartitionFilterSeverity": "error",
		"clusteringFilterSeverity":       "info",
	})
	require.NoError(t, err)

	initResp := c.call("initialize", lsp.InitializeParams{
		RootURI:               costFileURI(wsDir),
		InitializationOptions: initOpts,
	})
	require.Nil(t, initResp.Error)
	c.notify("initialized", map[string]any{})

	uri := costFileURI(filepath.Join(wsDir, "query.sql"))
	cur := c.diagCount(uri)
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{
			URI:        uri,
			LanguageID: "bqlang",
			Version:    1,
			Text:       "SELECT amount FROM orders",
		},
	})

	d1 := c.waitDiagnostics(uri, cur)
	require.Len(t, d1.Diagnostics, 2)
	byCode := make(map[string]lsp.Diagnostic)
	for _, d := range d1.Diagnostics {
		byCode[d.Code] = d
	}
	assert.Equal(t, lsp.SeverityError, byCode[analysis.DiagCodeMissingPartitionFilter].Severity)
	assert.Equal(t, lsp.SeverityInformation, byCode[analysis.DiagCodeClusteringFilter].Severity)

	// Filtering on order_dt and joining/filtering on customer_id clears both warnings.
	cur = c.diagCount(uri)
	c.notify("textDocument/didChange", lsp.DidChangeTextDocumentParams{
		TextDocument: lsp.VersionedTextDocumentIdentifier{
			URI:     uri,
			Version: 2,
		},
		ContentChanges: []lsp.TextDocumentContentChangeEvent{{
			Text: "SELECT amount FROM orders WHERE order_dt = DATE '2026-03-01' AND customer_id = 'c1'",
		}},
	})
	d2 := c.waitDiagnostics(uri, cur)
	assert.Empty(t, d2.Diagnostics)

	// Filtering on channel (C2) without customer_id (C1) emits BQP003 at info severity.
	cur = c.diagCount(uri)
	c.notify("textDocument/didChange", lsp.DidChangeTextDocumentParams{
		TextDocument: lsp.VersionedTextDocumentIdentifier{
			URI:     uri,
			Version: 3,
		},
		ContentChanges: []lsp.TextDocumentContentChangeEvent{{
			Text: "SELECT amount FROM orders WHERE order_dt = DATE '2026-03-01' AND channel = 'web'",
		}},
	})
	d3 := c.waitDiagnostics(uri, cur)
	require.Len(t, d3.Diagnostics, 1)
	assert.Equal(t, "BQP003", d3.Diagnostics[0].Code)
	assert.Equal(t, lsp.SeverityInformation, d3.Diagnostics[0].Severity)
	assert.Contains(t, d3.Diagnostics[0].Message, "without leading cluster column customer_id")

	// Live didChangeConfiguration turning clusteringFilterSeverity = "off" clears it.
	offSettings, err := json.Marshal(map[string]any{
		"bqpls": map[string]any{
			"defaultProject":                 "my-proj",
			"defaultDataset":                 "analytics",
			"schemaDirs":                     []string{schemaDir},
			"bigqueryApiEnabled":             false,
			"missingPartitionFilterSeverity": "error",
			"clusteringFilterSeverity":       "off",
		},
	})
	require.NoError(t, err)

	cur = c.diagCount(uri)
	c.notify("workspace/didChangeConfiguration", lsp.DidChangeConfigurationParams{
		Settings: offSettings,
	})
	d4 := c.waitDiagnostics(uri, cur)
	assert.Empty(t, d4.Diagnostics)
}

func TestLSPLintNoqaSuppressionAndDidChange(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	schemaDir := filepath.Join(wsDir, "schemas")
	require.NoError(t, os.MkdirAll(schemaDir, 0o750))

	tableJSON := `{
		"tableReference": {"projectId": "my-proj", "datasetId": "analytics", "tableId": "orders"},
		"type": "TABLE",
		"timePartitioning": {"type": "DAY", "field": "order_dt"},
		"clustering": {"fields": ["customer_id", "channel"]},
		"schema": {
			"fields": [
				{"name": "order_dt", "type": "DATE", "mode": "REQUIRED"},
				{"name": "customer_id", "type": "STRING", "mode": "REQUIRED"},
				{"name": "channel", "type": "STRING", "mode": "NULLABLE"},
				{"name": "amount", "type": "NUMERIC", "mode": "NULLABLE"}
			]
		}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(schemaDir, "my-proj.analytics.orders.json"), []byte(tableJSON), 0o600))

	c := startTestServer(t, lsp.ServerOptions{})
	initOpts, err := json.Marshal(map[string]any{
		"defaultProject":     "my-proj",
		"defaultDataset":     "analytics",
		"schemaDirs":         []string{schemaDir},
		"bigqueryApiEnabled": false,
	})
	require.NoError(t, err)

	initResp := c.call("initialize", lsp.InitializeParams{
		RootURI:               costFileURI(wsDir),
		InitializationOptions: initOpts,
	})
	require.Nil(t, initResp.Error)
	c.notify("initialized", map[string]any{})

	uri := costFileURI(filepath.Join(wsDir, "noqa.sql.j2"))
	cur := c.diagCount(uri)
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{
			URI:        uri,
			LanguageID: "bqlang",
			Version:    1,
			Text:       "SELECT amount FROM orders -- noqa: BQP002, clustering_filter\n",
		},
	})
	d1 := c.waitDiagnostics(uri, cur)
	assert.Empty(t, d1.Diagnostics)

	// Remove BQP002 suppression via didChange and suppress BQP003 via Jinja comment.
	cur = c.diagCount(uri)
	c.notify("textDocument/didChange", lsp.DidChangeTextDocumentParams{
		TextDocument: lsp.VersionedTextDocumentIdentifier{URI: uri, Version: 2},
		ContentChanges: []lsp.TextDocumentContentChangeEvent{{
			Text: "SELECT amount FROM orders {# noqa: BQP003 #}\n",
		}},
	})
	d2 := c.waitDiagnostics(uri, cur)
	require.Len(t, d2.Diagnostics, 1)
	assert.Equal(t, "BQP002", d2.Diagnostics[0].Code)

	// Re-suppress BQP002 via bqlint directive.
	cur = c.diagCount(uri)
	c.notify("textDocument/didChange", lsp.DidChangeTextDocumentParams{
		TextDocument: lsp.VersionedTextDocumentIdentifier{URI: uri, Version: 3},
		ContentChanges: []lsp.TextDocumentContentChangeEvent{{
			Text: "-- bqlint: ignore-next-line BQP002\nSELECT amount FROM orders {# noqa: BQP003 #}\n",
		}},
	})
	d3 := c.waitDiagnostics(uri, cur)
	assert.Empty(t, d3.Diagnostics)
}

func TestLSPLintConfigPrecedencePerFileIgnoresAndDidSaveReload(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	schemaDir := filepath.Join(wsDir, "schemas")
	modelsDir := filepath.Join(wsDir, "models")
	testsDir := filepath.Join(wsDir, "tests")
	require.NoError(t, os.MkdirAll(schemaDir, 0o750))
	require.NoError(t, os.MkdirAll(modelsDir, 0o750))
	require.NoError(t, os.MkdirAll(testsDir, 0o750))

	tableJSON := `{
		"tableReference": {"projectId": "my-proj", "datasetId": "analytics", "tableId": "orders"},
		"type": "TABLE",
		"requirePartitionFilter": true,
		"timePartitioning": {"type": "DAY", "field": "order_dt", "requirePartitionFilter": true},
		"clustering": {"fields": ["customer_id"]},
		"schema": {
			"fields": [
				{"name": "order_dt", "type": "DATE", "mode": "REQUIRED"},
				{"name": "customer_id", "type": "STRING", "mode": "REQUIRED"},
				{"name": "amount", "type": "NUMERIC", "mode": "NULLABLE"}
			]
		}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(schemaDir, "my-proj.analytics.orders.json"), []byte(tableJSON), 0o600))

	cfgPath := bqconfig.FolderConfigPath(wsDir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o750))
	initialCfg := `
[lint]
enabled = true

[lint.severity]
BQP001 = "warning"
BQP003 = "hint"

[lint.per_file_ignores]
"tests/**/*.sql" = ["BQP001"]
`
	require.NoError(t, os.WriteFile(cfgPath, []byte(initialCfg), 0o600))

	defaultOpts := bqconfig.DefaultLSPOptions()
	defaultOpts.DefaultProject = "my-proj"
	defaultOpts.DefaultDataset = "analytics"
	defaultOpts.SchemaDirs = []string{schemaDir}
	defaultOpts.BigQueryAPIEnabled = false
	defaultOpts.RequirePartitionFilterSeverity = bqconfig.SeverityInfo // overridden by [lint.severity] warning
	defaultOpts.ClusteringFilterSeverity = bqconfig.SeverityError      // overridden by [lint.severity] hint

	c := startTestServer(t, lsp.ServerOptions{
		DefaultLSPOptions: defaultOpts,
	})
	initOpts, err := json.Marshal(map[string]any{
		"requirePartitionFilterSeverity": "error", // overridden by [lint.severity] BQP001 = "warning"
	})
	require.NoError(t, err)

	initResp := c.call("initialize", lsp.InitializeParams{
		RootURI:               costFileURI(wsDir),
		InitializationOptions: initOpts,
	})
	require.Nil(t, initResp.Error)
	c.notify("initialized", map[string]any{})

	// 1. models/q.sql gets BQP001 at warning and BQP003 at hint (both from [lint.severity]).
	modelURI := costFileURI(filepath.Join(modelsDir, "q.sql"))
	curModel := c.diagCount(modelURI)
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{
			URI:        modelURI,
			LanguageID: "bqlang",
			Version:    1,
			Text:       "SELECT amount FROM orders;\nSELECT bad_col FROM orders;\n",
		},
	})
	dm := c.waitDiagnostics(modelURI, curModel)
	byCode := make(map[string]lsp.Diagnostic, len(dm.Diagnostics))
	for _, d := range dm.Diagnostics {
		byCode[d.Code] = d
	}
	require.Contains(t, byCode, "BQP001")
	require.Contains(t, byCode, "BQP003")
	require.Contains(t, byCode, "semantic")
	assert.Equal(t, lsp.SeverityWarning, byCode["BQP001"].Severity)
	assert.Equal(t, lsp.SeverityHint, byCode["BQP003"].Severity)
	assert.Equal(t, lsp.SeverityError, byCode["semantic"].Severity)

	// 2. tests/t.sql has BQP001 suppressed by [lint.per_file_ignores], keeping BQP003.
	testURI := costFileURI(filepath.Join(testsDir, "t.sql"))
	curTest := c.diagCount(testURI)
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{
			URI:        testURI,
			LanguageID: "bqlang",
			Version:    1,
			Text:       "SELECT amount FROM orders\n",
		},
	})
	dt := c.waitDiagnostics(testURI, curTest)
	require.Len(t, dt.Diagnostics, 1)
	assert.Equal(t, "BQP003", dt.Diagnostics[0].Code)
	assert.Equal(t, lsp.SeverityHint, dt.Diagnostics[0].Severity)

	// 3. Updating .bqlang/config.toml to [lint] enabled = false and sending didSave suppresses BQP001-BQP003 while keeping semantic.
	disabledCfg := strings.Replace(initialCfg, "enabled = true", "enabled = false", 1)
	require.NoError(t, os.WriteFile(cfgPath, []byte(disabledCfg), 0o600))

	curModel = c.diagCount(modelURI)
	curTest = c.diagCount(testURI)
	c.notify("textDocument/didSave", lsp.DidSaveTextDocumentParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: costFileURI(cfgPath)},
	})

	dmReloaded := c.waitDiagnostics(modelURI, curModel)
	require.Len(t, dmReloaded.Diagnostics, 1)
	assert.Equal(t, "semantic", dmReloaded.Diagnostics[0].Code)

	dtReloaded := c.waitDiagnostics(testURI, curTest)
	assert.Empty(t, dtReloaded.Diagnostics)
}
