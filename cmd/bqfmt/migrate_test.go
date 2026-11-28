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

func TestConfigMigrateCommand(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	legacy := filepath.Join(dir, bqconfig.LegacyFileName)
	require.NoError(t, os.WriteFile(legacy, []byte("keyword_style = \"LOWER_CASE\"\n[lsp]\ndefault_project = \"p\"\n"), 0o600))

	sqlPath := filepath.Join(dir, "q.sql")
	require.NoError(t, os.WriteFile(sqlPath, []byte("SELECT 1\n"), 0o600))

	var before, beforeErr bytes.Buffer
	require.Equal(t, 0, run([]string{sqlPath}, nil, &before, &beforeErr))
	assert.Equal(t, 1, strings.Count(beforeErr.String(), "is deprecated"), "warned once")

	var out, errOut bytes.Buffer
	require.Equal(t, 0, run([]string{"config", "migrate", dir}, nil, &out, &errOut), errOut.String())
	assert.Contains(t, out.String(), "default_project is an editor setting now")
	assert.FileExists(t, legacy+".bak")
	assert.NoFileExists(t, legacy)
	assert.FileExists(t, bqconfig.FolderConfigPath(dir))

	var after, afterErr bytes.Buffer
	require.Equal(t, 0, run([]string{sqlPath}, nil, &after, &afterErr))
	assert.Equal(t, before.String(), after.String(), "migration keeps the formatting")
	assert.Empty(t, afterErr.String())

	var again bytes.Buffer
	assert.Equal(t, 1, run([]string{"config", "migrate", dir}, nil, &again, &again), "an existing .bqlang/config.toml is never overwritten")
}

// withoutDeprecation drops the one-time .bqfmt.toml rename warning, which
// tests using legacy fixtures expect alongside otherwise empty stderr.
func withoutDeprecation(stderr string) string {
	var kept []string

	for line := range strings.Lines(stderr) {
		if !strings.Contains(line, bqconfig.LegacyFileName+" is deprecated") {
			kept = append(kept, line)
		}
	}

	return strings.Join(kept, "")
}
