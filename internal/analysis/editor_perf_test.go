package analysis

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
)

// perfPresentEvery makes every perfPresentEvery-th table exist in the disk
// cache; every other referenced table is a catalog miss.
const perfPresentEvery = 30

// perfStatementLine renders statement i of the editor workload document. It
// mirrors the buffer bqui's profiling driver types into.
func perfStatementLine(i int) string {
	return fmt.Sprintf("SELECT col_%d, SUM(x) AS s FROM `proj.ds.table_%d` WHERE y > %d GROUP BY 1;", i, i, i)
}

// perfDocument returns n statements, one per line. With jinja set, every tenth
// statement is wrapped in an {% if %}/{% else %} block so the document has
// secondary branches.
func perfDocument(n int, jinja bool) string {
	var b strings.Builder
	for i := range n {
		if i > 0 {
			b.WriteByte('\n')
		}

		if jinja && i%10 == 0 {
			b.WriteString("{% if flag %}\n")
			b.WriteString(perfStatementLine(i))
			b.WriteString("\n{% else %}\n")
			b.WriteString(strings.Replace(perfStatementLine(i), "SUM(x)", "MAX(x)", 1))
			b.WriteString("\n{% endif %}")

			continue
		}

		b.WriteString(perfStatementLine(i))
	}

	return b.String()
}

// perfTableHandler serves BigQuery REST tables.get for proj.ds.table_N with
// the columns the workload statements reference.
func perfTableHandler(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
	num, err := strconv.Atoi(strings.TrimPrefix(name, "table_"))
	if err != nil || !strings.HasPrefix(name, "table_") {
		w.WriteHeader(http.StatusNotFound)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"tableReference": map[string]string{"projectId": "proj", "datasetId": "ds", "tableId": name},
		"type":           "TABLE",
		"schema": map[string]any{"fields": []map[string]string{
			{"name": "col_" + strconv.Itoa(num), "type": "INT64"},
			{"name": "x", "type": "INT64"},
			{"name": "y", "type": "INT64"},
		}},
	})
}

func perfOptions(cacheDir string, apiEnabled bool) *bqconfig.LSPOptions {
	opts := bqconfig.DefaultLSPOptions()
	opts.DefaultProject = "proj"
	opts.DefaultDataset = "ds"
	opts.CacheDir = cacheDir
	opts.BigQueryAPIEnabled = apiEnabled

	return opts
}

// seedPerfDiskCache fetches every perfPresentEvery-th table of an n-statement
// document through a REST-backed Store so the rows land in cacheDir.
func seedPerfDiskCache(tb testing.TB, cacheDir string, n int, now func() time.Time) {
	tb.Helper()

	var tables []int
	for i := 0; i < n; i += perfPresentEvery {
		tables = append(tables, i)
	}

	seedPerfTables(tb, cacheDir, now, tables...)
}

// seedPerfTables writes proj.ds.table_N for each N into the disk cache in
// cacheDir, the way another bqpls process would.
func seedPerfTables(tb testing.TB, cacheDir string, now func() time.Time, tables ...int) {
	tb.Helper()

	srv := httptest.NewServer(http.HandlerFunc(perfTableHandler))
	defer srv.Close()

	rest := catalog.NewRestClient(
		catalog.WithBaseURL(srv.URL),
		catalog.WithTokenProvider(func(context.Context) (string, error) { return "tok", nil }),
	)

	seeder, err := catalog.NewStore(perfOptions(cacheDir, true), catalog.WithRestClient(rest), catalog.WithClock(now))
	require.NoError(tb, err)

	for _, i := range tables {
		ref := catalog.TableRef{Project: "proj", Dataset: "ds", Table: "table_" + strconv.Itoa(i)}
		_, ok := seeder.WaitForTable(context.Background(), ref, 10*time.Second)
		require.True(tb, ok, "seed %s", ref.FullName())
	}

	require.NoError(tb, seeder.Close())
}

var perfGoroutinesCreated = []metrics.Sample{{Name: "/sched/goroutines-created:goroutines"}}

func perfReadGoroutinesCreated() uint64 {
	metrics.Read(perfGoroutinesCreated)
	if perfGoroutinesCreated[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}

	return perfGoroutinesCreated[0].Value.Uint64()
}

type perfCounters struct {
	store      catalog.StoreStats
	parses     uint64
	analyses   uint64
	goroutines uint64
	// suggestionChecks counts catalog changes tested against suggestion
	// targets (Engine.suggestionChecks).
	suggestionChecks uint64
}

func readPerfCounters(eng *Engine, store *catalog.Store) perfCounters {
	return perfCounters{
		store:      store.Stats(),
		parses:     eng.freshParses.Load(),
		analyses:   eng.freshAnalyses.Load(),
		goroutines: perfReadGoroutinesCreated(),

		suggestionChecks: eng.suggestionChecks.Load(),
	}
}

// BenchmarkEditorLargeDocument measures one editor keystroke: a ranged insert
// after col_<mid>, then Diagnostics and DocumentCost, which is the work the
// language server does for each didChange. The catalog is a disk cache
// written by another Store, opened with the BigQuery API disabled, so table
// misses stay misses.
func BenchmarkEditorLargeDocument(b *testing.B) {
	cases := []struct {
		name   string
		n      int
		jinja  bool
		insert string
	}{
		{name: "stmts=3000/insert=x", n: 3000, insert: "x"},
		{name: "stmts=3000/insert=space", n: 3000, insert: " "},
		{name: "stmts=100/insert=x", n: 100, insert: "x"},
		{name: "jinja/stmts=300/insert=x", n: 300, jinja: true, insert: "x"},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			benchmarkEditorKeystroke(b, tc.n, tc.jinja, tc.insert)
		})
	}
}

