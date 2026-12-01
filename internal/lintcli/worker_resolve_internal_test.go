package lintcli

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/workerpool"
)

// corpusResolveArgs resolves the copied corpus in dir against its schemas
// folder, as the e2e tier-4 tests do.
func corpusResolveArgs(dir string) []string {
	return []string{"--no-cache", "--resolve", "--schema-dir", filepath.Join(dir, "schemas"), "--project", "corp-prod"}
}

// TestLintWorkersResolveMatchesInProcess lints the corpus with --resolve on
// one parser and on four and requires identical output in every format. The
// resolved output must differ from an unresolved run, so the workers are
// shown to have used a catalog store.
func TestLintWorkersResolveMatchesInProcess(t *testing.T) {
	dir := copyLintCorpus(t)
	unresolved := runLint(t, dir, "--workers", "1", "--no-cache", "--resolve=false", "--format", "json")

	cases := [][]string{
		{"--format", "text"},
		{"--format", "concise"},
		{"--format", "full"},
		{"--format", "json"},
		{"--format", "sarif"},
		{"--format", "gitlab"},
		{"--format", "concise", "--select", "ALL", "--statistics"},
	}

	for _, extra := range cases {
		t.Run(strings.Join(extra, " "), func(t *testing.T) {
			base := append(corpusResolveArgs(dir), extra...)
			want := runLint(t, dir, append([]string{"--workers", "1"}, base...)...)
			got := runLint(t, dir, append([]string{"--workers", "4"}, base...)...)

			require.Positive(t, got.started, "the parallel run started no worker")
			assert.Zero(t, want.started)
			assert.Equal(t, want.code, got.code)
			assert.Equal(t, want.stderr, got.stderr)
			assert.Equal(t, want.stdout, got.stdout)
			assert.Contains(t, want.stdout, "semantic", "the corpus should produce catalog findings")
		})
	}

	resolved := runLint(t, dir, append([]string{"--workers", "4"}, append(corpusResolveArgs(dir), "--format", "json")...)...)
	assert.NotEqual(t, unresolved.stdout, resolved.stdout, "resolving should change the findings")
}

// TestLintWorkersResolveFixMatchesInProcess fixes and diffs two copies of
// the corpus with --resolve, on one parser and on four.
func TestLintWorkersResolveFixMatchesInProcess(t *testing.T) {
	for _, extra := range [][]string{
		{"--fix", "--show-fixes"},
		{"--fix", "--unsafe-fixes", "--select", "ALL"},
		{"--diff"},
	} {
		t.Run(strings.Join(extra, " "), func(t *testing.T) {
			one, four := copyLintCorpus(t), copyLintCorpus(t)
			before := readTree(t, one)

			args := append([]string{"--format", "concise"}, extra...)
			want := runLint(t, one, append(append([]string{"--workers", "1"}, corpusResolveArgs(one)...), args...)...)
			got := runLint(t, four, append(append([]string{"--workers", "4"}, corpusResolveArgs(four)...), args...)...)

			require.Positive(t, got.started, "the parallel run started no worker")
			assert.Equal(t, want.code, got.code)
			assert.Equal(t, strings.ReplaceAll(want.stderr, one, "<dir>"), strings.ReplaceAll(got.stderr, four, "<dir>"))
			assert.Equal(t, strings.ReplaceAll(want.stdout, one, "<dir>"), strings.ReplaceAll(got.stdout, four, "<dir>"))
			fixedOne, fixedFour := readTree(t, one), readTree(t, four)
			assert.Equal(t, fixedOne, fixedFour)

			if extra[0] == "--diff" {
				assert.Contains(t, want.stdout, "@@", "the corpus should produce diffs")
				assert.Equal(t, before, fixedOne)
			} else {
				assert.Contains(t, want.stdout, "semantic", "the corpus should keep catalog findings")
				assert.NotEqual(t, before, fixedOne, "the corpus should receive fixes")
			}
		})
	}
}

const plainResolveWorkspaceConfig = `[lint]
resolve = "auto"
ignore = ["BQP002"]
`

const strictResolveWorkspaceConfig = `[lint]
resolve = "auto"

[lint.severity]
BQP002 = "error"
`

func resolveWorkspaceArgs(ws string) []string {
	return []string{
		"--project", "corp-prod",
		"--dataset", "retail_sales_04_anl",
		"--schema-dir", filepath.Join(ws, "schemas_strict"),
	}
}

