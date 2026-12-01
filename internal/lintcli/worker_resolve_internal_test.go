package lintcli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
}
