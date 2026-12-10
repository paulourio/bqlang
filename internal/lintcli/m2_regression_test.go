package lintcli_test

import (
	"bytes"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"

	"github.com/paulourio/bqlang/internal/lintcli"
	"github.com/paulourio/bqlang/linter"
)

func TestP108AddNoqaJinjaRightTrimDelimiters(t *testing.T) {
	dir := t.TempDir()
	sqlPath := filepath.Join(dir, "trim.sql")
	// Trigger single-code and multi-code findings on lines ending with -}} (with trailing spaces) and -%}.
	sql := strings.Join([]string{
		"SELECT COUNT(1) FROM proj.ds.{{ tbl -}}   ",
		"WHERE IFNULL(a, b) = 'x' {% if x -%}",
		"  AND c = COUNT(1) AND d = IFNULL(e, f) AND g = {{ y -}}  ",
		"{% endif %}",
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(sqlPath, []byte(sql), 0o600))

	var stdout, stderr bytes.Buffer
	opts, code := lintcli.ParseArgs(lintcli.ProfileStandalone, "v1.26.0", []string{
		"--no-cache",
		"--select", "CV04,CV02",
		"--add-noqa",
		sqlPath,
	}, &stdout, &stderr)
	require.Equal(t, -1, code, "stderr=%s", stderr.String())

	exitCode := lintcli.Execute(t.Context(), opts, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 0, exitCode, "stdout=%q stderr=%q", stdout.String(), stderr.String())

	updatedBytes, err := os.ReadFile(sqlPath)
	require.NoError(t, err)
	updated := string(updatedBytes)
	assert.Contains(t, updated, "{{ tbl -}}{# noqa: CV04 -#}\n",
		"trailing spaces after -}} must be replaced cleanly with no space before {# noqa: ... -#}: %q", updated)
	assert.Contains(t, updated, "{% if x -%}{# noqa: CV02 -#}\n",
		"-%} must be followed immediately by {# noqa: ... -#} with zero leading space: %q", updated)
	assert.Contains(t, updated, "{{ y -}}{# noqa: CV02, CV04 -#}\n",
		"multi-code -}} must combine codes cleanly with zero leading space: %q", updated)

	// Re-checking the updated file with BQL001/BQL002 active must produce 0 diagnostics.
	stdout.Reset()
	stderr.Reset()
	checkOpts, code := lintcli.ParseArgs(lintcli.ProfileStandalone, "v1.26.0", []string{
		"--no-cache",
		"--select", "CV04,CV02,BQL001,BQL002",
		sqlPath,
	}, &stdout, &stderr)
	require.Equal(t, -1, code)
	checkExit := lintcli.Execute(t.Context(), checkOpts, strings.NewReader(""), &stdout, &stderr)
	assert.Equal(t, 0, checkExit, "re-check after --add-noqa must have 0 diagnostics: stdout=%q stderr=%q", stdout.String(), stderr.String())
}

func TestP220StatCacheInvalidatedWhenDirectiveEnablesResolve(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	schemaDir := filepath.Join(dir, "schemas")
	tablePath := filepath.Join(schemaDir, "proj", "ds", "t.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(tablePath), 0o750))
	require.NoError(t, os.WriteFile(tablePath, []byte(`[{"name":"a","type":"STRING"}]`), 0o600))

	sqlPath := filepath.Join(dir, "query.sql")
	sql := strings.Join([]string{
		"-- bqlang: lint.resolve = true",
		`-- bqlang: lint.select = ["RF01", "BQL004"]`,
		"SELECT b FROM proj.ds.t;",
		"",
	}, "\n")
	require.NoError(t, os.WriteFile(sqlPath, []byte(sql), 0o600))

	runCheck := func() (int, string, string) {
		var stdout, stderr bytes.Buffer
		opts, code := lintcli.ParseArgs(lintcli.ProfileStandalone, "v1.26.0", []string{
			"--cache-dir", cacheDir,
			"--schema-dir", schemaDir,
			sqlPath,
		}, &stdout, &stderr)
		require.Equal(t, -1, code, "stderr=%s", stderr.String())
		exitCode := lintcli.Execute(t.Context(), opts, strings.NewReader(""), &stdout, &stderr)

		return exitCode, stdout.String(), stderr.String()
	}

	// Run 1: column `b` does not exist in schema -> non-zero exit, cached under resolved digest + schema hash.
	exit1, out1, err1 := runCheck()
	assert.NotEqual(t, 0, exit1, "expected missing column b diagnostic on run 1: out=%q err=%q", out1, err1)

	// Update schema externally without touching query.sql.
	require.NoError(t, os.WriteFile(tablePath, []byte(`[{"name":"a","type":"STRING"},{"name":"b","type":"STRING"}]`), 0o600))

	// Run 2: stat cache must NOT return stale failure; content/schema validation must re-check and pass.
	exit2, out2, err2 := runCheck()
	assert.Equal(t, 0, exit2, "expected stat-cache invalidation after schema change: out=%q err=%q", out2, err2)
}

func TestP220P217WorkerPoolStatementResolveDirective(t *testing.T) {
	dir := t.TempDir()
	schemaDir := filepath.Join(dir, "schemas")
	tablePath := filepath.Join(schemaDir, "proj", "ds", "t.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(tablePath), 0o750))
	require.NoError(t, os.WriteFile(tablePath, []byte(`[{"name":"a","type":"STRING"}]`), 0o600))

	// q1.sql has file-level lint.resolve = false with a statement-level lint.resolve = true;
	// q2.sql and q3.sql ensure the parallel run uses worker subprocesses under --workers 2.
	q1 := strings.Join([]string{
		"-- bqlang: lint.resolve = false",
		`-- bqlang: lint.select = ["RF01", "BQL004"]`,
		"SELECT missing_ignored FROM proj.ds.t;",
		"",
		"-- bqlang: lint.resolve = true",
		"SELECT missing_col FROM proj.ds.t;",
		"",
	}, "\n")
	q2 := "SELECT 1;\n"
	q3 := strings.Join([]string{
		"-- bqlang: lint.resolve = true",
		`-- bqlang: lint.select = ["RF01", "BQL004"]`,
		"SELECT missing_col2 FROM proj.ds.t;",
		"",
	}, "\n")

	p1 := filepath.Join(dir, "q1.sql")
	p2 := filepath.Join(dir, "q2.sql")
	p3 := filepath.Join(dir, "q3.sql")
	require.NoError(t, os.WriteFile(p1, []byte(q1), 0o600))
	require.NoError(t, os.WriteFile(p2, []byte(q2), 0o600))
	require.NoError(t, os.WriteFile(p3, []byte(q3), 0o600))

	runWithWorkers := func(workers string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		opts, code := lintcli.ParseArgs(lintcli.ProfileStandalone, "v1.26.0", []string{
			"--no-cache",
			"--workers", workers,
			"--schema-dir", schemaDir,
			"--format", "concise",
			p1, p2, p3,
		}, &stdout, &stderr)
		require.Equal(t, -1, code, "stderr=%s", stderr.String())
		exitCode := lintcli.Execute(t.Context(), opts, strings.NewReader(""), &stdout, &stderr)

		return exitCode, stdout.String(), stderr.String()
	}

	exit1, out1, err1 := runWithWorkers("1")
	exit2, out2, err2 := runWithWorkers("2")

	assert.Equal(t, 1, exit1, "out1=%q err1=%q", out1, err1)
	assert.Equal(t, exit1, exit2, "worker pool exit code must match single-worker: out2=%q err2=%q", out2, err2)
	assert.Equal(t, err1, err2, "worker pool stderr must match single-worker")
	assert.Equal(t, out1, out2, "worker pool output must match single-worker")
	assert.Contains(t, out2, "missing_col")
	assert.Contains(t, out2, "missing_col2")
	assert.NotContains(t, out2, "missing_ignored")
}

func readLintCacheUpdatedAt(t *testing.T, cacheDir, absPath string) int64 {
	t.Helper()

	dbPath := filepath.Join(cacheDir, linter.LintCacheFilename)
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	var updatedAt int64
	err = db.QueryRow(`SELECT updated_at FROM lint_file_cache WHERE path_key = ?`, absPath).Scan(&updatedAt)
	require.NoError(t, err)

	return updatedAt
}

func TestV1_9StatementLevelResolveCacheHitAndSchemaInvalidation(t *testing.T) {
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "cache")
	schemaDir := filepath.Join(dir, "schemas")
	tablePath := filepath.Join(schemaDir, "proj", "ds", "t.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(tablePath), 0o750))
	require.NoError(t, os.WriteFile(tablePath, []byte(`[{"name":"a","type":"STRING"},{"name":"b","type":"STRING"}]`), 0o600))

	cases := []struct {
		name string
		sql  string
	}{
		{
			name: "with_file_level_select_and_stmt_resolve",
			sql: strings.Join([]string{
				`-- bqlang: lint.select = ["RF01", "BQL004"]`,
				"SELECT 1;",
				"-- bqlang: lint.resolve = true",
				"SELECT b FROM proj.ds.t;",
				"",
			}, "\n"),
		},
		{
			name: "stmt_resolve_only_without_file_directives",
			sql: strings.Join([]string{
				"SELECT 1;",
				"-- bqlang: lint.resolve = true",
				"SELECT b FROM proj.ds.t;",
				"",
			}, "\n"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(tablePath, []byte(`[{"name":"a","type":"STRING"},{"name":"b","type":"STRING"}]`), 0o600))

			sqlPath := filepath.Join(dir, tc.name+".sql")
			require.NoError(t, os.WriteFile(sqlPath, []byte(tc.sql), 0o600))
			past := time.Now().Add(-10 * time.Second)
			require.NoError(t, os.Chtimes(sqlPath, past, past))

			runWithSchema := func(sDir string) (int, string, string) {
				var stdout, stderr bytes.Buffer
				opts, code := lintcli.ParseArgs(lintcli.ProfileStandalone, "v1.26.0", []string{
					"--cache-dir", cacheDir,
					"--schema-dir", sDir,
					sqlPath,
				}, &stdout, &stderr)
				require.Equal(t, -1, code, "stderr=%s", stderr.String())
				exitCode := lintcli.Execute(t.Context(), opts, strings.NewReader(""), &stdout, &stderr)

				return exitCode, stdout.String(), stderr.String()
			}

			// Run 1: populate cache.
			exit1, out1, err1 := runWithSchema(schemaDir)
			require.Equal(t, 0, exit1, "out=%q err=%q", out1, err1)
			t1 := readLintCacheUpdatedAt(t, cacheDir, sqlPath)

			// Run 2: unchanged file and schema must hit cache without rewriting lint_cache.db.
			time.Sleep(2 * time.Millisecond)
			exit2, out2, err2 := runWithSchema(schemaDir)
			require.Equal(t, 0, exit2, "out=%q err=%q", out2, err2)
			t2 := readLintCacheUpdatedAt(t, cacheDir, sqlPath)
			assert.Equal(t, t1, t2, "statement-level lint.resolve=true must hit cache on Run 2 without rewriting DB")

			// Run 3: schema changes without touching SQL file -> must invalidate and fail.
			require.NoError(t, os.WriteFile(tablePath, []byte(`[{"name":"a","type":"STRING"}]`), 0o600))
			exit3, out3, err3 := runWithSchema(schemaDir)
			assert.Equal(t, 1, exit3, "schema removal of column b must invalidate cached pass: out=%q err=%q", out3, err3)

			// Run 4: alternate schema dir with column b present must not collide with cached failure.
			altSchemaDir := filepath.Join(dir, "alt_schemas_"+tc.name)
			altTablePath := filepath.Join(altSchemaDir, "proj", "ds", "t.json")
			require.NoError(t, os.MkdirAll(filepath.Dir(altTablePath), 0o750))
			require.NoError(t, os.WriteFile(altTablePath, []byte(`[{"name":"a","type":"STRING"},{"name":"b","type":"STRING"}]`), 0o600))
			exit4, out4, err4 := runWithSchema(altSchemaDir)
			assert.Equal(t, 0, exit4, "switching --schema-dir must not serve stale failure: out=%q err=%q", out4, err4)
		})
	}
}
