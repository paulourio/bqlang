package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

func writeFolderCfg(t *testing.T, dir, content string) string {
	t.Helper()

	cfgPath := bqconfig.FolderConfigPath(dir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
	require.NoError(t, os.WriteFile(cfgPath, []byte(content), 0o600))

	return cfgPath
}

func TestConfigSchemas(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		toml string
		sql  string
		want string
	}{
		{
			name: "empty config uses defaults",
			toml: "",
			sql:  "select 1 as a",
			want: "SELECT 1 AS a\n",
		},
		{
			name: "comment-only config uses defaults",
			toml: "# formatting defaults\n",
			sql:  "select 1 as a",
			want: "SELECT 1 AS a\n",
		},
		{
			name: "format table section",
			toml: "[format]\nkeyword_style = \"LOWER_CASE\"\n",
			sql:  "SELECT 1 AS a",
			want: "select 1 as a\n",
		},
		{
			name: "format table section with indentation",
			toml: "[format]\nkeyword_style = \"LOWER_CASE\"\nindentation = 4\n",
			sql:  "SELECT a, b FROM t WHERE a = 1 AND b = 2",
			want: "select a, b\n  from t\n where a = 1\n   and b = 2\n",
		},
		{
			name: "format styles overlay falls back to base format for stdin",
			toml: "[format]\nkeyword_style = \"LOWER_CASE\"\n\n[[format.styles]]\nname = \"second\"\ninclude = \"*.sql\"\n[format.styles.options]\nkeyword_style = \"UPPER_CASE\"\n",
			sql:  "SELECT 1 AS a",
			want: "select 1 as a\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			cfgPath := writeFolderCfg(t, dir, tc.toml)

			var stdout, stderr bytes.Buffer

			code := run([]string{"-config", cfgPath}, strings.NewReader(tc.sql), &stdout, &stderr)
			require.Equal(t, 0, code, stderr.String())
			assert.Empty(t, stderr.String())
			assert.Equal(t, tc.want, stdout.String())
		})
	}
}

func TestConfigValidationErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		toml    string
		wantErr string
	}{
		{
			name:    "malformed toml syntax",
			toml:    "[format]\nkeyword_style = [unclosed\n",
			wantErr: "parse config",
		},
		{
			name:    "unknown top-level key",
			toml:    "unknown_option = true\n",
			wantErr: `unknown option "unknown_option"`,
		},
		{
			name:    "unknown key in format section",
			toml:    "[format]\nunknown_option = true\n",
			wantErr: `unknown option "format.unknown_option"`,
		},
		{
			name:    "legacy options section rejected",
			toml:    "[options]\nindentation = 2\n",
			wantErr: "options",
		},
		{
			name:    "legacy print_options section rejected",
			toml:    "[print_options]\nindentation = 2\n",
			wantErr: "print_options",
		},
		{
			name:    "legacy styles section rejected",
			toml:    "[[styles]]\nname = \"s\"\n",
			wantErr: "styles",
		},
		{
			name:    "unknown field inside format.styles entry",
			toml:    "[[format.styles]]\nname = \"s\"\nunknown_field = \"x\"\n",
			wantErr: `unknown option "format.styles.unknown_field"`,
		},
		{
			name:    "unknown key inside second format.styles.options entry",
			toml:    "[[format.styles]]\nname = \"a\"\n[format.styles.options]\nindentation = 2\n[[format.styles]]\nname = \"b\"\n[format.styles.options]\nbad_opt = 1\n",
			wantErr: `unknown option "format.styles.options.bad_opt"`,
		},
		{
			name:    "invalid regex in style",
			toml:    "[[format.styles]]\nname = \"bad\"\nregex = \"[unclosed\"\n",
			wantErr: `style "bad" regex`,
		},
		{
			name:    "invalid include glob in style",
			toml:    "[[format.styles]]\nname = \"s\"\ninclude = \"[unclosed\"\n",
			wantErr: "syntax error in pattern",
		},
		{
			name:    "negative integer option",
			toml:    "[format]\nindentation = -1\n",
			wantErr: "invalid print option",
		},
		{
			name:    "invalid enum option in style",
			toml:    "[[format.styles]]\nname = \"s\"\n[format.styles.options]\nkeyword_style = \"BAD\"\n",
			wantErr: "invalid print option",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "cfg.toml")
			require.NoError(t, os.WriteFile(cfgPath, []byte(tc.toml), 0o600))

			var stdout, stderr bytes.Buffer

			code := run([]string{"-config", cfgPath}, strings.NewReader("SELECT 1"), &stdout, &stderr)
			assert.Equal(t, 2, code)
			assert.Empty(t, stdout.String())
			assert.Contains(t, stderr.String(), tc.wantErr)
		})
	}

	t.Run("missing and directory -config paths fail cleanly", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()

		var stdout, stderr bytes.Buffer

		code := run([]string{"-config", filepath.Join(dir, "does_not_exist.toml")}, strings.NewReader("SELECT 1"), &stdout, &stderr)
		assert.Equal(t, 2, code)
		assert.Contains(t, stderr.String(), "read config")

		stdout.Reset()
		stderr.Reset()

		code = run([]string{"-config", dir}, strings.NewReader("SELECT 1"), &stdout, &stderr)
		assert.Equal(t, 2, code)
		assert.Contains(t, stderr.String(), "read config")
	})
}

