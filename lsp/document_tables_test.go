package lsp_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/lsp"
)

func writeTableSchema(t *testing.T, dir, table, extra string, fields []string) {
	t.Helper()

	body := fmt.Sprintf(`{"tableReference": {"projectId": "my-proj", "datasetId": "analytics", "tableId": %q}, "type": "TABLE"%s,
		"schema": {"fields": [%s]}}`, table, extra, strings.Join(fields, ","))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "my-proj.analytics."+table+".json"), []byte(body), 0o600))
}

func startDocumentTablesServer(t *testing.T, schemaDir, wsDir, text string) (*testClient, string) {
	t.Helper()

	initOpts, err := json.Marshal(map[string]any{
		"defaultProject": "my-proj", "defaultDataset": "analytics",
		"schemaDirs": []string{schemaDir}, "bigqueryApiEnabled": false,
	})
	require.NoError(t, err)

	c := startTestServer(t, lsp.ServerOptions{})
	resp := c.call("initialize", lsp.InitializeParams{RootURI: costFileURI(wsDir), InitializationOptions: initOpts})
	require.Nil(t, resp.Error)

	var init lsp.InitializeResult
	require.NoError(t, json.Unmarshal(resp.Result, &init))
	require.NotNil(t, init.Capabilities.Experimental)
	require.True(t, init.Capabilities.Experimental.BQPLSDocumentTables)
	c.notify("initialized", map[string]any{})

	uri := costFileURI(filepath.Join(wsDir, "q.sql"))
	c.notify("textDocument/didOpen", lsp.DidOpenTextDocumentParams{
		TextDocument: lsp.TextDocumentItem{URI: uri, LanguageID: "bqlang", Version: 1, Text: text},
	})

	return c, uri
}

func documentTables(t *testing.T, c *testClient, uri string, extra []string) (lsp.DocumentTablesResult, *lsp.ResponseError) {
	t.Helper()

	resp := c.call("bqpls/documentTables", lsp.DocumentTablesParams{
		TextDocument: lsp.TextDocumentIdentifier{URI: uri}, ExtraRefs: extra,
	})
	if resp.Error != nil {
		return lsp.DocumentTablesResult{}, resp.Error
	}

	var out lsp.DocumentTablesResult
	require.NoError(t, json.Unmarshal(resp.Result, &out))

	return out, nil
}

func TestDocumentTablesRolesAndExclusions(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	schemaDir := filepath.Join(wsDir, "schemas")
	require.NoError(t, os.MkdirAll(schemaDir, 0o750))
	writeTableSchema(t, schemaDir, "orders", `, "timePartitioning": {"type": "DAY", "field": "order_dt"}, "requirePartitionFilter": true`, []string{
		`{"name": "order_id", "type": "INT64", "mode": "REQUIRED", "description": "Order key"}`,
		`{"name": "order_dt", "type": "DATE"}`,
		`{"name": "customer_id", "type": "STRING"}`,
		`{"name": "tags", "type": "STRING", "mode": "REPEATED"}`,
		`{"name": "items", "type": "RECORD", "mode": "REPEATED", "fields": [{"name": "sku", "type": "STRING"}]}`,
	})
	writeTableSchema(t, schemaDir, "customers", "", []string{`{"name": "customer_id", "type": "STRING"}`})

	doc := strings.Join([]string{
		"CREATE TEMP TABLE tmp AS SELECT customer_id FROM customers;",
		"WITH recent AS (SELECT * FROM orders WHERE order_dt >= '2026-01-01')",
		"SELECT r.order_id, tag FROM recent AS r INNER JOIN tmp USING (customer_id), UNNEST(r.tags) AS tag, r.items AS item;",
		"MERGE orders_fact AS t USING orders AS s ON t.order_id = s.order_id WHEN MATCHED THEN DELETE;",
		"INSERT INTO new_table (a) SELECT order_id FROM orders WHERE order_dt = '2026-01-01';",
		"SELECT * FROM ML.PREDICT(MODEL m, TABLE customers);",
	}, "\n") + "\n"

	c, uri := startDocumentTablesServer(t, schemaDir, wsDir, doc)
	res, rpcErr := documentTables(t, c, uri, []string{"customers", "other_ds.nope"})
	require.Nil(t, rpcErr)
	assert.False(t, res.Truncated)

	var got []string
	for _, e := range res.Tables {
		got = append(got, fmt.Sprintf("%d %s %s meta=%t", e.Statement, e.Role, e.Ref, e.Meta != nil))
	}

	assert.ElementsMatch(t, []string{
		"0 read my-proj.analytics.customers meta=true",
		"1 read my-proj.analytics.orders meta=true",
		"2 write my-proj.analytics.orders_fact meta=false",
		"2 read my-proj.analytics.orders_fact meta=false",
		"2 read my-proj.analytics.orders meta=true",
		"3 write my-proj.analytics.new_table meta=false",
		"3 read my-proj.analytics.orders meta=true",
		"4 read my-proj.analytics.customers meta=true",
	}, got, "the temp table, the CTE, UNNEST, the alias path r.items and the model are not tables")

	var orders *lsp.TableMetaInfo
	for _, e := range res.Tables {
		if e.Ref == "my-proj.analytics.orders" {
			orders = e.Meta
		}
	}

	require.NotNil(t, orders)
	assert.Equal(t, &lsp.TablePartitioningInfo{Kind: "time", Type: "DAY", Field: "order_dt"}, orders.Partitioning)
	assert.True(t, orders.RequirePartitionFilter)
	require.Len(t, orders.Columns, 5)
	assert.Equal(t, lsp.TableColumnInfo{Name: "order_id", Type: "INT64", Mode: "REQUIRED", Description: "Order key"}, orders.Columns[0])
	assert.Equal(t, []lsp.TableColumnInfo{{Name: "sku", Type: "STRING", Mode: "NULLABLE"}}, orders.Columns[4].Fields)

	require.Len(t, res.Extra, 2)
	assert.Equal(t, "my-proj.analytics.customers", res.Extra[0].Ref)
	assert.NotNil(t, res.Extra[0].Meta)
	assert.Equal(t, "my-proj.other_ds.nope", res.Extra[1].Ref)
	assert.Nil(t, res.Extra[1].Meta)
}

