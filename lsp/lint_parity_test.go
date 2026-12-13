package lsp_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/lintcli"
	"github.com/paulourio/bqlang/lsp"
)

type normalizedParityDiag struct {
	Code      string `json:"code"`
	Severity  string `json:"severity"`
	StartLine int    `json:"startLine"`
	StartChar int    `json:"startChar"`
	EndLine   int    `json:"endLine"`
	EndChar   int    `json:"endChar"`
	Message   string `json:"message"`
}

// TestCLIAndLSPByteIdenticalJSONParity guarantees that bqlint --resolve=true --format=json,
// bqpls check --format=json, and bqpls serve textDocument/publishDiagnostics emit
// byte-identical normalized JSON diagnostics in exact order across all M1 query classes.
func TestCLIAndLSPByteIdenticalJSONParity(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	cacheDir := t.TempDir()
	schemaDir := filepath.Join(ws, "schemas")

	writeParitySchemas(t, schemaDir)

	cfgPath := bqconfig.FolderConfigPath(ws)
	cfgContent := `[lint]

[lint.severity]
CV05 = "error"
BQP003 = "info"
`
	writeParityFile(t, cfgPath, cfgContent)

	type parityCase struct {
		name           string
		filename       string
		sql            string
		wantCodes      []string
		wantCodeCounts map[string]int
		wantEmpty      bool
		wantSeverity   map[string]string
	}

	cases := []parityCase{
		{
			name:     "multi_statement_resolved_and_hybrid",
			filename: "multi_resolved.sql",
			sql: strings.Join([]string{
				"SELECT order_id FROM orders;",
				"SELECT event_id FROM events;",
				"SELECT * FROM ext_raw;",
				"SELECT u.user_id FROM users AS u WHERE u.user_id NOT IN (SELECT o.user_id FROM orders AS o WHERE o.order_dt >= DATE '2026-03-01' AND o.customer_id = 1);",
				"SELECT i.item_id FROM items AS i WHERE i.user_id NOT IN (SELECT u.user_id FROM users AS u);",
				"MERGE INTO orders AS t USING stg AS s ON t.order_dt >= DATE '2026-03-01' AND t.customer_id = 1 AND t.order_id = s.order_id WHEN NOT MATCHED BY SOURCE THEN DELETE;",
				"SELECT a.user_id, price FROM users AS a INNER JOIN items AS b ON a.user_id = b.user_id;",
				"SELECT 1 AS c FROM users AS unused_u;",
				"SELECT 1 AS dup, 2 AS DUP FROM users;",
				"CREATE TABLE ds.dyn_tbl (id INT64);",
				"SELECT missing_col FROM ds.dyn_tbl;",
			}, "\n") + "\n",
			wantCodes: []string{"BQP001", "BQP003", "BQP002", "BQP005", "BQC001", "BQC003", "RF02", "AL05", "AL08", "semantic"},
			wantSeverity: map[string]string{
				"BQP003": "info",
			},
		},
		{
			name:     "ast_only_procedural_and_gql",
			filename: "proc_and_gql.sql",
			sql: strings.Join([]string{
				"FOR r IN (SELECT user_id FROM users) DO UPDATE orders SET order_status = 'X' WHERE user_id = r.user_id AND order_dt >= DATE '2026-03-01' AND customer_id = 1; END FOR;",
				"BEGIN SELECT 1; BEGIN TRANSACTION; UPDATE users SET country = 'US' WHERE user_id = 1; EXCEPTION WHEN ERROR THEN ROLLBACK TRANSACTION; END;",
				"CREATE OR REPLACE MODEL m TRANSFORM (ML.STANDARD_SCALER(x) AS sx, y) OPTIONS (model_type = 'LINEAR_REG', input_label_cols = ['y']) AS (SELECT x, y FROM tbl_m);",
				"SELECT node_id FROM GRAPH_TABLE (g MATCH (a)-[e]->*(b) RETURN a.id AS node_id);",
				"SELECT n FROM GRAPH_TABLE (g MATCH (n:Account) RETURN n);",
				"SELECT a.user_id FROM users AS a INNER JOIN items AS a ON a.user_id = a.item_id;",
				"SELECT u.user_id AS user_id FROM users AS u;",
				"SELECT user_id, country, COUNT(*) AS cnt FROM users GROUP BY 1, country;",
				"SELECT a.user_id, b.item_id FROM users AS a, items AS b;",
				"SELECT user_id FROM users LIMIT 10 OFFSET 5;",
				"SELECT COUNT(1) AS cnt FROM users WHERE country = NULL;",
				"SELECT 1 AS `bad col` FROM users;",
				"SELECT CASE WHEN user_id > 0 THEN 1 ELSE NULL END AS flg FROM users;",
				"WITH unused_cte AS (SELECT 1 AS x) SELECT user_id FROM users;",
				"SELECT 1 AS x;;",
			}, "\n") + "\n",
			wantCodes: []string{"BQP015", "BQC004", "BQM001", "BQG001", "BQG003", "AL04", "AL09", "AM06", "AM08", "AM09", "CV04", "CV05", "RF05", "ST01", "ST03", "ST12"},
			wantSeverity: map[string]string{
				"CV05": "error",
			},
		},
		{
			name:     "jinja_template_sql_j2",
			filename: "model_parity.sql.j2",
			sql: strings.Join([]string{
				"{% if env == 'prod' %}",
				"SELECT {{col}}, COUNT(1) AS cnt",
				"  FROM {{ ref('orders') }}",
				" WHERE country = NULL",
				"{% else %}",
				"SELECT FROM",
				"{% endif %}",
			}, "\n") + "\n",
			wantCodes: []string{"JJ01", "CV04", "CV05", "syntax"},
		},
		{
			name:     "pipe_syntax",
			filename: "pipe_parity.sql",
			sql: strings.Join([]string{
				"FROM events AS e",
				"|> SELECT e.event_id;",
				"FROM orders AS o",
				"|> SELECT o.order_id;",
				"FROM users AS a",
				"|> JOIN items AS b ON a.user_id = b.user_id",
				"|> SELECT a.user_id, price;",
				"FROM users AS u_unused",
				"|> SELECT 1 AS c;",
			}, "\n") + "\n",
			wantCodes: []string{"BQP002", "BQP001", "BQP003", "RF02", "AL05"},
		},
		{
			name:     "noqa_and_meta_bql001_bql002",
			filename: "noqa_parity.sql",
			sql: strings.Join([]string{
				"SELECT COUNT(1) AS cnt FROM users; -- noqa: CV04",
				"SELECT user_id FROM users; -- noqa: BQP004",
				"SELECT user_id FROM users; -- noqa: FAKE01",
			}, "\n") + "\n",
			wantCodes: []string{"BQL001", "BQL002"},
		},
		{
			name:     "utf16_surrogate_and_multibyte",
			filename: "utf16_parity.sql",
			sql:      "SELECT '🚀日本語' AS tag, COUNT(1) AS cnt FROM users WHERE country = NULL;\n",
			wantCodes: []string{
				"CV04",
				"CV05",
			},
		},
		{
			name:      "clean_zero_diagnostics",
			filename:  "clean_parity.sql",
			sql:       "SELECT user_id, country\n  FROM users;\n",
			wantEmpty: true,
		},
		{
			name:     "create_or_replace_overlay_variants",
			filename: "create_or_replace_overlay.sql",
			sql: strings.Join([]string{
				"CREATE TABLE ds.mut_tbl (a INT64);",
				"SELECT a FROM ds.mut_tbl;",
				"CREATE OR REPLACE TABLE ds.mut_tbl (a INT64, b STRING);",
				"SELECT b FROM ds.mut_tbl;",
				"CREATE TABLE ds.mut_copy AS SELECT * FROM ds.mut_tbl;",
				"CREATE TEMP TABLE tmp_mut (a INT64);",
				"SELECT a FROM tmp_mut;",
				"CREATE OR REPLACE TEMP TABLE tmp_mut (a INT64, b STRING);",
				"SELECT b FROM tmp_mut;",
				"CREATE TABLE ds.tmp_copy AS SELECT * FROM tmp_mut;",
				"CREATE OR REPLACE TABLE ds.users (only_new_col INT64);",
				"SELECT user_id FROM ds.users;",
				"SELECT only_new_col FROM ds.users;",
				"CREATE TEMP TABLE users (a INT64);",
				"SELECT a FROM users;",
				"CREATE OR REPLACE TEMP TABLE users (a INT64, b STRING);",
				"SELECT b FROM users;",
			}, "\n") + "\n",
			wantCodes: []string{"BQP004", "semantic"},
			wantCodeCounts: map[string]int{
				"BQP004":   1,
				"semantic": 1,
			},
		},
		{
			name:     "begin_end_and_exception_declare_scoping",
			filename: "begin_end_exception_scope.sql",
			sql: strings.Join([]string{
				"BEGIN",
				"  DECLARE x STRING DEFAULT 'hi';",
				"  SELECT x;",
				"EXCEPTION WHEN ERROR THEN",
				"  SELECT x;",
				"  DECLARE e_var INT64 DEFAULT 1;",
				"  SELECT e_var;",
				"END;",
				"SELECT x;",
				"SELECT e_var;",
			}, "\n") + "\n",
			wantCodes: []string{"semantic"},
			wantCodeCounts: map[string]int{
				"semantic": 3,
			},
		},
		{
			name:     "alter_table_add_and_drop_column_overlay",
			filename: "alter_table_overlay.sql",
			sql: strings.Join([]string{
				"ALTER TABLE ds.users ADD COLUMN new_col STRING;",
				"SELECT user_id, new_col FROM ds.users;",
				"ALTER TABLE ds.users DROP COLUMN country;",
				"SELECT country FROM ds.users;",
				"CREATE TEMP TABLE tmp_alt AS SELECT 1 AS a;",
				"ALTER TABLE tmp_alt ADD COLUMN b STRING;",
				"SELECT a, b FROM tmp_alt;",
			}, "\n") + "\n",
			wantCodes: []string{"semantic"},
			wantCodeCounts: map[string]int{
				"semantic": 1,
			},
		},
	}

	lspOpts := bqconfig.DefaultLSPOptions()
	lspOpts.DefaultProject = "proj"
	lspOpts.DefaultDataset = "ds"
	lspOpts.SchemaDirs = []string{schemaDir}
	lspOpts.CacheDir = cacheDir
	lspOpts.BigQueryAPIEnabled = false

	c := startTestServer(t, lsp.ServerOptions{DefaultLSPOptions: lspOpts})
	initResp := c.call("initialize", lsp.InitializeParams{
		RootURI: pathToURI(ws),
	})
	require.Nil(t, initResp.Error)
	c.notify("initialized", map[string]any{})

	catalogFlags := []string{
		"--project", "proj",
		"--dataset", "ds",
		"--schema-dir", schemaDir,
		"--cache-dir", cacheDir,
		"--bigquery-api=false",
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			filePath := filepath.Join(ws, tc.filename)
			writeParityFile(t, filePath, tc.sql)

			// 1. bqlint --resolve=true --format=json
			var bqlintOut, bqlintErr bytes.Buffer
			bqlintArgs := append(append([]string{"--config", cfgPath, "--resolve=true", "--format", "json"}, catalogFlags...), filePath)
			bqlintCode := lintcli.Run(
				t.Context(),
				lintcli.ProfileStandalone,
				"test",
				bqlintArgs,
				strings.NewReader(""),
				&bqlintOut,
				&bqlintErr,
			)
			require.NotEqual(t, 2, bqlintCode, "bqlint failed: %s", bqlintErr.String())

			var bqlintFindings []lintcli.Finding
			require.NoError(t, json.Unmarshal(bqlintOut.Bytes(), &bqlintFindings))

			// 2. bqpls check --format=json (--resolve=true default)
			var checkOut, checkErr bytes.Buffer
			checkArgs := append(append([]string{"--config", cfgPath, "--format", "json"}, catalogFlags...), filePath)
			checkCode := lintcli.Run(
				t.Context(),
				lintcli.ProfileBQPLS,
				"test",
				checkArgs,
				strings.NewReader(""),
				&checkOut,
				&checkErr,
			)
			require.NotEqual(t, 2, checkCode, "bqpls check failed: %s", checkErr.String())

			var checkFindings []lintcli.Finding
			require.NoError(t, json.Unmarshal(checkOut.Bytes(), &checkFindings))

			// 3. bqpls serve textDocument/publishDiagnostics
			uri := pathToURI(filePath)
			prevCount := c.diagCount(uri)
			c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
				TextDocument: lsp.TextDocumentItem{
					URI:        uri,
					LanguageID: "bqlang",
					Version:    1,
					Text:       tc.sql,
				},
			})
			pub := c.waitDiagnostics(uri, prevCount)
			c.notify("textDocument/didClose", lsp.DidCloseTextDocumentParams{
				TextDocument: lsp.TextDocumentIdentifier{URI: uri},
			})

			// Verify Source attribution.
			for _, f := range bqlintFindings {
				assert.Equal(t, "bqlint", f.Source)
			}
			for _, f := range checkFindings {
				assert.Equal(t, "bqpls", f.Source)
			}
			for _, d := range pub.Diagnostics {
				assert.Equal(t, "bqpls", d.Source)
			}

			// Normalize without re-sorting and assert byte-identical JSON across all 3 surfaces.
			normCLI := normalizeParityCLIFindings(bqlintFindings)
			normCheck := normalizeParityCLIFindings(checkFindings)
			normLSP := normalizeParityLSPDiags(t, pub.Diagnostics)

			cliJSON, err := json.MarshalIndent(normCLI, "", "  ")
			require.NoError(t, err)
			checkJSON, err := json.MarshalIndent(normCheck, "", "  ")
			require.NoError(t, err)
			lspJSON, err := json.MarshalIndent(normLSP, "", "  ")
			require.NoError(t, err)

			assert.Truef(t, bytes.Equal(cliJSON, checkJSON), "bqlint --resolve vs bqpls check JSON mismatch:\ncli:\n%s\ncheck:\n%s", cliJSON, checkJSON)
			assert.Truef(t, bytes.Equal(cliJSON, lspJSON), "bqlint --resolve vs bqpls serve publishDiagnostics JSON mismatch:\ncli:\n%s\nlsp:\n%s", cliJSON, lspJSON)

			if tc.wantEmpty {
				assert.Empty(t, normCLI)
				assert.True(t, bytes.Equal([]byte("[]"), cliJSON), "expected empty JSON array [], got %s", cliJSON)
				assert.True(t, bytes.Equal([]byte("[]"), lspJSON), "expected empty JSON array [], got %s", lspJSON)
				assert.Equal(t, 0, bqlintCode)
				assert.Equal(t, 0, checkCode)

				return
			}

			gotCodes := make(map[string]string, len(normCLI))
			gotCounts := make(map[string]int, len(normCLI))
			for _, d := range normCLI {
				gotCodes[d.Code] = d.Severity
				gotCounts[d.Code]++
			}
			for _, want := range tc.wantCodes {
				_, found := gotCodes[want]
				assert.True(t, found, "expected diagnostic code %s in %s; got=%v", want, tc.name, normCLI)
			}
			for code, wantCount := range tc.wantCodeCounts {
				assert.Equal(t, wantCount, gotCounts[code], "unexpected count for %s in %s; got=%v", code, tc.name, normCLI)
			}
			for code, wantSev := range tc.wantSeverity {
				assert.Equal(t, wantSev, gotCodes[code], "unexpected severity for %s in %s", code, tc.name)
			}
		})
	}
}

