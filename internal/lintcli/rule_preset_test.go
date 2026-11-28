package lintcli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRuleSetFlagsRejectUnknownNames(t *testing.T) {
	t.Parallel()

	for _, flag := range []string{"--select", "--extend-select", "--ignore", "--extend-ignore", "--fixable", "--unfixable"} {
		var stdout, stderr bytes.Buffer
		_, code := ParseArgs(ProfileStandalone, "dev", []string{flag, "AL01,@recommended", "q.sql"}, &stdout, &stderr)
		assert.Equal(t, 2, code, flag)
		assert.Contains(t, stderr.String(), flag+`[1]="@recommended": unknown rule set`, flag)

		opts, code := ParseArgs(ProfileStandalone, "dev", []string{flag, "AL01,@Safe-Fix", "q.sql"}, &stdout, &stderr)
		assert.Equal(t, -1, code, flag)
		assert.NotEmpty(t, opts.Paths, flag)
	}
}

// TestRunSelectsByRuleSet lints one file under rule set selections and
// checks which rules report.
func TestRunSelectsByRuleSet(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	queryPath := filepath.Join(dir, "q.sql")
	// CV04 (AST tier, safe fix) and AL03 (AST tier, no fix) both report here.
	require.NoError(t, os.WriteFile(queryPath, []byte("SELECT COUNT(1), a + 1 AS b FROM t\n"), 0o600))

	codes := func(args ...string) []string {
		t.Helper()

		var stdout, stderr bytes.Buffer
		args = append([]string{"--no-cache", "--format", "json"}, append(args, queryPath)...)
		Run(t.Context(), ProfileStandalone, "dev", args, strings.NewReader(""), &stdout, &stderr)

		var findings []Finding
		require.NoError(t, json.Unmarshal(stdout.Bytes(), &findings), stderr.String())

		out := make([]string, 0, len(findings))
		for _, f := range findings {
			out = append(out, f.Code)
		}

		return out
	}

	all := codes("--select", "CV04,AL03")
	require.ElementsMatch(t, []string{"CV04", "AL03"}, all, "control: both rules report")

	// @safe-fix also selects BQL003 (format drift), which reports on this
	// unformatted file.
	safe := codes("--select", "@safe-fix")
	assert.Contains(t, safe, "CV04")
	assert.NotContains(t, safe, "AL03")

	assert.Equal(t, []string{"AL03"}, codes("--select", "CV04,AL03", "--ignore", "@fixable"))
	assert.Empty(t, codes("--select", "@semantic"))
}
