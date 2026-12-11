package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func TestExtractSingleViewBaseTable(t *testing.T) {
	t.Parallel()

	viewRef := TableRef{Project: "view-proj", Dataset: "v_ds", Table: "v_orders"}

	tests := []struct {
		name    string
		query   string
		wantRef TableRef
		wantOK  bool
	}{
		{
			name:    "simple backticked full ref",
			query:   "SELECT id, dt FROM `raw-proj.raw_ds.orders` WHERE dt >= '2025-01-01'",
			wantRef: TableRef{Project: "raw-proj", Dataset: "raw_ds", Table: "orders"},
			wantOK:  true,
		},
		{
			name:    "separately backticked segments",
			query:   "SELECT * FROM `raw-proj`.`raw_ds`.`orders`",
			wantRef: TableRef{Project: "raw-proj", Dataset: "raw_ds", Table: "orders"},
			wantOK:  true,
		},
		{
			name:    "unquoted hyphenated project",
			query:   "SELECT * FROM my-raw-proj.raw_ds.orders",
			wantRef: TableRef{Project: "my-raw-proj", Dataset: "raw_ds", Table: "orders"},
			wantOK:  true,
		},
		{
			name:    "dataset qualified uses default project",
			query:   "SELECT * FROM raw_ds.orders",
			wantRef: TableRef{Project: "def-proj", Dataset: "raw_ds", Table: "orders"},
			wantOK:  true,
		},
		{
			name:    "ignores EXTRACT and TRIM FROM inside expressions",
			query:   "SELECT EXTRACT(YEAR FROM event_date) AS y, TRIM(LEADING 'x' FROM name), SUBSTRING(code FROM 1 FOR 3) FROM `raw-proj.raw_ds.orders`",
			wantRef: TableRef{Project: "raw-proj", Dataset: "raw_ds", Table: "orders"},
			wantOK:  true,
		},
		{
			name:    "CTE referencing single base table",
			query:   "WITH filtered AS (SELECT * FROM `raw-proj.raw_ds.orders` WHERE active = TRUE) SELECT * FROM filtered",
			wantRef: TableRef{Project: "raw-proj", Dataset: "raw_ds", Table: "orders"},
			wantOK:  true,
		},
		{
			name:    "UNNEST alongside single base table",
			query:   "SELECT o.id, item FROM `raw-proj.raw_ds.orders` o, UNNEST(o.items) AS item",
			wantRef: TableRef{Project: "raw-proj", Dataset: "raw_ds", Table: "orders"},
			wantOK:  true,
		},
		{
			name:   "JOIN returns false",
			query:  "SELECT * FROM `raw-proj.raw_ds.orders` o JOIN `raw-proj.raw_ds.customers` c ON o.cid = c.id",
			wantOK: false,
		},
		{
			name:   "comma join of two tables returns false",
			query:  "SELECT * FROM `raw-proj.raw_ds.orders`, `raw-proj.raw_ds.customers`",
			wantOK: false,
		},
		{
			name:   "table valued function returns false",
			query:  "SELECT * FROM `raw-proj.raw_ds.orders_tvf`(10)",
			wantOK: false,
		},
		{
			name:   "oversized query exceeds bound",
			query:  "SELECT * FROM `raw-proj.raw_ds.orders` -- " + strings.Repeat("x", maxViewQueryExtractBytes),
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok := extractSingleViewBaseTable(tc.query, "def-proj", "def_ds", viewRef)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.Equal(t, tc.wantRef, got)
			}
		})
	}
}