func TestConfigStyleMatchingAcrossWorkingDirs(t *testing.T) {
	// Uses t.Chdir, so this test intentionally runs sequentially.
	repo := t.TempDir()
	martDir := filepath.Join(repo, "mart")
	stagingDir := filepath.Join(repo, "staging")
	deepDir := filepath.Join(repo, "analytics", "deep")
	outsideDir := t.TempDir()

	require.NoError(t, os.MkdirAll(martDir, 0o750))
	require.NoError(t, os.MkdirAll(stagingDir, 0o750))
	require.NoError(t, os.MkdirAll(deepDir, 0o750))

	cfgContent := `
[format]
keyword_style = "UPPER_CASE"
bool_style = "UPPER_CASE"
null_style = "UPPER_CASE"

[[format.styles]]
name = "mart_regex"
regex = "^mart/"
[format.styles.options]
keyword_style = "LOWER_CASE"

[[format.styles]]
name = "staging_path_glob"
include = "staging/*.sql"
[format.styles.options]
keyword_style = "LOWER_CASE"
bool_style = "LOWER_CASE"

[[format.styles]]
name = "jinja_basename_glob"
include = "*.sql.j2"
[format.styles.options]
keyword_style = "LOWER_CASE"
null_style = "LOWER_CASE"
`
	writeFolderCfg(t, repo, cfgContent)

	martFile := filepath.Join(martDir, "orders.sql")
	stagingFile := filepath.Join(stagingDir, "raw.sql")
	jinjaFile := filepath.Join(deepDir, "model.sql.j2")
	plainFile := filepath.Join(deepDir, "plain.sql")

	require.NoError(t, os.WriteFile(martFile, []byte("SELECT TRUE, NULL"), 0o600))
	require.NoError(t, os.WriteFile(stagingFile, []byte("SELECT TRUE, NULL"), 0o600))
	require.NoError(t, os.WriteFile(jinjaFile, []byte("SELECT TRUE, NULL"), 0o600))
	require.NoError(t, os.WriteFile(plainFile, []byte("SELECT TRUE, NULL"), 0o600))

	// From repo root with relative paths.
	t.Chdir(repo)

	for _, tc := range []struct {
		arg  string
		want string
	}{
		{"mart/orders.sql", "select TRUE, NULL\n"},
		{"staging/raw.sql", "select true, NULL\n"},
		{"analytics/deep/model.sql.j2", "select TRUE, null\n"},
		{"analytics/deep/plain.sql", "SELECT TRUE, NULL\n"},
	} {
		var stdout, stderr bytes.Buffer

		code := run([]string{tc.arg}, strings.NewReader(""), &stdout, &stderr)
		require.Equal(t, 0, code, stderr.String())
		assert.Equal(t, tc.want, stdout.String(), "from repo root: %s", tc.arg)
	}

	// From mart/ subdir: regex "^mart/" must still match orders.sql.
	t.Chdir(martDir)

	var stdout, stderr bytes.Buffer

	code := run([]string{"orders.sql"}, strings.NewReader(""), &stdout, &stderr)
	require.Equal(t, 0, code, stderr.String())
	assert.Equal(t, "select TRUE, NULL\n", stdout.String())

	// From staging/ subdir: path-qualified include "staging/*.sql" must still match raw.sql.
	t.Chdir(stagingDir)
	stdout.Reset()
	stderr.Reset()

	code = run([]string{"raw.sql"}, strings.NewReader(""), &stdout, &stderr)
	require.Equal(t, 0, code, stderr.String())
	assert.Equal(t, "select true, NULL\n", stdout.String())

	// Stdin from mart/ discovers repo/.bqlang/config.toml and uses base [format] (not file filters).
	t.Chdir(martDir)
	stdout.Reset()
	stderr.Reset()

	code = run(nil, strings.NewReader("select true, null"), &stdout, &stderr)
	require.Equal(t, 0, code, stderr.String())
	assert.Equal(t, "SELECT TRUE, NULL\n", stdout.String())

	// From an unrelated cwd with absolute paths: both regex and path-qualified include must match.
	t.Chdir(outsideDir)

	for _, tc := range []struct {
		arg  string
		want string
	}{
		{martFile, "select TRUE, NULL\n"},
		{stagingFile, "select true, NULL\n"},
		{jinjaFile, "select TRUE, null\n"},
		{plainFile, "SELECT TRUE, NULL\n"},
	} {
		stdout.Reset()
		stderr.Reset()

		code = run([]string{tc.arg}, strings.NewReader(""), &stdout, &stderr)
		require.Equal(t, 0, code, stderr.String())
		assert.Equal(t, tc.want, stdout.String(), "absolute path: %s", tc.arg)
	}
}