// writeResolveWorkspace writes files SQL files split between two folders
// whose configurations differ: plain/ ignores BQP002 while strict/ raises
// BQP002 to error severity against the partitioned order_fact schema. The
// files are scripts with temp tables and variables, queries on missing
// columns and partition filters, so a worker that loses the script state,
// the store or the folder's configuration changes the output.
func writeResolveWorkspace(t *testing.T, files int) string {
	t.Helper()

	corpus := filepath.Join("..", "..", "e2e", "testdata", "bqlint_corpus")
	ws := t.TempDir()

	for _, sub := range []string{"schemas", "schemas_strict"} {
		require.NoError(t, os.MkdirAll(filepath.Join(ws, sub), 0o750))
		b, err := os.ReadFile(filepath.Join(corpus, sub, "corp-prod.retail_sales_04_anl.order_fact.json"))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(ws, sub, "corp-prod.retail_sales_04_anl.order_fact.json"), b, 0o600))
	}

	rootCfg := bqconfig.FolderConfigPath(ws)
	require.NoError(t, os.MkdirAll(filepath.Dir(rootCfg), 0o750))
	require.NoError(t, os.WriteFile(rootCfg, []byte(plainResolveWorkspaceConfig), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "plain"), 0o750))
	strictDir := filepath.Join(ws, "strict")
	strictCfg := bqconfig.FolderConfigPath(strictDir)
	require.NoError(t, os.MkdirAll(filepath.Dir(strictCfg), 0o750))
	require.NoError(t, os.WriteFile(strictCfg, []byte(strictResolveWorkspaceConfig), 0o600))

	for i := range files {
		var sql string

		switch i % 4 {
		case 0:
			sql = fmt.Sprintf("DECLARE since_%[1]d DATE DEFAULT DATE '2024-01-01';\n"+
				"CREATE TEMP TABLE recent_%[1]d AS\n"+
				"SELECT order_id, customer_id, order_amt FROM order_fact WHERE order_dt >= since_%[1]d;\n"+
				"SELECT customer_id, SUM(order_amt) AS total, missing_%[1]d FROM recent_%[1]d GROUP BY customer_id;\n", i)
		case 1:
			sql = fmt.Sprintf("select * from order_fact where order_amt > %d\n", i)
		case 2:
			sql = fmt.Sprintf("SELECT order_id, order_dt FROM order_fact WHERE order_dt >= DATE '2024-01-%02d';\n"+
				"SELECT o.order_id FROM order_fact AS o JOIN missing_table_%d AS m ON o.order_id = m.order_id;\n", i%28+1, i)
		default:
			sql = fmt.Sprintf("DECLARE n INT64 DEFAULT %d;\nSET n = n + 1;\nSELECT customer_id, n FROM order_fact WHERE customer_id > n;\n", i)
		}

		folder := "plain"
		if i%2 == 1 {
			folder = "strict"
		}

		require.NoError(t, os.WriteFile(filepath.Join(ws, folder, fmt.Sprintf("q_%03d.sql", i)), []byte(sql), 0o600))
	}

	return ws
}

// TestLintWorkersResolveMultiFolderSchemaDirs lints a workspace of more
// files than one prewarm batch, under two folder configurations with
// resolve = "auto" and CLI catalog flags, on one parser and on four.
func TestLintWorkersResolveMultiFolderSchemaDirs(t *testing.T) {
	ws := writeResolveWorkspace(t, prewarmBatchFiles+12)

	for _, extra := range [][]string{
		{"--format", "json"},
		{"--format", "concise", "--select", "ALL", "--statistics"},
	} {
		t.Run(strings.Join(extra, " "), func(t *testing.T) {
			args := append(append([]string{"--no-cache"}, resolveWorkspaceArgs(ws)...), extra...)
			want := runLint(t, ws, append([]string{"--workers", "1"}, args...)...)
			got := runLint(t, ws, append([]string{"--workers", "4"}, args...)...)

			require.Positive(t, got.started, "the parallel run started no worker")
			assert.Equal(t, want.code, got.code)
			assert.Equal(t, want.stderr, got.stderr)
			assert.Equal(t, want.stdout, got.stdout)
			assert.Contains(t, want.stdout, "missing_0", "the temp table's columns should resolve")
			assert.Contains(t, want.stdout, "BQP002", "strict/ should see order_fact partitioned")
		})
	}

	t.Run("fix", func(t *testing.T) {
		one, four := writeResolveWorkspace(t, 24), writeResolveWorkspace(t, 24)
		before := readTree(t, one)

		common := []string{"--no-cache", "--format", "concise", "--select", "ALL", "--fix", "--show-fixes"}
		want := runLint(t, one, append(append([]string{"--workers", "1"}, resolveWorkspaceArgs(one)...), common...)...)
		got := runLint(t, four, append(append([]string{"--workers", "4"}, resolveWorkspaceArgs(four)...), common...)...)

		require.Positive(t, got.started, "the parallel run started no worker")
		assert.Equal(t, want.code, got.code)
		assert.Equal(t, strings.ReplaceAll(want.stdout, one, "<dir>"), strings.ReplaceAll(got.stdout, four, "<dir>"))
		assert.Contains(t, want.stdout, "BQP002", "strict/ should keep catalog findings")
		assert.Equal(t, readTree(t, one), readTree(t, four))
		assert.NotEqual(t, before, readTree(t, one), "the workspace should receive fixes")
	})
}

