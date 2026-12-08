package analysis_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/analysis"
	"github.com/paulourio/bqlang/internal/syntax"
)

func TestTablePathCompletionPositiveCacheMatchAndExternalFallback(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.RWMutex
		datasets = []string{"analytics", "billing"}
		tables   = []string{"events", "users"}
		dsHits   atomic.Int32
		tblHits  atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/curated-proj/datasets":
			dsHits.Add(1)
			mu.RLock()
			dsCopy := slices.Clone(datasets)
			mu.RUnlock()

			type item struct {
				DatasetReference catalog.DatasetRef `json:"datasetReference"`
			}
			var resp struct {
				Datasets []item `json:"datasets"`
			}
			for _, d := range dsCopy {
				resp.Datasets = append(resp.Datasets, item{
					DatasetReference: catalog.DatasetRef{Project: "curated-proj", Dataset: d},
				})
			}
			_ = json.NewEncoder(w).Encode(resp)

		case "/projects/curated-proj/datasets/analytics/tables":
			tblHits.Add(1)
			mu.RLock()
			tblCopy := slices.Clone(tables)
			mu.RUnlock()

			type item struct {
				TableReference catalog.TableRef `json:"tableReference"`
				Type           string           `json:"type"`
			}
			var resp struct {
				Tables []item `json:"tables"`
			}
			for _, tbl := range tblCopy {
				resp.Tables = append(resp.Tables, item{
					TableReference: catalog.TableRef{Project: "curated-proj", Dataset: "analytics", Table: tbl},
					Type:           "TABLE",
				})
			}
			_ = json.NewEncoder(w).Encode(resp)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "curated-proj"
	opts.BigQueryAPIEnabled = true
	opts.CacheDir = t.TempDir()
	opts.ProjectCacheTTLSeconds = map[string]int{"curated-proj": 7 * 86400}

	store, err := catalog.NewStore(
		opts,
		catalog.WithRestClient(catalog.NewRestClient(
			catalog.WithBaseURL(srv.URL),
			catalog.WithHTTPClient(srv.Client()),
			catalog.WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
		)),
	)
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	engine, err := analysis.NewEngine(store, opts)
	require.NoError(t, err)

	docCfg := &analysis.DocumentConfig{Store: store, Options: opts}
	completeAtEnd := func(uri, sql string) *analysis.CompletionList {
		engine.OpenDocument(uri, sql, 1, docCfg)
		defer engine.CloseDocument(uri)

		lines := strings.Split(sql, "\n")
		lastLine := len(lines) - 1
		col := len(lines[lastLine])
		list, compErr := engine.Complete(t.Context(), uri, syntax.Position{Line: lastLine, Character: col})
		require.NoError(t, compErr)
		require.NotNil(t, list)
		return list
	}

	collectLabels := func(list *analysis.CompletionList) []string {
		out := make([]string, 0, len(list.Items))
		for _, it := range list.Items {
			out = append(out, it.Label)
		}
		return out
	}

	// 1. Initial discovery populates dataset & table caches; list is marked IsIncomplete so editors re-query on uncached prefixes.
	initDS := completeAtEnd("file:///init_ds.sql", "SELECT id FROM `curated-proj.")
	assert.True(t, initDS.IsIncomplete)
	assert.Contains(t, collectLabels(initDS), "analytics")

	initTbl := completeAtEnd("file:///init_tbl.sql", "SELECT id FROM `curated-proj.analytics.")
	assert.True(t, initTbl.IsIncomplete)
	assert.Contains(t, collectLabels(initTbl), "events")

	// 2. Add newly created dataset & table externally on BigQuery.
	mu.Lock()
	datasets = append(datasets, "marketing")
	tables = append(tables, "conversions")
	mu.Unlock()

	dsBefore := dsHits.Load()
	tblBefore := tblHits.Load()

	// Positive prefix matches use the cache without hitting BigQuery.
	posDS := completeAtEnd("file:///pos_ds.sql", "SELECT id FROM curated-proj.ana")
	assert.Contains(t, collectLabels(posDS), "analytics")
	assert.Equal(t, dsBefore, dsHits.Load())

	posTbl := completeAtEnd("file:///pos_tbl.sql", "SELECT id FROM `curated-proj.analytics.ev")
	assert.Contains(t, collectLabels(posTbl), "events")
	assert.Equal(t, tblBefore, tblHits.Load())

	// CTE positive match at root table path must NOT trigger unnecessary external datasets.list recheck.
	posCTE := completeAtEnd("file:///pos_cte.sql", "WITH recent_orders AS (SELECT 1 AS id) SELECT id FROM recent_o")
	assert.Contains(t, collectLabels(posCTE), "recent_orders")
	assert.Equal(t, dsBefore, dsHits.Load())

	// Unmatched prefixes ("no presence" in cache) check BigQuery externally and discover new objects immediately!
	missDS := completeAtEnd("file:///miss_ds.sql", "SELECT id FROM `curated-proj.mark")
	assert.Contains(t, collectLabels(missDS), "marketing")
	assert.Greater(t, dsHits.Load(), dsBefore)

	missTbl := completeAtEnd("file:///miss_tbl.sql", "SELECT id FROM `curated-proj.analytics.conv")
	assert.Contains(t, collectLabels(missTbl), "conversions")
	assert.Greater(t, tblHits.Load(), tblBefore)
}