// TestDocumentTablesBounds crosses each bound with a control just under it.
func TestDocumentTablesBounds(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	schemaDir := filepath.Join(wsDir, "schemas")
	require.NoError(t, os.MkdirAll(schemaDir, 0o750))

	columns := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf(`{"name": "c%d", "type": "INT64"}`, i)
		}

		return out
	}
	writeTableSchema(t, schemaDir, "wide_ok", "", columns(1000))
	writeTableSchema(t, schemaDir, "wide_cut", "", columns(1001))

	tables := func(n int) string {
		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf("t%d", i)
		}

		return "SELECT 1 AS x FROM " + strings.Join(names, ", ")
	}

	doc := tables(256) + ";\n" + tables(1) + " CROSS JOIN wide_ok CROSS JOIN wide_cut;\n"
	c, uri := startDocumentTablesServer(t, schemaDir, wsDir, doc)

	var extra []string
	for range 64 {
		extra = append(extra, "t0")
	}

	res, rpcErr := documentTables(t, c, uri, extra)
	require.Nil(t, rpcErr, "64 extra refs is at the limit")
	require.Len(t, res.Tables, 256, "256 tables in the first statement fill the list")
	assert.True(t, res.Truncated, "the second statement's tables are cut")

	_, rpcErr = documentTables(t, c, uri, append(slices.Clone(extra), "t0"))
	require.NotNil(t, rpcErr)
	assert.Equal(t, lsp.ErrCodeInvalidParams, rpcErr.Code)
	assert.Contains(t, rpcErr.Message, "the limit is 64")

	// The column cap, apart from the table cap: the second statement alone.
	c2, uri2 := startDocumentTablesServer(t, schemaDir, t.TempDir(), tables(1)+" CROSS JOIN wide_ok CROSS JOIN wide_cut;\n")
	res, rpcErr = documentTables(t, c2, uri2, nil)
	require.Nil(t, rpcErr)

	byRef := map[string]*lsp.TableMetaInfo{}
	for _, e := range res.Tables {
		byRef[e.Ref] = e.Meta
	}

	require.NotNil(t, byRef["my-proj.analytics.wide_ok"])
	assert.Len(t, byRef["my-proj.analytics.wide_ok"].Columns, 1000)
	assert.False(t, byRef["my-proj.analytics.wide_ok"].ColumnsTruncated)
	require.NotNil(t, byRef["my-proj.analytics.wide_cut"])
	assert.Len(t, byRef["my-proj.analytics.wide_cut"].Columns, 1000)
	assert.True(t, byRef["my-proj.analytics.wide_cut"].ColumnsTruncated)
	assert.True(t, res.Truncated)
}

