package lintcli

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
)

func setupTestSchemaWorkspace(t *testing.T) string {
	t.Helper()

	ws := t.TempDir()
	schemaDir := filepath.Join(ws, "schemas")
	require.NoError(t, os.MkdirAll(schemaDir, 0o750))

	ordersSchema := `{
		"tableReference": {"projectId": "corp", "datasetId": "sales", "tableId": "orders"},
		"type": "TABLE",
		"timePartitioning": {"type": "DAY", "field": "order_dt", "requirePartitionFilter": true},
		"clustering": {"fields": ["customer_id", "region"]},
		"schema": {
			"fields": [
				{"name": "order_dt", "type": "DATE", "mode": "REQUIRED"},
				{"name": "customer_id", "type": "STRING", "mode": "REQUIRED"},
				{"name": "region", "type": "STRING", "mode": "NULLABLE"},
				{"name": "total_amt", "type": "NUMERIC", "mode": "NULLABLE"}
			]
		}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(schemaDir, "corp.sales.orders.json"), []byte(ordersSchema), 0o600))

	return ws
}

func TestRunZeroCatalogStoreAndCacheDBOnResolveFalse(t *testing.T) {
	t.Parallel()

	ws := setupTestSchemaWorkspace(t)
	queryPath := filepath.Join(ws, "q.sql")
	require.NoError(t, os.WriteFile(queryPath, []byte("SELECT total_amt FROM orders\n"), 0o600))

	var httpCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		httpCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	rest := catalog.NewRestClient(
		catalog.WithBaseURL(srv.URL),
		catalog.WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
	)

	var storeCreates atomic.Int32
	var stdout, stderr bytes.Buffer
	code := Execute(t.Context(), Options{
		Profile:        ProfileStandalone,
		Format:         FormatJSON,
		Project:        "corp",
		Dataset:        "sales",
		SchemaDirs:     []string{filepath.Join(ws, "schemas")},
		CacheDir:       filepath.Join(ws, "cache"),
		BigQueryAPI:    false,
		BigQueryAPISet: true,
		Paths:          []string{queryPath},
		StoreOptions: []catalog.StoreOption{
			catalog.WithRestClient(rest),
		},
		OnStoreCreate: func(_ *bqconfig.LSPOptions) {
			storeCreates.Add(1)
		},
	}, strings.NewReader(""), &stdout, &stderr)

	assert.Equal(t, 0, code, stderr.String())
	assert.Equal(t, "[]\n", stdout.String())
	assert.Equal(t, int32(0), storeCreates.Load())
	assert.Equal(t, int32(0), httpCalls.Load())

	var cacheDBFound bool
	require.NoError(t, filepath.WalkDir(ws, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == "cache.db" {
			cacheDBFound = true
		}

		return nil
	}))
	assert.False(t, cacheDBFound, "resolve=false must not create cache.db")
}

func TestRunProfileBQPLSResolveTrueAndNoResolve(t *testing.T) {
	t.Parallel()

	ws := setupTestSchemaWorkspace(t)
	queryPath := filepath.Join(ws, "q.sql")
	require.NoError(t, os.WriteFile(queryPath, []byte("SELECT total_amt FROM orders\n"), 0o600))

	// ProfileBQPLS defaults to --resolve=true and emits canonical BQP001 and BQP003.
	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), ProfileBQPLS, "dev", []string{
		"--format", "json",
		"--project", "corp",
		"--dataset", "sales",
		"--schema-dir", filepath.Join(ws, "schemas"),
		"--cache-dir", filepath.Join(ws, "cache"),
		"--bigquery-api=false",
		queryPath,
	}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 1, code, stderr.String())

	var findings []Finding
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &findings))
	require.Len(t, findings, 2)
	assert.Equal(t, "bqpls", findings[0].Source)
	assert.Equal(t, "BQP001", findings[0].Code)
	assert.Equal(t, "BQP003", findings[1].Code)

	// --no-resolve suppresses catalog resolution and creates zero stores.
	var storeCreates atomic.Int32
	stdout.Reset()
	stderr.Reset()
	code = Execute(t.Context(), Options{
		Profile:        ProfileBQPLS,
		Format:         FormatJSON,
		Project:        "corp",
		Dataset:        "sales",
		SchemaDirs:     []string{filepath.Join(ws, "schemas")},
		CacheDir:       filepath.Join(ws, "cache"),
		BigQueryAPI:    false,
		BigQueryAPISet: true,
		ResolveOverride: func() *bqconfig.ResolveMode {
			rm := bqconfig.ResolveModeFalse

			return &rm
		}(),
		Paths: []string{queryPath},
		OnStoreCreate: func(_ *bqconfig.LSPOptions) {
			storeCreates.Add(1)
		},
	}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 0, code, stderr.String())
	assert.Equal(t, "[]\n", stdout.String())
	assert.Equal(t, int32(0), storeCreates.Load())
}

func TestRunStandaloneResolveTrueBigQueryAPIPrewarm(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"tableReference": {"projectId": "live-proj", "datasetId": "warehouse", "tableId": "sessions"},
			"type": "TABLE",
			"timePartitioning": {"type": "DAY", "field": "session_dt"},
			"clustering": {"fields": ["user_id"]},
			"schema": {
				"fields": [
					{"name": "session_dt", "type": "DATE", "mode": "REQUIRED"},
					{"name": "user_id", "type": "INT64", "mode": "REQUIRED"}
				]
			}
		}`))
	}))
	t.Cleanup(srv.Close)

	rest := catalog.NewRestClient(
		catalog.WithBaseURL(srv.URL),
		catalog.WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
	)

	ws := t.TempDir()
	sqlPath := filepath.Join(ws, "q.sql")
	require.NoError(t, os.WriteFile(sqlPath, []byte("SELECT user_id FROM sessions\n"), 0o600))

	var stdout, stderr bytes.Buffer
	code := Run(
		t.Context(),
		ProfileStandalone,
		"1.2.3",
		[]string{
			"check",
			"--resolve=true",
			"--project", "live-proj",
			"--dataset", "warehouse",
			"--cache-dir", filepath.Join(ws, "cache"),
			"--bigquery-api",
			"--format", "concise",
			sqlPath,
		},
		strings.NewReader(""),
		&stdout,
		&stderr,
		catalog.WithRestClient(rest),
	)
	assert.Equal(t, 1, code, stderr.String())
	assert.Contains(t, stdout.String(), "BQP002")
	assert.Contains(t, stdout.String(), "BQP003")
}