func TestExtractViewBaseTables(t *testing.T) {
	t.Parallel()

	viewRef := TableRef{Project: "view-proj", Dataset: "v_ds", Table: "v_orders"}
	ref := func(p, d, tbl string) TableRef { return TableRef{Project: p, Dataset: d, Table: tbl} }

	tests := []struct {
		name  string
		query string
		want  []TableRef
	}{
		{
			name: "FROM, JOIN and comma lists, duplicates collapsed",
			query: "SELECT * FROM `raw-proj.raw_ds.orders` o JOIN customers c ON o.cid = c.id, `raw-proj.raw_ds.items` " +
				"WHERE o.id IN (SELECT id FROM `raw-proj.raw_ds.orders`)",
			want: []TableRef{ref("raw-proj", "raw_ds", "orders"), ref("def-proj", "def_ds", "customers"), ref("raw-proj", "raw_ds", "items")},
		},
		{
			name:  "CTE names excluded",
			query: "WITH f AS (SELECT * FROM `raw-proj.raw_ds.orders`) SELECT * FROM f JOIN `raw-proj.raw_ds.items` USING (id)",
			want:  []TableRef{ref("raw-proj", "raw_ds", "orders"), ref("raw-proj", "raw_ds", "items")},
		},
		{
			name:  "UNNEST skipped",
			query: "SELECT * FROM `raw-proj.raw_ds.orders` o, UNNEST(o.items) AS item",
			want:  []TableRef{ref("raw-proj", "raw_ds", "orders")},
		},
		{
			name:  "domain-scoped project",
			query: "SELECT * FROM `example.com:proj.ds.t`",
			want:  []TableRef{ref("example.com:proj", "ds", "t")},
		},
		{
			name:  "the view itself is not its own base",
			query: "SELECT * FROM `view-proj.v_ds.v_orders` UNION ALL SELECT * FROM `raw-proj.raw_ds.orders`",
			want:  []TableRef{ref("raw-proj", "raw_ds", "orders")},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok := extractViewBaseTables(tc.query, "def-proj", "def_ds", viewRef)
			require.True(t, ok)
			assert.Equal(t, tc.want, got)
		})
	}

	// Table-valued functions, array paths and INFORMATION_SCHEMA.
	for _, tc := range []struct {
		query string
		want  []TableRef
	}{
		{"SELECT * FROM `raw-proj.raw_ds.orders` JOIN `raw-proj.raw_ds.fn`(1) f ON TRUE", []TableRef{ref("raw-proj", "raw_ds", "orders")}},
		{"SELECT * FROM ML.PREDICT(MODEL `p.d.m`, TABLE `p.d.a`)", []TableRef{ref("p", "d", "a")}},
		{"SELECT * FROM GAP_FILL(TABLE `p.d.a`, ts_column => 'ts', bucket_width => INTERVAL 1 HOUR)", []TableRef{ref("p", "d", "a")}},
		{"SELECT * FROM APPENDS(TABLE `p.d.a`, NULL, NULL)", []TableRef{ref("p", "d", "a")}},
		{"SELECT * FROM `p.d.a` t, t.arr AS x", []TableRef{ref("p", "d", "a")}},
		{"SELECT * FROM `p.d.a` t CROSS JOIN t.arr", []TableRef{ref("p", "d", "a")}},
		{"SELECT * FROM `p.d.a` CROSS JOIN a.arr", []TableRef{ref("p", "d", "a")}},
		{"SELECT * FROM `region-us`.INFORMATION_SCHEMA.JOBS JOIN `p.d.a` USING (id)", []TableRef{ref("p", "d", "a")}},
		{"SELECT * FROM `p.d.events_*` WHERE _TABLE_SUFFIX > '2026'", []TableRef{ref("p", "d", "events_*")}},
		// Control: a table in another dataset is a base, not an array path.
		{"SELECT * FROM `p.d.a` t JOIN other.b USING (id)", []TableRef{ref("p", "d", "a"), ref("def-proj", "other", "b")}},
	} {
		got, ok := extractViewBaseTables(tc.query, "def-proj", "def_ds", viewRef)
		require.True(t, ok, tc.query)
		assert.Equal(t, tc.want, got, tc.query)
	}

	// The single-table probe keeps failing on a table-valued function.
	_, ok := extractSingleViewBaseTable("SELECT * FROM ML.PREDICT(MODEL `p.d.m`, TABLE `p.d.a`)", "def-proj", "def_ds", viewRef)
	assert.False(t, ok)

	// The base cap: 16 bases pass, 17 fail.
	manyBases := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = fmt.Sprintf("SELECT * FROM `raw-proj.raw_ds.t%02d`", i)
		}

		return strings.Join(parts, " UNION ALL ")
	}
	got, ok2 := extractViewBaseTables(manyBases(16), "def-proj", "def_ds", viewRef)
	require.True(t, ok2, "control: exactly the cap")
	assert.Len(t, got, 16)
	_, ok = extractViewBaseTables(manyBases(17), "def-proj", "def_ds", viewRef)
	assert.False(t, ok, "one base past the cap")
}