func normalizeParityCLIFindings(findings []lintcli.Finding) []normalizedParityDiag {
	out := make([]normalizedParityDiag, 0, len(findings))
	for _, f := range findings {
		out = append(out, normalizedParityDiag{
			Code:      f.Code,
			Severity:  f.Severity,
			StartLine: f.Line - 1,
			StartChar: f.Column - 1,
			EndLine:   f.EndLine - 1,
			EndChar:   f.EndColumn - 1,
			Message:   f.Message,
		})
	}

	return out
}

func normalizeParityLSPDiags(t *testing.T, diags []lsp.Diagnostic) []normalizedParityDiag {
	t.Helper()

	out := make([]normalizedParityDiag, 0, len(diags))
	for _, d := range diags {
		out = append(out, normalizedParityDiag{
			Code:      d.Code,
			Severity:  parityLSPSeverityLabel(d.Severity),
			StartLine: d.Range.Start.Line,
			StartChar: d.Range.Start.Character,
			EndLine:   d.Range.End.Line,
			EndChar:   d.Range.End.Character,
			Message:   d.Message,
		})
	}

	return out
}

func parityLSPSeverityLabel(sev lsp.DiagnosticSeverity) string {
	switch sev {
	case lsp.SeverityError:
		return "error"
	case lsp.SeverityWarning:
		return "warning"
	case lsp.SeverityInformation:
		return "info"
	case lsp.SeverityHint:
		return "hint"
	default:
		return "warning"
	}
}