// TestLintWorkersResolveCacheFollowsSchemas fills the lint cache from a
// parallel --resolve run, then renames a column in the schema the files
// read. The next run must notice the change, which it can only do if the
// workers reported each file's tables to the parent's cache.
func TestLintWorkersResolveCacheFollowsSchemas(t *testing.T) {
	ws := writeResolveWorkspace(t, 16)
	cacheDir := t.TempDir()
	baseArgs := resolveWorkspaceArgs(ws)
	args := append(append([]string{}, baseArgs...), "--cache-dir", cacheDir, "--format", "json")

	before := runLint(t, ws, append([]string{"--workers", "1", "--no-cache", "--format", "json"}, baseArgs...)...)
	cold := runLint(t, ws, append([]string{"--workers", "4"}, args...)...)
	require.Positive(t, cold.started)
	assert.Equal(t, before.stdout, cold.stdout)

	warm := runLint(t, ws, append([]string{"--workers", "4"}, args...)...)
	assert.Zero(t, warm.started, "an unchanged run is served from the cache")
	assert.Equal(t, before.stdout, warm.stdout)

	for _, sub := range []string{"schemas", "schemas_strict"} {
		p := filepath.Join(ws, sub, "corp-prod.retail_sales_04_anl.order_fact.json")
		b, err := os.ReadFile(p)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(p, []byte(strings.ReplaceAll(string(b), `"customer_id"`, `"buyer_id"`)), 0o600))
	}

	after := runLint(t, ws, append([]string{"--workers", "1", "--no-cache", "--format", "json"}, baseArgs...)...)
	require.NotEqual(t, before.stdout, after.stdout, "renaming the column should change the findings")

	changed := runLint(t, ws, append([]string{"--workers", "4"}, args...)...)
	assert.Equal(t, after.stdout, changed.stdout)
}

// TestPoolResolves covers which files with a catalog store go to workers.
func TestPoolResolves(t *testing.T) {
	pool := workerpool.New(WorkerRole, 0)
	offline := &bqconfig.LSPOptions{SchemaDirs: []string{"schemas"}}
	online := &bqconfig.LSPOptions{BigQueryAPIEnabled: true}

	assert.True(t, (&session{pool: pool}).poolResolves(offline))
	assert.False(t, (&session{}).poolResolves(offline), "no pool")
	assert.False(t, (&session{pool: pool}).poolResolves(nil), "no store options")
	assert.False(t, (&session{pool: pool}).poolResolves(online), "the API needs the parent's store")
	assert.False(t, (&session{pool: pool, opts: Options{StoreOptions: []catalog.StoreOption{nil}}}).poolResolves(offline),
		"injected store options do not reach workers")

	assert.True(t, (&session{pool: pool}).poolPrefetchResolves(online))
	assert.False(t, (&session{pool: pool}).poolPrefetchResolves(offline))
	assert.False(t, (&session{}).poolPrefetchResolves(online))
	assert.False(t, (&session{pool: pool}).poolPrefetchResolves(nil))
}

