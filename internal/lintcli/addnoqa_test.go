package lintcli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/linter"
)

func runBQLint(t *testing.T, args ...string) (int, string, string) {
	t.Helper()

	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), ProfileStandalone, "dev", args, strings.NewReader(""), &stdout, &stderr)

	return code, stdout.String(), stderr.String()
}

func TestAddNoqaBaselinesIdempotentlyAndSafely(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	files := map[string]struct{ in, want string }{
		"merge.sql": {
			in: "SELECT COUNT(1) AS n, x = NULL AS y FROM t;\n" +
				"SELECT 1 AS a -- trailing comment\n" +
				"  , COUNT(1) AS b FROM t;\n",
			want: "SELECT COUNT(1) AS n, x = NULL AS y FROM t; -- noqa: CV04, CV05\n" +
				"SELECT 1 AS a -- trailing comment\n" +
				"  , COUNT(1) AS b FROM t; -- noqa: CV04\n",
		},
		"existing.sql": {
			in:   "SELECT COUNT(1) AS n, x = NULL AS y FROM t; -- noqa: CV05\n",
			want: "SELECT COUNT(1) AS n, x = NULL AS y FROM t; -- noqa: CV05, CV04\n",
		},
		"multiline.sql": {
			in: "SELECT COUNT(1) AS c, '''multi\n" +
				"line''' AS s,\n" +
				"       COUNT(1) AS d\n" +
				"  FROM t;\n" +
				"  SELECT x = NULL AS e, \"\"\"a\n" +
				"b\"\"\" AS f FROM t;\n",
			want: "-- bqlint: ignore-next-line CV04\n" +
				"SELECT COUNT(1) AS c, '''multi\n" +
				"line''' AS s,\n" +
				"       COUNT(1) AS d\n" +
				"  FROM t;\n" +
				"  -- bqlint: ignore-next-line CV05\n" +
				"  SELECT x = NULL AS e, \"\"\"a\n" +
				"b\"\"\" AS f FROM t;\n",
		},
		"model.sql.j2": {
			in: "SELECT {{ col }}, COUNT(1) AS n\n" +
				"  FROM {{ ref('t') }}\n" +
				" WHERE x = NULL;\n" +
				"SELECT COUNT(1) AS c, {{ some_macro(\n" +
				"    'x') }} AS m\n" +
				"  FROM t;\n",
			want: "SELECT {{ col }}, COUNT(1) AS n -- noqa: CV04\n" +
				"  FROM {{ ref('t') }}\n" +
				" WHERE x = NULL; -- noqa: CV05\n" +
				"-- bqlint: ignore-next-line CV04\n" +
				"SELECT COUNT(1) AS c, {{ some_macro(\n" +
				"    'x') }} AS m\n" +
				"  FROM t;\n",
		},
	}

	for name, f := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(f.in), 0o600))
	}

	code, stdout, stderr := runBQLint(t, "--no-cache", "--add-noqa", dir)
	assert.Equal(t, 0, code, "stderr: %s", stderr)
	assert.Contains(t, stdout, "to 4 file(s)")

	for name, f := range files {
		got, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		assert.Equal(t, f.want, string(got), name)
	}

	code, stdout, _ = runBQLint(t, "--no-cache", "--add-noqa", dir)
	assert.Equal(t, 0, code)
	assert.Contains(t, stdout, "Added 0 noqa suppression(s) to 0 file(s).")

	for name, f := range files {
		got, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		assert.Equal(t, f.want, string(got), "second run must not change %s", name)
	}

	// The baseline is clean: no findings remain and BQL001 never flags an
	// added directive as unused.
	code, stdout, stderr = runBQLint(t, "--no-cache", dir)
	assert.Equal(t, 0, code, "stdout: %s stderr: %s", stdout, stderr)
	assert.NotContains(t, stdout, "BQL001")
}

func TestAddNoqaReportsUnsuppressibleFindings(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	// The COUNT(1) line both starts and ends inside multi-line tokens, and the
	// stale noqa yields BQL001, which is never suppressible.
	src := "{% set v = [\n" +
		"  1] %}SELECT COUNT(1) AS q, '''z\n" +
		"y''' AS w FROM t;\n" +
		"SELECT 1 AS a; -- noqa: CV04\n"
	path := filepath.Join(dir, "stale.sql.j2")
	require.NoError(t, os.WriteFile(path, []byte(src), 0o600))

	code, _, stderr := runBQLint(t, "--no-cache", "--add-noqa", path)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "stale.sql.j2:2:15: CV04 not baselined")
	assert.Contains(t, stderr, "BQL001 not baselined")

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, src, string(got), "nothing safe to insert, file must be untouched")
}

func TestAddNoqaFlagValidation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for _, args := range [][]string{
		{"--add-noqa", "--fix", dir},
		{"--add-noqa", "--diff", dir},
		{"--add-noqa"},
	} {
		code, _, stderr := runBQLint(t, args...)
		assert.Equal(t, 2, code, "%v", args)
		assert.Contains(t, stderr, "--add-noqa", "%v", args)
	}
}

func TestPlanNoqaBaselineMergesCodesAndSkipsMetaDiagnostics(t *testing.T) {
	t.Parallel()

	src := "SELECT 1;\n"
	edit := func(code string) *linter.Edit {
		return &linter.Edit{Start: 9, End: 9, NewText: " -- noqa: " + code}
	}
	at := func(line, col int) linter.Range {
		return linter.Range{Start: linter.Position{Line: line, Character: col}}
	}

	plan := planNoqaBaseline(src, []linter.Diagnostic{
		{Code: "ST12", Range: at(0, 8), NoqaEdit: edit("ST12")},
		{Code: "AL04", Range: at(0, 0), NoqaEdit: edit("AL04")},
		{Code: "AL04", Range: at(0, 3), NoqaEdit: edit("AL04")},
		{Code: "syntax", Range: at(0, 1)},
	})

	assert.Equal(t, "SELECT 1; -- noqa: AL04, ST12\n", plan.Source)
	require.Len(t, plan.Added, 1)
	assert.Equal(t, []string{"AL04", "ST12"}, plan.Added[0].Codes)
	require.Len(t, plan.Skipped, 1)
	assert.Equal(t, "syntax", plan.Skipped[0].Code)

	unchanged := planNoqaBaseline(src, nil)
	assert.Equal(t, src, unchanged.Source)
	assert.Empty(t, unchanged.Added)
}