func TestRunWarnsOnRequiredRuleWithoutResolveAndVersionSubcommand(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	sqlPath := filepath.Join(ws, "q.sql")
	require.NoError(t, os.WriteFile(sqlPath, []byte("SELECT 1 AS ok\n"), 0o600))

	var stdout, stderr bytes.Buffer
	code := Run(
		t.Context(),
		ProfileStandalone,
		"0.9.0",
		[]string{"--resolve=false", "--select", "BQP001", "--format", "json", sqlPath},
		strings.NewReader(""),
		&stdout,
		&stderr,
	)
	assert.Equal(t, 0, code, stderr.String())
	assert.Equal(t, "[]\n", stdout.String())
	assert.Contains(t, strings.ToLower(stderr.String()), "resolve")

	stdout.Reset()
	stderr.Reset()
	code = Run(t.Context(), ProfileStandalone, "0.9.0", []string{"version"}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 0, code, stderr.String())
	assert.Equal(t, "bqlint 0.9.0\n", stdout.String())

	stdout.Reset()
	stderr.Reset()
	code = Run(t.Context(), ProfileStandalone, "0.9.0", []string{"--version"}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 0, code, stderr.String())
	assert.Equal(t, "bqlint 0.9.0\n", stdout.String())
}

func TestParseArgsValidationErrorsReturn2(t *testing.T) {
	t.Parallel()

	for _, args := range [][]string{
		{"--resolve=true", "--no-resolve"},
		{"--format", "sarif-invalid"},
		{"--fail-on", "fatal"},
		{"--stdin-filename", "a.sql", "b.sql"},
		{"--timeout", "0s"},
		{"--sarif-base-uri", "relative/dir"},
		{"--sarif-base-uri", "https://example.com/repo/?ref=main"},
		{"--schema-dir", "   "},
		{"--exclude", "["},
		{"version", "extra"},
	} {
		var stdout, stderr bytes.Buffer
		_, code := ParseArgs(ProfileStandalone, "dev", args, &stdout, &stderr)
		assert.Equal(t, 2, code, "args=%v", args)
		assert.NotEmpty(t, stderr.String(), "args=%v", args)
	}
}