func TestDocumentTablesOmitColumns(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	schemaDir := filepath.Join(wsDir, "schemas")
	require.NoError(t, os.MkdirAll(schemaDir, 0o750))
	writeTableSchema(t, schemaDir, "orders",
		`, "timePartitioning": {"type": "DAY", "field": "dt", "requirePartitionFilter": true}, "clustering": {"fields": ["k"]}, "numRows": "12"`,
		[]string{`{"name": "dt", "type": "DATE"}`, `{"name": "k", "type": "STRING", "description": "key"}`})

	c, uri := startDocumentTablesServer(t, schemaDir, wsDir, "SELECT k FROM orders WHERE dt = CURRENT_DATE();\n")

	call := func(omit bool) (json.RawMessage, lsp.DocumentTablesResult) {
		resp := c.call("bqpls/documentTables", lsp.DocumentTablesParams{
			TextDocument: lsp.TextDocumentIdentifier{URI: uri}, ExtraRefs: []string{"orders"}, OmitColumns: omit,
		})
		require.Nil(t, resp.Error)

		var out lsp.DocumentTablesResult
		require.NoError(t, json.Unmarshal(resp.Result, &out))
		require.Len(t, out.Tables, 1)
		require.Len(t, out.Extra, 1)
		require.NotNil(t, out.Tables[0].Meta)
		require.NotNil(t, out.Extra[0].Meta)

		return resp.Result, out
	}

	_, full := call(false)
	assert.Len(t, full.Tables[0].Meta.Columns, 2, "control: columns by default")
	assert.Len(t, full.Extra[0].Meta.Columns, 2)

	raw, res := call(true)
	assert.False(t, res.Truncated, "omitted columns are not a cut")

	for _, meta := range []*lsp.TableMetaInfo{res.Tables[0].Meta, res.Extra[0].Meta} {
		assert.Nil(t, meta.Columns)
		assert.False(t, meta.ColumnsTruncated)
		assert.Equal(t, "TABLE", meta.Type)
		assert.Equal(t, &lsp.TablePartitioningInfo{Kind: "time", Type: "DAY", Field: "dt"}, meta.Partitioning)
		assert.Equal(t, []string{"k"}, meta.Clustering)
		assert.True(t, meta.RequirePartitionFilter)
		require.NotNil(t, meta.NumRows)
		assert.Equal(t, int64(12), *meta.NumRows)
	}

	assert.NotContains(t, string(raw), `"key"`, "no column text in the reply")
	assert.Contains(t, string(raw), `"columns":null`)
}

// documentTablesForStatements opens a document with one statement per table
// name and returns its documentTables reply.
func documentTablesForStatements(t *testing.T, schemaDir string, tables []string) lsp.DocumentTablesResult {
	t.Helper()

	var doc strings.Builder
	for _, name := range tables {
		fmt.Fprintf(&doc, "SELECT 1 AS x FROM %s;\n", name)
	}

	c, uri := startDocumentTablesServer(t, schemaDir, t.TempDir(), doc.String())
	res, rpcErr := documentTables(t, c, uri, nil)
	require.Nil(t, rpcErr)
	require.Len(t, res.Tables, len(tables))

	for _, e := range res.Tables {
		require.NotNil(t, e.Meta, e.Ref)
	}

	return res
}

func TestDocumentTablesReplyColumnBudget(t *testing.T) {
	t.Parallel()

	schemaDir := t.TempDir()
	columns := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf(`{"name": "c%d", "type": "INT64"}`, i)
		}

		return out
	}
	writeTableSchema(t, schemaDir, "wide", "", columns(1000))
	writeTableSchema(t, schemaDir, "wide999", "", columns(999))
	writeTableSchema(t, schemaDir, "one", "", columns(1))

	repeat := func(name string, n int) []string { return slices.Repeat([]string{name}, n) }

	t.Run("control at the budget", func(t *testing.T) {
		t.Parallel()

		// 19 × 1,000 + 999 + 1 = 20,000 columns.
		res := documentTablesForStatements(t, schemaDir, append(append(repeat("wide", 19), "wide999"), "one"))
		assert.False(t, res.Truncated)

		last := res.Tables[len(res.Tables)-1].Meta
		assert.Len(t, last.Columns, 1)
		assert.False(t, last.ColumnsTruncated)
	})

	t.Run("one column past it", func(t *testing.T) {
		t.Parallel()

		// 20 × 1,000 + 1 = 20,001 columns: the last entry is cut.
		res := documentTablesForStatements(t, schemaDir, append(repeat("wide", 20), "one"))
		assert.True(t, res.Truncated)

		for _, e := range res.Tables[:20] {
			assert.Len(t, e.Meta.Columns, 1000)
			assert.False(t, e.Meta.ColumnsTruncated)
		}

		last := res.Tables[20].Meta
		assert.Empty(t, last.Columns)
		assert.True(t, last.ColumnsTruncated)
		assert.Equal(t, "TABLE", last.Type, "a cut entry keeps the rest of its metadata")
	})
}