func TestSelectAndWhereCompletionTokenFallbackAndColdTableWait(t *testing.T) {
	t.Parallel()

	t.Run("broken expression token fallback still offers FROM table columns", func(t *testing.T) {
		t.Parallel()

		opts := bqconfig.DefaultLSPOptions()
		opts.BigQueryAPIEnabled = false
		opts.CacheDir = ""

		store, err := catalog.NewStore(opts)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		store.PutTable(&catalog.TableMeta{
			Ref:  catalog.TableRef{Project: "proj-a", Dataset: "analytics", Table: "orders"},
			Type: catalog.TableTypeTable,
			Schema: []catalog.ColumnMeta{
				{Name: "account_id", Type: "INT64"},
				{Name: "amount", Type: "FLOAT64"},
			},
		})

		eng, err := analysis.NewEngine(store, opts)
		require.NoError(t, err)

		for _, tc := range []struct {
			name string
			doc  string
		}{
			{"select broken paren", "SELECT COALESCE(account_id, |\n  FROM `proj-a.analytics.orders`"},
			{"where broken paren", "SELECT account_id\n  FROM `proj-a.analytics.orders`\n WHERE (account_id = 1 AND |"},
		} {
			cursor := strings.Index(tc.doc, "|")
			src := tc.doc[:cursor] + tc.doc[cursor+1:]
			uri := "file:///fallback_" + strings.ReplaceAll(tc.name, " ", "_") + ".sql"
			eng.OpenDocument(uri, src, 1, nil)
			list, compErr := eng.Complete(t.Context(), uri, syntax.NewLineIndex(src).PositionAt(cursor))
			require.NoError(t, compErr)

			var fieldLabels []string
			for _, it := range list.Items {
				if it.Kind == analysis.CompletionKindField {
					fieldLabels = append(fieldLabels, it.Label)
				}
			}
			assert.Contains(t, fieldLabels, "account_id", tc.name)
			assert.Contains(t, fieldLabels, "amount", tc.name)
		}
	})

	t.Run("cold table schema is prewarmed and awaited for SELECT and WHERE completion", func(t *testing.T) {
		t.Parallel()

		var blockFetch atomic.Bool
		releaseCh := make(chan struct{})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if blockFetch.Load() {
				select {
				case <-releaseCh:
				case <-r.Context().Done():
					return
				}
			}

			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/projects/live-proj/datasets/analytics/tables/orders":
				time.Sleep(30 * time.Millisecond)
				_, _ = w.Write([]byte(`{
					"tableReference":{"projectId":"live-proj","datasetId":"analytics","tableId":"orders"},
					"type":"TABLE",
					"schema":{"fields":[
						{"name":"account_id","type":"INT64","mode":"REQUIRED"},
						{"name":"amount","type":"FLOAT64","mode":"NULLABLE"}
					]}
				}`))
			case "/projects/live-proj/datasets/analytics/tables/slow_tbl":
				select {
				case <-releaseCh:
				case <-r.Context().Done():
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		defer close(releaseCh)

		opts := bqconfig.DefaultLSPOptions()
		opts.DefaultProject = "live-proj"
		opts.BigQueryAPIEnabled = true
		opts.CacheDir = t.TempDir()

		store, err := catalog.NewStore(
			opts,
			catalog.WithRestClient(catalog.NewRestClient(
				catalog.WithBaseURL(srv.URL),
				catalog.WithHTTPClient(srv.Client()),
				catalog.WithTokenProvider(func(context.Context) (string, error) { return "", nil }),
			)),
		)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })

		eng, err := analysis.NewEngine(store, opts)
		require.NoError(t, err)

		docCfg := &analysis.DocumentConfig{Store: store, Options: opts}

		// Broken statement ("SELECT account_id, \n FROM ...") cannot be parsed on didOpen,
		// so Complete must prewarm and wait for the cold table schema.
		selectDoc := "SELECT account_id, |\n  FROM `live-proj.analytics.orders`"
		cursor := strings.Index(selectDoc, "|")
		selectSrc := selectDoc[:cursor] + selectDoc[cursor+1:]
		eng.OpenDocument("file:///cold_select.sql", selectSrc, 1, docCfg)

		list, compErr := eng.Complete(t.Context(), "file:///cold_select.sql", syntax.NewLineIndex(selectSrc).PositionAt(cursor))
		require.NoError(t, compErr)

		var fields []string
		for _, it := range list.Items {
			if it.Kind == analysis.CompletionKindField {
				fields = append(fields, it.Label)
			}
		}
		assert.Contains(t, fields, "account_id")
		assert.Contains(t, fields, "amount")
		assert.False(t, list.IsIncomplete)

		// Negative control: when the schema fetch outlives the caller's deadline,
		// Complete returns functions promptly and marks IsIncomplete=true so the
		// editor re-queries once the table schema arrives.
		blockFetch.Store(true)
		slowDoc := "SELECT |\n  FROM `live-proj.analytics.slow_tbl`"
		slowCur := strings.Index(slowDoc, "|")
		slowSrc := slowDoc[:slowCur] + slowDoc[slowCur+1:]
		eng.OpenDocument("file:///cold_slow.sql", slowSrc, 1, docCfg)

		shortCtx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
		defer cancel()

		slowList, slowErr := eng.Complete(shortCtx, "file:///cold_slow.sql", syntax.NewLineIndex(slowSrc).PositionAt(slowCur))
		require.NoError(t, slowErr)
		require.NotEmpty(t, slowList.Items)
		assert.True(t, slowList.IsIncomplete)
	})
}