// TestRunSARIFBaseURIFlag checks that -sarif-base-uri none keeps the working
// directory out of a SARIF report, against the default, which names it.
func TestRunSARIFBaseURIFlag(t *testing.T) {
	t.Parallel()

	wd, err := os.Getwd()
	require.NoError(t, err)

	run := func(extra ...string) string {
		t.Helper()

		args := append([]string{"--format", "sarif", "--no-cache", "--no-resolve", "--stdin-filename", "q.sql"}, extra...)
		var stdout, stderr bytes.Buffer
		Run(t.Context(), ProfileStandalone, "dev", append(args, "-"), strings.NewReader("select 1\n"), &stdout, &stderr)
		require.NotEmpty(t, stdout.String(), stderr.String())

		return stdout.String()
	}

	wdURI := filepath.ToSlash(wd)
	assert.Contains(t, run(), wdURI, "by default the report names the working directory")

	none := run("--sarif-base-uri", "none")
	assert.NotContains(t, none, wdURI)
	assert.NotContains(t, none, "originalUriBaseIds")

	assert.Contains(t, run("--sarif-base-uri", "https://example.com/org/repo/blob/main"),
		`"uri": "https://example.com/org/repo/blob/main/"`)
}

func TestRunBigQueryAPIPrewarmInsertSelectAndTruncate(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		fetched = make(map[string]int)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(40 * time.Millisecond)

		mu.Lock()
		fetched[r.URL.Path]++
		mu.Unlock()

		var tableJSON string
		switch {
		case strings.HasSuffix(r.URL.Path, "/tables/tbl_insert"):
			tableJSON = `{
				"tableReference": {"projectId": "live-proj", "datasetId": "wh", "tableId": "tbl_insert"},
				"type": "TABLE",
				"schema": {
					"fields": [
						{"name": "dt", "type": "DATE", "mode": "REQUIRED"},
						{"name": "k", "type": "STRING", "mode": "REQUIRED"},
						{"name": "v", "type": "INT64", "mode": "NULLABLE"}
					]
				}
			}`
		case strings.HasSuffix(r.URL.Path, "/tables/tbl_insert_src"):
			tableJSON = `{
				"tableReference": {"projectId": "live-proj", "datasetId": "wh", "tableId": "tbl_insert_src"},
				"type": "TABLE",
				"timePartitioning": {"type": "DAY", "field": "dt", "requirePartitionFilter": true},
				"clustering": {"fields": ["k"]},
				"schema": {
					"fields": [
						{"name": "dt", "type": "DATE", "mode": "REQUIRED"},
						{"name": "k", "type": "STRING", "mode": "REQUIRED"},
						{"name": "v", "type": "INT64", "mode": "NULLABLE"}
					]
				}
			}`
		case strings.HasSuffix(r.URL.Path, "/tables/tbl_trunc"):
			tableJSON = `{
				"tableReference": {"projectId": "live-proj", "datasetId": "wh", "tableId": "tbl_trunc"},
				"type": "TABLE",
				"timePartitioning": {"type": "DAY", "field": "dt", "requirePartitionFilter": true},
				"schema": {
					"fields": [
						{"name": "dt", "type": "DATE", "mode": "REQUIRED"},
						{"name": "k", "type": "STRING", "mode": "REQUIRED"}
					]
				}
			}`
		default:
			w.WriteHeader(http.StatusNotFound)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(tableJSON))
	}))
	t.Cleanup(srv.Close)

	rest := catalog.NewRestClient(
		catalog.WithBaseURL(srv.URL),
		catalog.WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
	)

	ws := t.TempDir()
	insertPath := filepath.Join(ws, "01_insert.sql")
	truncPath := filepath.Join(ws, "02_truncate.sql")
	require.NoError(t, os.WriteFile(insertPath, []byte("INSERT INTO tbl_insert (dt, k, v) SELECT dt, k, v FROM tbl_insert_src\n"), 0o600))
	require.NoError(t, os.WriteFile(truncPath, []byte("TRUNCATE TABLE tbl_trunc\n"), 0o600))

	var stdout, stderr bytes.Buffer
	code := Run(
		t.Context(),
		ProfileBQPLS,
		"dev",
		[]string{
			"--project", "live-proj",
			"--dataset", "wh",
			"--cache-dir", filepath.Join(ws, "cache"),
			"--bigquery-api",
			"--format", "json",
			ws,
		},
		strings.NewReader(""),
		&stdout,
		&stderr,
		catalog.WithRestClient(rest),
	)
	assert.Equal(t, 1, code, stderr.String())

	mu.Lock()
	fetchedCopy := maps.Clone(fetched)
	mu.Unlock()

	assert.Equal(t, map[string]int{
		"/projects/live-proj/datasets/wh/tables/tbl_insert":     1,
		"/projects/live-proj/datasets/wh/tables/tbl_insert_src": 1,
		"/projects/live-proj/datasets/wh/tables/tbl_trunc":      1,
	}, fetchedCopy)

	var findings []Finding
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &findings))

	var insertFindings []Finding
	var truncFindings []Finding
	for _, f := range findings {
		switch filepath.Base(f.File) {
		case "01_insert.sql":
			insertFindings = append(insertFindings, f)
		case "02_truncate.sql":
			truncFindings = append(truncFindings, f)
		}
	}

	require.Len(t, insertFindings, 2)
	assert.Equal(t, "BQP001", insertFindings[0].Code)
	assert.Contains(t, insertFindings[0].Message, "tbl_insert_src")
	assert.Equal(t, "BQP003", insertFindings[1].Code)
	assert.Contains(t, insertFindings[1].Message, "tbl_insert_src")

	require.Len(t, truncFindings, 1)
	assert.Equal(t, "BQP001", truncFindings[0].Code)
	assert.Contains(t, truncFindings[0].Message, "tbl_trunc")
}

