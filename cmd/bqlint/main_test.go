package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/lintcli"
)

func setupBqlintWorkspace(t *testing.T) string {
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

	cfgPath := bqconfig.FolderConfigPath(ws)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
	require.NoError(t, os.WriteFile(cfgPath, []byte("[lint]\ncache_dir = \""+filepath.ToSlash(filepath.Join(ws, "cache"))+"\"\n"), 0o600))

	return ws
}

func bqlintCatalogArgs(ws string) []string {
	return []string{
		"--project", "corp",
		"--dataset", "sales",
		"--schema-dir", filepath.Join(ws, "schemas"),
		"--cache-dir", filepath.Join(ws, "cache"),
	}
}

func TestBqlintDefaultResolveFalseZeroCacheDBAndZeroHTTP(t *testing.T) {
	t.Parallel()

	ws := setupBqlintWorkspace(t)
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

	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"--format", "json", queryPath}, strings.NewReader(""), &stdout, &stderr, catalog.WithRestClient(rest))
	assert.Equal(t, 0, code, stderr.String())
	assert.Equal(t, "[]\n", stdout.String())
	assert.Equal(t, int32(0), httpCalls.Load())

	var storeCreates atomic.Int32
	stdout.Reset()
	stderr.Reset()
	code = lintcli.Execute(t.Context(), lintcli.Options{
		Profile: ProfileStandaloneOrDefault(),
		Format:  lintcli.FormatJSON,
		Paths:   []string{queryPath},
		StoreOptions: []catalog.StoreOption{
			catalog.WithRestClient(rest),
		},
		OnStoreCreate: func(_ *bqconfig.LSPOptions) {
			storeCreates.Add(1)
		},
	}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 0, code, stderr.String())
	assert.Equal(t, int32(0), storeCreates.Load())

	var cacheDBFound bool
	require.NoError(t, filepath.WalkDir(ws, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == "cache.db" {
			cacheDBFound = true
		}

		return nil
	}))
	assert.False(t, cacheDBFound, "bqlint default --resolve=false must not create cache.db")
}

func ProfileStandaloneOrDefault() lintcli.Profile {
	return lintcli.ProfileStandalone
}

func TestBqlintResolveTrueCheckAliasAndSelectors(t *testing.T) {
	t.Parallel()

	ws := setupBqlintWorkspace(t)
	queryPath := filepath.Join(ws, "q.sql")
	require.NoError(t, os.WriteFile(queryPath, []byte("SELECT total_amt FROM orders\n"), 0o600))

	// Pass catalog flags with --bigquery-api=false so offline schema_dirs are used cleanly.
	catArgs := bqlintCatalogArgs(ws)
	var stdout, stderr bytes.Buffer
	code := run(
		t.Context(),
		append(append([]string{"check", "--resolve=true", "--bigquery-api=false", "--format", "json"}, catArgs...), queryPath),
		strings.NewReader(""),
		&stdout,
		&stderr,
	)
	assert.Equal(t, 1, code, stderr.String())

	var findings []lintcli.Finding
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &findings))
	require.Len(t, findings, 2)
	assert.Equal(t, "bqlint", findings[0].Source)
	assert.Equal(t, "BQP001", findings[0].Code)
	assert.Equal(t, "BQP003", findings[1].Code)

	// Legacy slug alias works in --ignore.
	stdout.Reset()
	stderr.Reset()
	code = run(
		t.Context(),
		append(append([]string{"--resolve=true", "--bigquery-api=false", "--ignore", "require_partition_filter", "--format", "json"}, catArgs...), queryPath),
		strings.NewReader(""),
		&stdout,
		&stderr,
	)
	assert.Equal(t, 1, code, stderr.String())
	findings = nil
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &findings))
	require.Len(t, findings, 1)
	assert.Equal(t, "BQP003", findings[0].Code)
}