func writeParityFile(t *testing.T, path, content string) {
	t.Helper()
	writeParityBytes(t, path, []byte(content))
}

func writeParityBytes(t *testing.T, path string, data []byte) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func writeParitySchemas(t *testing.T, schemaDir string) {
	t.Helper()

	schemas := map[string]string{
		"proj.ds.users.json": `{
  "kind": "bigquery#table",
  "id": "proj:ds.users",
  "tableReference": {"projectId": "proj", "datasetId": "ds", "tableId": "users"},
  "type": "TABLE",
  "schema": {
    "fields": [
      {"name": "user_id", "type": "INT64", "mode": "REQUIRED"},
      {"name": "country", "type": "STRING", "mode": "NULLABLE"},
      {"name": "tags", "type": "STRING", "mode": "REPEATED"}
    ]
  }
}`,
		"proj.ds.orders.json": `{
  "kind": "bigquery#table",
  "id": "proj:ds.orders",
  "tableReference": {"projectId": "proj", "datasetId": "ds", "tableId": "orders"},
  "type": "TABLE",
  "requirePartitionFilter": true,
  "timePartitioning": {"type": "DAY", "field": "order_dt", "requirePartitionFilter": true},
  "clustering": {"fields": ["customer_id", "order_status"]},
  "schema": {
    "fields": [
      {"name": "order_id", "type": "INT64", "mode": "REQUIRED"},
      {"name": "user_id", "type": "INT64", "mode": "NULLABLE"},
      {"name": "customer_id", "type": "INT64", "mode": "REQUIRED"},
      {"name": "order_dt", "type": "DATE", "mode": "REQUIRED"},
      {"name": "order_status", "type": "STRING", "mode": "NULLABLE"}
    ]
  }
}`,
		"proj.ds.events.json": `{
  "kind": "bigquery#table",
  "id": "proj:ds.events",
  "tableReference": {"projectId": "proj", "datasetId": "ds", "tableId": "events"},
  "type": "TABLE",
  "timePartitioning": {"type": "DAY", "field": "event_dt"},
  "schema": {
    "fields": [
      {"name": "event_id", "type": "STRING", "mode": "REQUIRED"},
      {"name": "event_dt", "type": "DATE", "mode": "REQUIRED"}
    ]
  }
}`,
		"proj.ds.ext_raw.json": `{
  "kind": "bigquery#table",
  "id": "proj:ds.ext_raw",
  "tableReference": {"projectId": "proj", "datasetId": "ds", "tableId": "ext_raw"},
  "type": "EXTERNAL",
  "externalDataConfiguration": {"sourceFormat": "PARQUET", "sourceUris": ["gs://bqlint/ext/*.parquet"]},
  "schema": {
    "fields": [
      {"name": "event_id", "type": "STRING", "mode": "REQUIRED"},
      {"name": "payload", "type": "STRING", "mode": "NULLABLE"}
    ]
  }
}`,
		"proj.ds.items.json": `{
  "kind": "bigquery#table",
  "id": "proj:ds.items",
  "tableReference": {"projectId": "proj", "datasetId": "ds", "tableId": "items"},
  "type": "TABLE",
  "schema": {
    "fields": [
      {"name": "item_id", "type": "INT64", "mode": "REQUIRED"},
      {"name": "user_id", "type": "INT64", "mode": "NULLABLE"},
      {"name": "price", "type": "FLOAT64", "mode": "NULLABLE"}
    ]
  }
}`,
		"proj.ds.stg.json": `{
  "kind": "bigquery#table",
  "id": "proj:ds.stg",
  "tableReference": {"projectId": "proj", "datasetId": "ds", "tableId": "stg"},
  "type": "TABLE",
  "schema": {
    "fields": [
      {"name": "order_id", "type": "INT64", "mode": "REQUIRED"},
      {"name": "user_id", "type": "INT64", "mode": "NULLABLE"},
      {"name": "order_dt", "type": "DATE", "mode": "REQUIRED"}
    ]
  }
}`,
	}

	for name, body := range schemas {
		writeParityFile(t, filepath.Join(schemaDir, name), body)
	}
}