// TestLintWorkersResolveBigQueryAPIPrefetch verifies that --resolve with
// bigquery_api_enabled runs analysis and linting in worker processes while the
// parent prefetches and deduplicates table and ML model metadata once per
// chunk, producing byte-for-byte identical output to --workers 1.
func TestLintWorkersResolveBigQueryAPIPrefetch(t *testing.T) {
	var (
		mu      sync.Mutex
		fetched = make(map[string]int)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fetched[r.URL.Path]++
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/p1/datasets/d1/tables/orders":
			_, _ = w.Write([]byte(`{
				"tableReference":{"projectId":"p1","datasetId":"d1","tableId":"orders"},
				"type":"TABLE",
				"timePartitioning":{"type":"DAY","field":"order_dt"},
				"schema":{"fields":[
					{"name":"order_id","type":"INT64","mode":"REQUIRED"},
					{"name":"order_dt","type":"DATE"},
					{"name":"amount","type":"FLOAT64"}
				]}
			}`))
		case "/projects/p1/datasets/d1/tables/customers":
			_, _ = w.Write([]byte(`{
				"tableReference":{"projectId":"p1","datasetId":"d1","tableId":"customers"},
				"type":"TABLE",
				"schema":{"fields":[
					{"name":"customer_id","type":"INT64"},
					{"name":"region","type":"STRING"}
				]}
			}`))
		case "/projects/p1/datasets/d1/models/churn":
			_, _ = w.Write([]byte(`{
				"modelType":"LOGISTIC_REGRESSION",
				"labelColumns":[{"name":"predicted_churned","type":{"typeKind":"BOOL"}}],
				"featureColumns":[{"name":"amount","type":{"typeKind":"FLOAT64"}}]
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	makeWorkspace := func(t *testing.T) string {
		t.Helper()
		ws := t.TempDir()
		for i := range 16 {
			var sql string
			switch i % 4 {
			case 0:
				// Unpruned partitioned table read (triggers BQP002 only with catalog metadata).
				sql = fmt.Sprintf("SELECT order_id, amount FROM orders WHERE order_id = %d;\n", i)
			case 1:
				// Unknown column on fetched table (triggers semantic diagnostic).
				sql = fmt.Sprintf("SELECT customer_id, no_such_col_%d FROM customers;\n", i)
			case 2:
				// ML.PREDICT against fetched model (checks predicted_churned vs misspelled column).
				sql = fmt.Sprintf("SELECT predicted_churned, bad_pred_%d FROM ML.PREDICT(MODEL churn, (SELECT amount FROM orders WHERE order_dt = DATE '2026-01-01'));\n", i)
			default:
				// Missing table (404 from API) plus fixable lowercase keywords.
				sql = fmt.Sprintf("select order_id from orders where order_dt = DATE '2026-01-01' union all select id from missing_tbl_%d;\n", i)
			}

			require.NoError(t, os.WriteFile(filepath.Join(ws, fmt.Sprintf("q_%02d.sql", i)), []byte(sql), 0o600))
		}

		return ws
	}

	runAPI := func(t *testing.T, dir string, args ...string) lintRun {
		t.Helper()
		rest := catalog.NewRestClient(
			catalog.WithBaseURL(srv.URL),
			catalog.WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
		)

		var stdout, stderr bytes.Buffer
		workersStarted.Store(0)
		fullArgs := append([]string{
			"--no-cache", "--resolve", "--bigquery-api",
			"--cache-dir", t.TempDir(),
			"--project", "p1", "--dataset", "d1",
		}, args...)
		code := Run(context.Background(), ProfileStandalone, "dev", append(fullArgs, dir), strings.NewReader(""), &stdout, &stderr, catalog.WithRestClient(rest))

		return lintRun{stdout: stdout.String(), stderr: stderr.String(), code: code, started: workersStarted.Load()}
	}

	ws := makeWorkspace(t)

	mu.Lock()
	clear(fetched)
	mu.Unlock()
	want := runAPI(t, ws, "--workers", "1", "--format", "json")

	mu.Lock()
	clear(fetched)
	mu.Unlock()
	got := runAPI(t, ws, "--workers", "4", "--format", "json")

	require.Positive(t, got.started, "parallel API-enabled --resolve must start worker processes")
	assert.Zero(t, want.started)
	assert.Equal(t, want.code, got.code)
	assert.Equal(t, want.stderr, got.stderr)
	assert.Equal(t, want.stdout, got.stdout)
	assert.Contains(t, got.stdout, "BQP002")
	assert.Contains(t, got.stdout, "no_such_col_1")
	assert.Contains(t, got.stdout, "bad_pred_2")

	mu.Lock()
	assert.Equal(t, 1, fetched["/projects/p1/datasets/d1/tables/orders"], "orders must be fetched once by the parent")
	assert.Equal(t, 1, fetched["/projects/p1/datasets/d1/tables/customers"], "customers must be fetched once by the parent")
	assert.Equal(t, 1, fetched["/projects/p1/datasets/d1/models/churn"], "churn model must be fetched once by the parent")
	mu.Unlock()

	t.Run("fix", func(t *testing.T) {
		one, four := makeWorkspace(t), makeWorkspace(t)
		wantFix := runAPI(t, one, "--workers", "1", "--format", "concise", "--fix")
		gotFix := runAPI(t, four, "--workers", "4", "--format", "concise", "--fix")

		require.Positive(t, gotFix.started)
		assert.Equal(t, wantFix.code, gotFix.code)
		assert.Equal(t, strings.ReplaceAll(wantFix.stdout, one, "<dir>"), strings.ReplaceAll(gotFix.stdout, four, "<dir>"))
		assert.Equal(t, readTree(t, one), readTree(t, four))
	})
}