func TestDocumentTablesReplyTextBudget(t *testing.T) {
	t.Parallel()

	// One column whose four strings take 1 MiB, so eight entries
	// fill the 8 MiB text budget while the column counts stay far from
	// theirs.
	schemaDir := t.TempDir()
	const overhead = len("d") + len("STRING") + len("NULLABLE")
	desc := strings.Repeat("d", 1<<20-overhead)
	writeTableSchema(t, schemaDir, "described", "", []string{fmt.Sprintf(`{"name": "d", "type": "STRING", "description": %q}`, desc)})

	t.Run("control at the budget", func(t *testing.T) {
		t.Parallel()

		res := documentTablesForStatements(t, schemaDir, slices.Repeat([]string{"described"}, 8))
		assert.False(t, res.Truncated)

		for _, e := range res.Tables {
			require.Len(t, e.Meta.Columns, 1)
			assert.Len(t, e.Meta.Columns[0].Description, len(desc))
		}
	})

	t.Run("one entry past it", func(t *testing.T) {
		t.Parallel()

		res := documentTablesForStatements(t, schemaDir, slices.Repeat([]string{"described"}, 9))
		assert.True(t, res.Truncated)

		for _, e := range res.Tables[:8] {
			assert.Len(t, e.Meta.Columns, 1)
		}

		assert.Empty(t, res.Tables[8].Meta.Columns)
		assert.True(t, res.Tables[8].Meta.ColumnsTruncated)
	})

	t.Run("residual bytes after cut do not leak into later small table", func(t *testing.T) {
		t.Parallel()

		// 7 × 1 MiB + 1 × (1 MiB - 100 bytes) leaves 100 residual bytes; the next
		// described table (1 MiB) exhausts the 8 MiB budget and sets replyCut,
		// so a following tiny table (column "x", 1 byte) must still get zero columns.
		localDir := t.TempDir()
		desc1M := strings.Repeat("d", 1<<20-overhead)
		descAlmost1M := strings.Repeat("d", 1<<20-overhead-100)
		writeTableSchema(t, localDir, "big", "", []string{fmt.Sprintf(`{"name": "d", "type": "STRING", "description": %q}`, desc1M)})
		writeTableSchema(t, localDir, "almost", "", []string{fmt.Sprintf(`{"name": "d", "type": "STRING", "description": %q}`, descAlmost1M)})
		writeTableSchema(t, localDir, "tiny", "", []string{`{"name": "x", "type": "INT64"}`})

		tables := append(slices.Repeat([]string{"big"}, 7), "almost", "big", "tiny")
		res := documentTablesForStatements(t, localDir, tables)
		assert.True(t, res.Truncated)

		// First 8 tables fit completely.
		for i := range 8 {
			assert.Len(t, res.Tables[i].Meta.Columns, 1, "table %d", i)
			assert.False(t, res.Tables[i].Meta.ColumnsTruncated, "table %d", i)
		}

		// Table 8 (9th) triggers replyCut; Table 9 ("tiny") must NOT sneak columns past the cut.
		assert.Empty(t, res.Tables[8].Meta.Columns)
		assert.True(t, res.Tables[8].Meta.ColumnsTruncated)
		assert.Empty(t, res.Tables[9].Meta.Columns, "later small table must emit zero columns after reply budget cut")
		assert.True(t, res.Tables[9].Meta.ColumnsTruncated)
	})
}

func TestDocumentTablesUnparsedStatementFallback(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	schemaDir := filepath.Join(wsDir, "schemas")
	require.NoError(t, os.MkdirAll(schemaDir, 0o750))
	writeTableSchema(t, schemaDir, "orders", "", []string{`{"name": "order_id", "type": "INT64"}`})
	writeTableSchema(t, schemaDir, "customers", "", []string{`{"name": "customer_id", "type": "STRING"}`})

	doc := strings.Join([]string{
		"SELECT 1;",
		"WITH cte AS (SELECT order_id FROM orders)",
		"SELECT CASE WHEN order_id > 0 FROM cte JOIN customers",
	}, "\n") + "\n"

	c, uri := startDocumentTablesServer(t, schemaDir, wsDir, doc)
	res, rpcErr := documentTables(t, c, uri, nil)
	require.Nil(t, rpcErr)

	var got []string
	for _, e := range res.Tables {
		got = append(got, fmt.Sprintf("%d %s %s meta=%t", e.Statement, e.Role, e.Ref, e.Meta != nil))
	}

	assert.ElementsMatch(t, []string{
		"1 read my-proj.analytics.orders meta=true",
		"1 read my-proj.analytics.customers meta=true",
	}, got)
}