func TestBqlintStdinGitignoreFormatsAndExitCodes(t *testing.T) {
	t.Parallel()

	ws := setupBqlintWorkspace(t)
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".gitignore"), []byte("ignored_dir/\n"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "ignored_dir"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "ignored_dir", "bad.sql"), []byte("SELECT 1\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "ok.sql.j2"), []byte("SELECT {{ 1 }}\n"), 0o600))

	// Directory walk skips ignored_dir and passes cleanly.
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"--format", "json", ws}, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 0, code, stderr.String())
	assert.Equal(t, "[]\n", stdout.String())

	// Stdin with --stdin-filename + --resolve=true discovers .bqlang/config.toml.
	catArgs := bqlintCatalogArgs(ws)
	stdout.Reset()
	stderr.Reset()
	code = run(
		t.Context(),
		append([]string{"--resolve=true", "--bigquery-api=false", "--stdin-filename", filepath.Join(ws, "stdin.sql"), "--format", "text"}, catArgs...),
		strings.NewReader("SELECT total_amt FROM orders\n"),
		&stdout,
		&stderr,
	)
	assert.Equal(t, 1, code, stderr.String())
	assert.Contains(t, stdout.String(), "warning[BQP001]")
	assert.Contains(t, stdout.String(), "warning[BQP003]")

	// --select BQP001 with --resolve=false logs warning to stderr and exits 0.
	stdout.Reset()
	stderr.Reset()
	code = run(
		t.Context(),
		[]string{"--resolve=false", "--select", "BQP001", "--format", "json", filepath.Join(ws, "ok.sql.j2")},
		strings.NewReader(""),
		&stdout,
		&stderr,
	)
	assert.Equal(t, 0, code, stderr.String())
	assert.Contains(t, strings.ToLower(stderr.String()), "resolve")

	// --fail-on error returns 0 when only warnings are emitted.
	stdout.Reset()
	stderr.Reset()
	code = run(
		t.Context(),
		append([]string{"--resolve=true", "--bigquery-api=false", "--fail-on", "error", "--stdin-filename", filepath.Join(ws, "stdin.sql")}, catArgs...),
		strings.NewReader("SELECT total_amt FROM orders\n"),
		&stdout,
		&stderr,
	)
	assert.Equal(t, 0, code, stderr.String())
	assert.Contains(t, stdout.String(), "warning[BQP001]")

	// Version and help return 0.
	stdout.Reset()
	stderr.Reset()
	assert.Equal(t, 0, run(t.Context(), []string{"version"}, strings.NewReader(""), &stdout, &stderr))
	assert.Contains(t, stdout.String(), "bqlint ")

	stdout.Reset()
	stderr.Reset()
	assert.Equal(t, 0, run(t.Context(), []string{"-h"}, strings.NewReader(""), &stdout, &stderr))

	// Invalid arg returns 2.
	stdout.Reset()
	stderr.Reset()
	assert.Equal(t, 2, run(t.Context(), []string{"--format", "invalid", filepath.Join(ws, "ok.sql.j2")}, strings.NewReader(""), &stdout, &stderr))
	assert.NotEmpty(t, stderr.String())
}

func TestBqlintM2SubcommandsFixDiffAndDashStdin(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	cacheDir := filepath.Join(ws, "cache")
	qPath := filepath.Join(ws, "q.sql")
	require.NoError(t, os.WriteFile(qPath, []byte("SELECT COUNT(1) AS c FROM users\n"), 0o600))

	// rules subcommand
	var rOut, rErr bytes.Buffer
	assert.Equal(t, 0, run(t.Context(), []string{"rules", "CV04"}, strings.NewReader(""), &rOut, &rErr))
	assert.Contains(t, rOut.String(), "count-rows-style")

	// --diff on stdin via "-"
	var dOut, dErr bytes.Buffer
	assert.Equal(t, 1, run(t.Context(), []string{"--diff", "-"}, strings.NewReader("SELECT COUNT(1) FROM users\n"), &dOut, &dErr))
	assert.Contains(t, dOut.String(), "+SELECT COUNT(*)")

	// --fix updates file and writes lint_cache.db, clean removes lint_cache.db
	var fOut, fErr bytes.Buffer
	assert.Equal(t, 0, run(t.Context(), []string{"--fix", "--cache-dir", cacheDir, qPath}, strings.NewReader(""), &fOut, &fErr))
	fixed, err := os.ReadFile(qPath)
	require.NoError(t, err)
	assert.Equal(t, "SELECT COUNT(*) AS c FROM users\n", string(fixed))

	var cOut, cErr bytes.Buffer
	assert.Equal(t, 0, run(t.Context(), []string{"clean", "--cache-dir", cacheDir}, strings.NewReader(""), &cOut, &cErr))
	_, statErr := os.Stat(filepath.Join(cacheDir, "lint_cache.db"))
	require.ErrorIs(t, statErr, os.ErrNotExist)
}
