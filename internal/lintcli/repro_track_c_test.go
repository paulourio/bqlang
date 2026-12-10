package lintcli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/internal/lintcli"
)

// C10: CLI `Execute` ignores in-file `-- bqlang: lint.fail_on` (returning wrong exit codes)
// and overrides in-file `-- bqlang: lint.resolve` via `CheckOptions.Resolve`.
func TestRepro_C10_CLI_IgnoresInFileFailOnAndResolveDirectives(t *testing.T) {
	t.Run("in_file_lint_fail_on_error_still_exits_1_on_warning", func(t *testing.T) {
		dir := t.TempDir()
		sqlPath := filepath.Join(dir, "query.sql")
		sql := "-- bqlang: lint.fail_on = \"error\"\nSELECT COUNT(1) FROM proj.ds.t;\n"
		require.NoError(t, os.WriteFile(sqlPath, []byte(sql), 0o600))

		var stdout, stderr bytes.Buffer
		opts, code := lintcli.ParseArgs(lintcli.ProfileStandalone, "v1.25.0", []string{"--no-cache", "--select", "CV04,BQL004", sqlPath}, &stdout, &stderr)
		require.Equal(t, -1, code)

		exitCode := lintcli.Execute(t.Context(), opts, strings.NewReader(""), &stdout, &stderr)
		if exitCode != 0 {
			t.Fatalf("bqlint ignored `-- bqlang: lint.fail_on = \"error\"` and returned exit code %d instead of 0 for warning CV04 (stdout=%q stderr=%q)",
				exitCode, stdout.String(), stderr.String())
		}
	})

	t.Run("in_file_lint_resolve_true_overridden_by_cli_default_resolve_false", func(t *testing.T) {
		dir := t.TempDir()
		schemaDir := filepath.Join(dir, "schemas", "proj", "ds")
		require.NoError(t, os.MkdirAll(schemaDir, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(schemaDir, "t.json"), []byte(`[{"name":"a","type":"STRING"}]`), 0o600))

		sqlPath := filepath.Join(dir, "query.sql")
		sql := strings.Join([]string{
			"-- bqlang: lint.resolve = true",
			`-- bqlang: lint.select = ["RF01", "BQL004"]`,
			"SELECT nonexistent_col FROM proj.ds.t;",
			"",
		}, "\n")
		require.NoError(t, os.WriteFile(sqlPath, []byte(sql), 0o600))

		var stdout, stderr bytes.Buffer
		opts, code := lintcli.ParseArgs(lintcli.ProfileStandalone, "v1.25.0", []string{"--no-cache", "--schema-dir", filepath.Join(dir, "schemas"), sqlPath}, &stdout, &stderr)
		require.Equal(t, -1, code)

		exitCode := lintcli.Execute(t.Context(), opts, strings.NewReader(""), &stdout, &stderr)
		if exitCode == 0 {
			t.Fatalf("bqlint ignored `-- bqlang: lint.resolve = true` even with --schema-dir provided: exitCode=%d stdout=%q stderr=%q",
				exitCode, stdout.String(), stderr.String())
		}
	})
}

// C11: `--format=full` and `--format=gitlab` split source only on `\n`, diverging from `syntax.LineIndex`
// on CR-only (`\r`) files: findings on line >= 2 silently lose their snippet and line-based GitLab fingerprint,
// while findings on line 1 dump the entire multi-line file with raw `\r` into line 1's snippet and fingerprint.
func TestRepro_C11_Reporters_CROnlyLineEndingsDropSnippetsAndCorruptFingerprints(t *testing.T) {
	dir := t.TempDir()
	sqlPath := filepath.Join(dir, "cr_only.sql")
	// 3 CR-delimited lines: CV04 is on line 2.
	sql := "SELECT 1;\rSELECT COUNT(1) FROM proj.ds.t;\rSELECT 2;\r"
	require.NoError(t, os.WriteFile(sqlPath, []byte(sql), 0o600))

	t.Run("format_full_omits_snippet_for_line_2_in_CR_file", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		opts, code := lintcli.ParseArgs(lintcli.ProfileStandalone, "v1.25.0", []string{"--no-cache", "--format", "full", "--select", "CV04", sqlPath}, &stdout, &stderr)
		require.Equal(t, -1, code)

		exitCode := lintcli.Execute(t.Context(), opts, strings.NewReader(""), &stdout, &stderr)
		require.Equal(t, 1, exitCode)
		out := stdout.String()
		if !strings.Contains(out, "2 |") {
			t.Fatalf("--format=full reported line 2 finding but silently dropped its `2 | ...` source snippet on CR-delimited SQL:\n%s", out)
		}
	})

	t.Run("format_gitlab_fingerprint_unstable_when_unrelated_CR_line_changes", func(t *testing.T) {
		// Finding on line 1; changing unrelated line 2 in a CR-delimited file must NOT alter line 1's GitLab fingerprint!
		sqlA := "SELECT COUNT(1) FROM proj.ds.t;\rSELECT 1;\r"
		sqlB := "SELECT COUNT(1) FROM proj.ds.t;\rSELECT 999;\r"

		fpFor := func(content string) string {
			require.NoError(t, os.WriteFile(sqlPath, []byte(content), 0o600))
			var stdout, stderr bytes.Buffer
			opts, code := lintcli.ParseArgs(lintcli.ProfileStandalone, "v1.25.0", []string{"--no-cache", "--format", "gitlab", "--select", "CV04", sqlPath}, &stdout, &stderr)
			require.Equal(t, -1, code)
			exitCode := lintcli.Execute(t.Context(), opts, strings.NewReader(""), &stdout, &stderr)
			require.Equal(t, 1, exitCode)

			var issues []struct {
				Fingerprint string `json:"fingerprint"`
			}
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &issues))
			require.Len(t, issues, 1)
			return issues[0].Fingerprint
		}

		fpA := fpFor(sqlA)
		fpB := fpFor(sqlB)
		if fpA != fpB {
			t.Fatalf("--format=gitlab hashed the entire CR-delimited file into line 1's fingerprint (fpA=%s != fpB=%s when unrelated line 2 changed)",
				fpA, fpB)
		}
	})
}