func TestConfigNestedDiscoveryAndExplicitOverride(t *testing.T) {
	t.Parallel()

	t.Run("nested .bqlang/config.toml overrides parent without leaking to sibling", func(t *testing.T) {
		t.Parallel()

		root := t.TempDir()
		childDir := filepath.Join(root, "child", "deep")
		siblingDir := filepath.Join(root, "sibling")
		require.NoError(t, os.MkdirAll(childDir, 0o750))
		require.NoError(t, os.MkdirAll(siblingDir, 0o750))

		writeFolderCfg(t, root, "[format]\nkeyword_style = \"LOWER_CASE\"\n")
		writeFolderCfg(t, filepath.Join(root, "child"), "[format]\nkeyword_style = \"UPPER_CASE\"\n")

		childFile := filepath.Join(childDir, "a.sql")
		siblingFile := filepath.Join(siblingDir, "b.sql")
		require.NoError(t, os.WriteFile(childFile, []byte("select 1"), 0o600))
		require.NoError(t, os.WriteFile(siblingFile, []byte("SELECT 2"), 0o600))

		var stdout, stderr bytes.Buffer

		code := run([]string{childFile, siblingFile}, strings.NewReader(""), &stdout, &stderr)
		require.Equal(t, 0, code, stderr.String())
		assert.Equal(t, "SELECT 1\nselect 2\n", stdout.String())
	})

	t.Run("explicit -config overrides broken local .bqlang/config.toml and matches external paths", func(t *testing.T) {
		t.Parallel()

		cfgDir := t.TempDir()
		workDir := t.TempDir()
		subDir := filepath.Join(workDir, "special")
		require.NoError(t, os.MkdirAll(subDir, 0o750))

		// Broken local config that must be ignored when -config is set.
		writeFolderCfg(t, subDir, "broken = [[[")

		externalCfg := filepath.Join(cfgDir, "shared.toml")
		require.NoError(t, os.WriteFile(externalCfg, []byte(`
[format]
keyword_style = "UPPER_CASE"

[[format.styles]]
name = "special"
regex = "special/[^/]+\\.sql$"
[format.styles.options]
keyword_style = "LOWER_CASE"
`), 0o600))

		targetFile := filepath.Join(subDir, "q.sql")
		require.NoError(t, os.WriteFile(targetFile, []byte("SELECT 1"), 0o600))

		var stdout, stderr bytes.Buffer

		code := run([]string{"-config", externalCfg, targetFile}, strings.NewReader(""), &stdout, &stderr)
		require.Equal(t, 0, code, stderr.String())
		assert.Equal(t, "select 1\n", stdout.String())
	})

	t.Run("broken discovered .bqlang/config.toml fails all files in directory cleanly", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFolderCfg(t, dir, "unknown_key = 42\n")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "a.sql"), []byte("SELECT 1"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "b.sql"), []byte("SELECT 2"), 0o600))

		var stdout, stderr bytes.Buffer

		code := run([]string{dir}, strings.NewReader(""), &stdout, &stderr)
		assert.Equal(t, 2, code)
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), `unknown option "unknown_key"`)
	})

	t.Run("first matching style wins across overlapping regex and include filters", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		writeFolderCfg(t, dir, `
[format]
keyword_style = "UPPER_CASE"
bool_style = "UPPER_CASE"

[[format.styles]]
name = "specific"
regex = "^priority_"
include = "*.bql"
[format.styles.options]
keyword_style = "LOWER_CASE"

[[format.styles]]
name = "catchall"
include = "*.sql"
[format.styles.options]
keyword_style = "UPPER_CASE"
bool_style = "LOWER_CASE"
`)

		prioritySQL := filepath.Join(dir, "priority_one.sql")
		bqlFile := filepath.Join(dir, "other.bql")
		normalSQL := filepath.Join(dir, "normal.sql")
		otherTxt := filepath.Join(dir, "manual.txt")

		for _, p := range []string{prioritySQL, bqlFile, normalSQL, otherTxt} {
			require.NoError(t, os.WriteFile(p, []byte("SELECT TRUE"), 0o600))
		}

		var stdout, stderr bytes.Buffer

		code := run([]string{prioritySQL, bqlFile, normalSQL, otherTxt}, strings.NewReader(""), &stdout, &stderr)
		require.Equal(t, 0, code, stderr.String())
		assert.Equal(t, "select TRUE\nselect TRUE\nSELECT true\nSELECT TRUE\n", stdout.String())
	})
}