func benchmarkEditorKeystroke(b *testing.B, n int, jinja bool, insert string) {
	fixed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	now := func() time.Time { return fixed }
	cacheDir := b.TempDir()
	seedPerfDiskCache(b, cacheDir, n, now)

	opts := perfOptions(cacheDir, false)
	store, err := catalog.NewStore(opts, catalog.WithClock(now))
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close() })

	eng, err := NewEngine(store, opts)
	require.NoError(b, err)

	text := perfDocument(n, jinja)
	marker := fmt.Sprintf("col_%d,", n/2)
	off := strings.Index(text, marker) + len(marker) - 1
	pos := syntax.NewLineIndex(text).PositionAt(off)
	change := []syntax.TextChange{{Range: &syntax.Range{Start: pos, End: pos}, Text: insert}}

	const uri = "untitled:editor_perf.sql"
	ctx := b.Context()
	eng.OpenDocument(uri, text, 1, nil)
	_, err = eng.Diagnostics(ctx, uri)
	require.NoError(b, err)

	version := 1
	before := readPerfCounters(eng, store)
	b.ReportAllocs()

	for b.Loop() {
		version++
		require.NoError(b, eng.ChangeDocument(uri, version, change))
		_, err = eng.Diagnostics(ctx, uri)
		require.NoError(b, err)
		_, err = eng.DocumentCost(ctx, uri)
		require.NoError(b, err)
	}

	after := readPerfCounters(eng, store)
	ops := float64(b.N)
	b.ReportMetric(float64(after.store.DiskTableQueries-before.store.DiskTableQueries)/ops, "diskq/op")
	b.ReportMetric(float64(after.store.GetTableCalls-before.store.GetTableCalls)/ops, "gettable/op")
	b.ReportMetric(float64(after.goroutines-before.goroutines)/ops, "goroutines/op")
	b.ReportMetric(float64(after.parses-before.parses)/ops, "parsed/op")
	b.ReportMetric(float64(after.analyses-before.analyses)/ops, "analyzed/op")

	runtime.GC()
	runtime.GC()

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	b.ReportMetric(float64(ms.HeapAlloc)/(1<<20), "heapMB")
}

// perfMultilineDocument returns n realistic ~25-line BigQuery statements
// (~3,000 lines for n=120), matching bqui's 3,000-line / 120-statement
// profiling buffer.
func perfMultilineDocument(n int) string {
	var b strings.Builder
	for i := range n {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, `-- Statement %d
WITH base_%d AS (
  SELECT
    col_%d,
    x,
    y,
    x + y AS total_xy,
    CASE
      WHEN y > %d THEN 'high'
      WHEN y > 0 THEN 'med'
      ELSE 'low'
    END AS bucket
  FROM `+"`proj.ds.table_%d`"+`
  WHERE
    y >= %d
    AND x IS NOT NULL
)
SELECT
  col_%d,
  bucket,
  SUM(x) AS sum_x,
  SUM(total_xy) AS sum_xy,
  COUNT(*) AS row_cnt
FROM base_%d
GROUP BY 1, 2
ORDER BY 1;
`, i, i, i, i, i, i, i, i)
	}

	return b.String()
}

// BenchmarkEditorDidChange300x120 measures typing single-character inserts
// into a 3,000-line (120-statement) buffer, both for handleDidChange
// (ChangeDocument + Diagnostics + DocumentCost) and with incremental
// SemanticTokensFullDelta per keystroke.
func BenchmarkEditorDidChange300x120(b *testing.B) {
	b.Run("didChange", func(b *testing.B) {
		benchmarkEditorDidChange120(b, false)
	})
	b.Run("didChange+semanticTokensDelta", func(b *testing.B) {
		benchmarkEditorDidChange120(b, true)
	})
}

func benchmarkEditorDidChange120(b *testing.B, withSemTokDelta bool) {
	const stmts = 120

	fixed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	now := func() time.Time { return fixed }
	cacheDir := b.TempDir()
	seedPerfDiskCache(b, cacheDir, stmts, now)

	opts := perfOptions(cacheDir, false)
	store, err := catalog.NewStore(opts, catalog.WithClock(now))
	require.NoError(b, err)
	b.Cleanup(func() { _ = store.Close() })

	eng, err := NewEngine(store, opts)
	require.NoError(b, err)

	text := perfMultilineDocument(stmts)
	marker := fmt.Sprintf("col_%d,", stmts/2)
	off := strings.Index(text, marker) + len(marker) - 1
	pos := syntax.NewLineIndex(text).PositionAt(off)
	change := []syntax.TextChange{{Range: &syntax.Range{Start: pos, End: pos}, Text: "x"}}

	const uri = "untitled:didchange_300x120.sql"
	ctx := b.Context()
	require.NoError(b, eng.OpenDocument(uri, text, 1, nil))
	_, err = eng.Diagnostics(ctx, uri)
	require.NoError(b, err)

	var prevResultID string
	if withSemTokDelta {
		res, semErr := eng.SemanticTokensFull(ctx, uri)
		require.NoError(b, semErr)
		prevResultID = res.ResultID
	}

	version := 1
	b.ReportAllocs()

	for b.Loop() {
		version++
		require.NoError(b, eng.ChangeDocument(uri, version, change))
		_, err = eng.Diagnostics(ctx, uri)
		require.NoError(b, err)
		_, err = eng.DocumentCost(ctx, uri)
		require.NoError(b, err)
		if withSemTokDelta {
			delta, semErr := eng.SemanticTokensFullDelta(ctx, uri, prevResultID)
			require.NoError(b, semErr)
			prevResultID = delta.ResultID
		}
	}
}