func TestStoreCacheKeyIncludesProjectCacheTTLSeconds(t *testing.T) {
	t.Parallel()

	base := &bqconfig.LSPOptions{
		DefaultProject:     "proj",
		DefaultDataset:     "ds",
		BigQueryAPIEnabled: true,
		CacheDir:           "/tmp/cache",
		CacheTTLSeconds:    3600,
		ProjectCacheTTLSeconds: map[string]int{
			"Proj-A": 60,
			"proj-b": 120,
		},
	}
	sameNormalized := &bqconfig.LSPOptions{
		DefaultProject:     "proj",
		DefaultDataset:     "ds",
		BigQueryAPIEnabled: true,
		CacheDir:           "/tmp/cache",
		CacheTTLSeconds:    3600,
		ProjectCacheTTLSeconds: map[string]int{
			"proj-b": 120,
			"proj-a": 60,
		},
	}
	differentTTL := &bqconfig.LSPOptions{
		DefaultProject:     "proj",
		DefaultDataset:     "ds",
		BigQueryAPIEnabled: true,
		CacheDir:           "/tmp/cache",
		CacheTTLSeconds:    3600,
		ProjectCacheTTLSeconds: map[string]int{
			"proj-a": 90,
			"proj-b": 120,
		},
	}

	assert.Equal(t, storeCacheKey(base), storeCacheKey(sameNormalized))
	assert.NotEqual(t, storeCacheKey(base), storeCacheKey(differentTTL))
}