func TestExternalMetadataBoundsTableCapAndRowCap(t *testing.T) {
	t.Parallel()

	extRef := TableRef{Project: "meta-proj", Dataset: "meta_ds", Table: "cols_snap"}

	makeRows := func(n int) []map[string]any {
		rows := make([]map[string]any, 0, n)
		for i := range n {
			rows = append(rows, map[string]any{
				"f": []map[string]any{
					{"v": "raw-proj"},
					{"v": "raw_ds"},
					{"v": fmt.Sprintf("tbl_%02d", i)},
					{"v": "event_date"},
					{"v": "YES"},
					{"v": nil},
				},
			})
		}

		return rows
	}

	t.Run("table cap control under bound vs crossing bound", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name          string
			serverTables  int
			maxTables     int
			wantLoaded    int
			wantTruncated bool
		}{
			{name: "control at exact cap", serverTables: 4, maxTables: 4, wantLoaded: 4, wantTruncated: false},
			{name: "exceeds table cap", serverTables: 6, maxTables: 4, wantLoaded: 4, wantTruncated: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/queries") {
						_ = json.NewEncoder(w).Encode(map[string]any{
							"jobComplete": true,
							"rows":        makeRows(tc.serverTables),
						})
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}))
				t.Cleanup(srv.Close)

				opts := bqconfig.DefaultLSPOptions()
				opts.DefaultProject = "billing-proj"
				opts.BigQueryAPIEnabled = true
				opts.CacheDir = t.TempDir()
				opts.ExternalInfoSchemaColumnsID = extRef.FullName()
				opts.ExternalInfoSchemaColumnsPartition = "updated_at"

				rest := NewRestClient(
					WithBaseURL(srv.URL),
					WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
				)

				store, err := NewStore(opts, WithRestClient(rest), withExternalMetadataMaxTables(tc.maxTables))
				require.NoError(t, err)
				t.Cleanup(func() { _ = store.Close() })

				store.waitForExternalMetadata(t.Context(), 3*time.Second)

				store.mu.RLock()
				loadedCount := len(store.extMeta.layouts)
				truncated := store.extMeta.truncated
				store.mu.RUnlock()

				assert.Equal(t, tc.wantLoaded, loadedCount)
				assert.Equal(t, tc.wantTruncated, truncated)
			})
		}
	})

	t.Run("row cap control under bound vs crossing bound", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name          string
			maxRows       int
			pageToken     string
			wantLoaded    int
			wantTruncated bool
		}{
			{name: "control under row cap", maxRows: 5, pageToken: "", wantLoaded: 4, wantTruncated: false},
			{name: "crosses row cap", maxRows: 3, pageToken: "next-page", wantLoaded: 3, wantTruncated: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/queries") {
						_ = json.NewEncoder(w).Encode(map[string]any{
							"jobComplete": true,
							"pageToken":   tc.pageToken,
							"jobReference": map[string]any{
								"projectId": "billing-proj",
								"jobId":     "job-1",
							},
							"rows": makeRows(4),
						})
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}))
				t.Cleanup(srv.Close)

				opts := bqconfig.DefaultLSPOptions()
				opts.DefaultProject = "billing-proj"
				opts.BigQueryAPIEnabled = true
				opts.CacheDir = t.TempDir()
				opts.ExternalInfoSchemaColumnsID = extRef.FullName()

				rest := NewRestClient(
					WithBaseURL(srv.URL),
					WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
				)

				store, err := NewStore(opts, WithRestClient(rest), withExternalMetadataMaxRows(tc.maxRows))
				require.NoError(t, err)
				t.Cleanup(func() { _ = store.Close() })

				store.waitForExternalMetadata(t.Context(), 3*time.Second)

				store.mu.RLock()
				loadedCount := len(store.extMeta.layouts)
				truncated := store.extMeta.truncated
				store.mu.RUnlock()

				assert.Equal(t, tc.wantLoaded, loadedCount)
				assert.Equal(t, tc.wantTruncated, truncated)
			})
		}
	})
}