func TestM12SQLFluffAndMetaCLIResolveModes(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	schemaDir := filepath.Join(ws, "schemas")
	require.NoError(t, os.MkdirAll(schemaDir, 0o750))

	ordersSchema := `{
		"tableReference": {"projectId": "corp", "datasetId": "sales", "tableId": "orders"},
		"type": "TABLE",
		"schema": {
			"fields": [
				{"name": "order_id", "type": "INT64", "mode": "REQUIRED"},
				{"name": "status", "type": "STRING", "mode": "NULLABLE"}
			]
		}
	}`
	orgsSchema := `{
		"tableReference": {"projectId": "corp", "datasetId": "sales", "tableId": "orgs"},
		"type": "TABLE",
		"schema": {
			"fields": [
				{"name": "org_id", "type": "INT64", "mode": "REQUIRED"}
			]
		}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(schemaDir, "corp.sales.orders.json"), []byte(ordersSchema), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(schemaDir, "corp.sales.orgs.json"), []byte(orgsSchema), 0o600))

	sqlPath := filepath.Join(ws, "m12.sql")
	sql := "SELECT a.order_id, status FROM orders AS a INNER JOIN orgs AS b ON a.order_id = b.org_id WHERE status = NULL; -- noqa: BQP004, FAKE1\n"
	require.NoError(t, os.WriteFile(sqlPath, []byte(sql), 0o600))

	for _, resolve := range []bool{false, true} {
		var stdout, stderr bytes.Buffer
		resolveFlag := "--resolve=false"
		if resolve {
			resolveFlag = "--resolve=true"
		}
		exitCode := Run(
			t.Context(),
			ProfileStandalone,
			"bqlint",
			[]string{
				resolveFlag,
				"--format", "json",
				"--schema-dir", schemaDir,
				"--project", "corp",
				"--dataset", "sales",
				sqlPath,
			},
			strings.NewReader(""),
			&stdout,
			&stderr,
		)
		assert.Equal(t, 1, exitCode, "resolve=%v stderr=%s", resolve, stderr.String())

		var findings []Finding
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &findings))

		codes := make([]string, 0, len(findings))
		for _, f := range findings {
			codes = append(codes, f.Code)
		}
		assert.Contains(t, codes, "CV05")
		assert.Contains(t, codes, "RF02")
		assert.Contains(t, codes, "BQL001")
		assert.Contains(t, codes, "BQL002")
	}
}

func TestParseArgsFixCleanRulesAndStdinDash(t *testing.T) {
	t.Parallel()

	// Bare --format-after-fix parses as "true" without consuming positional file path.
	opts, code := ParseArgs(ProfileStandalone, "1.0.0", []string{"--fix", "--format-after-fix", "q.sql"}, &bytes.Buffer{}, &bytes.Buffer{})
	assert.Equal(t, -1, code)
	assert.True(t, opts.Fix)
	assert.Equal(t, bqconfig.FormatAfterFixTrue, opts.FormatAfterFix)
	assert.Equal(t, []string{"q.sql"}, opts.Paths)

	// Explicit --format-after-fix=auto and =false.
	optsAuto, codeAuto := ParseArgs(ProfileStandalone, "1.0.0", []string{"--fix", "--format-after-fix=auto", "q.sql"}, &bytes.Buffer{}, &bytes.Buffer{})
	assert.Equal(t, -1, codeAuto)
	assert.Equal(t, bqconfig.FormatAfterFixAuto, optsAuto.FormatAfterFix)

	// Positional "-" routes to stdin even with --stdin-filename.
	optsDash, codeDash := ParseArgs(ProfileStandalone, "1.0.0", []string{"--stdin-filename", "sub/q.sql", "-"}, &bytes.Buffer{}, &bytes.Buffer{})
	assert.Equal(t, -1, codeDash)
	assert.Empty(t, optsDash.Paths)
	assert.Equal(t, "sub/q.sql", optsDash.StdinFilename)

	// Validation errors return exit code 2.
	for _, args := range [][]string{
		{"--format-after-fix=bogus", "q.sql"},
		{"--cache=true", "--no-cache", "q.sql"},
		{"a.sql", "-"},
		{"--stdin-filename", "a.sql", "b.sql"},
		{"rules", "NOPE999"},
		{"rules", "BQP001", "EXTRA"},
		{"rules", "--format", "xml"},
		{"clean", "unexpected"},
	} {
		var out, errBuf bytes.Buffer
		_, badCode := ParseArgs(ProfileStandalone, "1.0.0", args, &out, &errBuf)
		assert.Equal(t, 2, badCode, "args=%v", args)
		assert.NotEmpty(t, errBuf.String(), "args=%v", args)
	}
}

func TestRunFixDiffFixOnlyShowFixesStatisticsAndPerms(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	qPath := filepath.Join(ws, "q.sql")
	orig := "SELECT COUNT(1) AS cnt, user_id AS user_id FROM users WHERE country = NULL\n"
	require.NoError(t, os.WriteFile(qPath, []byte(orig), 0o640))

	// --diff never writes disk and exits 1 when changes exist.
	var diffOut, diffErr bytes.Buffer
	diffCode := Run(t.Context(), ProfileStandalone, "1.0", []string{"--no-cache", "--diff", qPath}, strings.NewReader(""), &diffOut, &diffErr)
	assert.Equal(t, 1, diffCode, diffErr.String())
	assert.Contains(t, diffOut.String(), "-SELECT COUNT(1)")
	assert.Contains(t, diffOut.String(), "+SELECT COUNT(*)")
	onDisk, err := os.ReadFile(qPath)
	require.NoError(t, err)
	assert.Equal(t, orig, string(onDisk))

	// --fix applies Safe fixes only, leaves Unsafe CV05 untouched, preserves 0640 permissions,
	// and keeps --statistics JSON stdout valid by writing stats to stderr.
	var fixOut, fixErr bytes.Buffer
	fixCode := Run(t.Context(), ProfileStandalone, "1.0", []string{"--no-cache", "--fix", "--show-fixes", "--statistics", "--format", "json", qPath}, strings.NewReader(""), &fixOut, &fixErr)
	assert.Equal(t, 1, fixCode, fixErr.String())
	var rem []Finding
	require.NoError(t, json.Unmarshal(fixOut.Bytes(), &rem))
	require.Len(t, rem, 1)
	assert.Equal(t, "CV05", rem[0].Code)
	assert.Contains(t, fixErr.String(), "CV04")
	assert.Contains(t, fixErr.String(), "CV05")

	info, err := os.Stat(qPath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o640), info.Mode().Perm())

	fixedContent, err := os.ReadFile(qPath)
	require.NoError(t, err)
	assert.Contains(t, string(fixedContent), "COUNT(*)")
	assert.Contains(t, string(fixedContent), "= NULL")

	// --fix-only with --unsafe-fixes + unfixable error exits 0.
	unfixPath := filepath.Join(ws, "unfix.sql")
	require.NoError(t, os.WriteFile(unfixPath, []byte("SELECT COUNT(1) FROM users WHERE country NOT IN ('US', NULL)\n"), 0o600))
	var foOut, foErr bytes.Buffer
	foCode := Run(t.Context(), ProfileStandalone, "1.0", []string{"--no-cache", "--fix-only", unfixPath}, strings.NewReader(""), &foOut, &foErr)
	assert.Equal(t, 0, foCode, foErr.String())
	foBytes, err := os.ReadFile(unfixPath)
	require.NoError(t, err)
	assert.Contains(t, string(foBytes), "COUNT(*)")
}

func TestRunRulesCleanAndLintCacheEndToEnd(t *testing.T) {
	t.Parallel()

	// rules lists all 109 rules and explains by code, slug, and legacy alias.
	var listOut, listErr bytes.Buffer
	assert.Equal(t, 0, Run(t.Context(), ProfileStandalone, "1.0", []string{"rules"}, strings.NewReader(""), &listOut, &listErr))
	assert.Contains(t, listOut.String(), "BQP001")
	assert.Contains(t, listOut.String(), "BQN004")
	assert.Contains(t, listOut.String(), "BQL003")

	for _, tc := range []struct {
		arg  string
		want []string
	}{
		{"require_partition_filter", []string{"BQP001", "Default:          on"}},
		{"BQN001", []string{"BQN001", "off (opt-in)"}},
		{"count-rows-style", []string{"CV04", "safe"}},
	} {
		var out, errBuf bytes.Buffer
		assert.Equal(t, 0, Run(t.Context(), ProfileStandalone, "1.0", []string{"rules", tc.arg}, strings.NewReader(""), &out, &errBuf))
		for _, w := range tc.want {
			assert.Contains(t, out.String(), w)
		}
	}

	// End-to-end lint_cache.db + clean preserving catalog cache.db.
	ws := setupTestSchemaWorkspace(t)
	cacheDir := filepath.Join(ws, "cache")
	require.NoError(t, os.MkdirAll(cacheDir, 0o750))
	catDB := filepath.Join(cacheDir, "cache.db")
	require.NoError(t, os.WriteFile(catDB, []byte("keep-catalog"), 0o600))

	qPath := filepath.Join(ws, "q.sql")
	require.NoError(t, os.WriteFile(qPath, []byte("SELECT COUNT(1) AS c FROM orders\n"), 0o600))

	// --no-cache skips lint_cache.db creation.
	var ncOut, ncErr bytes.Buffer
	assert.Equal(t, 1, Run(t.Context(), ProfileStandalone, "1.0", []string{"--no-cache", "--cache-dir", cacheDir, "--format", "json", qPath}, strings.NewReader(""), &ncOut, &ncErr))
	_, statErr := os.Stat(filepath.Join(cacheDir, "lint_cache.db"))
	require.ErrorIs(t, statErr, os.ErrNotExist)

	// Cached run creates lint_cache.db and clean removes only lint_cache.db*.
	var cOut, cErr bytes.Buffer
	assert.Equal(t, 1, Run(t.Context(), ProfileStandalone, "1.0", []string{"--cache-dir", cacheDir, "--format", "full", qPath}, strings.NewReader(""), &cOut, &cErr))
	assert.Contains(t, cOut.String(), "SELECT COUNT(1) AS c FROM orders")
	_, statErr = os.Stat(filepath.Join(cacheDir, "lint_cache.db"))
	require.NoError(t, statErr)

	// Warm hit with FormatFull still renders source line snippet!
	var warmOut, warmErr bytes.Buffer
	assert.Equal(t, 1, Run(t.Context(), ProfileStandalone, "1.0", []string{"--cache-dir", cacheDir, "--format", "full", qPath}, strings.NewReader(""), &warmOut, &warmErr))
	assert.Equal(t, cOut.String(), warmOut.String())

	var clOut, clErr bytes.Buffer
	assert.Equal(t, 0, Run(t.Context(), ProfileStandalone, "1.0", []string{"clean", "--cache-dir", cacheDir}, strings.NewReader(""), &clOut, &clErr))
	_, statErr = os.Stat(filepath.Join(cacheDir, "lint_cache.db"))
	require.ErrorIs(t, statErr, os.ErrNotExist)
	_, catStatErr := os.Stat(catDB)
	require.NoError(t, catStatErr)
}

func TestRunWarnsOnceWhenLintCacheCannotBeSaved(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	// A regular file where the cache directory should be: every write fails.
	cacheDir := filepath.Join(ws, "cache")
	require.NoError(t, os.WriteFile(cacheDir, []byte("not a directory"), 0o600))
	var paths []string
	for _, name := range []string{"a.sql", "b.sql", "c.sql"} {
		p := filepath.Join(ws, name)
		require.NoError(t, os.WriteFile(p, []byte("SELECT COUNT(1) AS c FROM t\n"), 0o600))
		paths = append(paths, p)
	}

	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), ProfileStandalone, "1.0", append([]string{"--cache-dir", cacheDir}, paths...),
		strings.NewReader(""), &stdout, &stderr)

	assert.Equal(t, 1, code, "lint findings still decide the exit code")
	assert.Equal(t, 3, strings.Count(stdout.String(), "CV04"))
	assert.Equal(t, 1, strings.Count(stderr.String(), "lint cache not saved"), stderr.String())
}

// TestRunPrewarmsPredictModels checks that a resolving CLI run fetches the
// models its ML.PREDICT calls read before it analyzes, so their output is
// exact: the misspelling after a predicted column is reported. The model
// answers late, so a run that did not wait for it would miss the error. A
// model BigQuery does not have keeps the approximation.
func TestRunPrewarmsPredictModels(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/projects/live-proj/datasets/wh/tables/users":
			_, _ = w.Write([]byte(`{"tableReference": {"projectId": "live-proj", "datasetId": "wh", "tableId": "users"}, "type": "TABLE",
				"schema": {"fields": [{"name": "user_id", "type": "INT64"}, {"name": "country", "type": "STRING"}]}}`))
		case "/projects/live-proj/datasets/wh/models/churn":
			time.Sleep(100 * time.Millisecond)
			_, _ = w.Write([]byte(`{"modelReference": {"projectId": "live-proj", "datasetId": "wh", "modelId": "churn"}, "modelType": "LOGISTIC_REGRESSION",
				"labelColumns": [{"name": "predicted_str_label", "type": {"typeKind": "STRING"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	rest := catalog.NewRestClient(
		catalog.WithBaseURL(srv.URL),
		catalog.WithTokenProvider(func(_ context.Context) (string, error) { return "tok", nil }),
	)

	ws := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ws, "known.sql"), []byte("SELECT predicted_str_label, contry FROM ML.PREDICT(MODEL wh.churn, TABLE users)\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "unknown.sql"), []byte("SELECT predicted_x, contry FROM ML.PREDICT(MODEL wh.missing, TABLE users)\n"), 0o600))

	var stdout, stderr bytes.Buffer
	Run(t.Context(), ProfileBQPLS, "dev", []string{
		"--project", "live-proj", "--dataset", "wh",
		"--cache-dir", filepath.Join(ws, "cache"),
		"--bigquery-api", "--select", "semantic", "--format", "json", ws,
	}, strings.NewReader(""), &stdout, &stderr, catalog.WithRestClient(rest))

	var findings []struct {
		File    string `json:"file"`
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &findings), stdout.String()+stderr.String())

	byFile := map[string][]string{}
	for _, f := range findings {
		byFile[filepath.Base(f.File)] = append(byFile[filepath.Base(f.File)], f.Message)
	}

	require.Len(t, byFile["known.sql"], 1, "findings: %v", byFile)
	assert.Contains(t, byFile["known.sql"][0], "Unrecognized name: contry")
	assert.Empty(t, byFile["unknown.sql"], "an unknown model keeps the approximation")
}
