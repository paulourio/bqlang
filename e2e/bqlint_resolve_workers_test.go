//go:build bqlint_e2e

package e2e_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeResolveCorpusWorkspace copies the corpus SQL folders, its config and
// its schemas (with schemas_strict layered on top when strict is set) into a
// new workspace.
func writeResolveCorpusWorkspace(t *testing.T, strict bool) string {
	t.Helper()

	ws := t.TempDir()
	tier4LayerCorpusSchemas(t, ws, strict)

	cfg, err := os.ReadFile(filepath.Join(corpusDir(t), "dot_bqfmt.toml"))
	require.NoError(t, err)
	writeFile(t, filepath.Join(ws, "dot_bqfmt.toml"), string(cfg))

	for _, sub := range []string{"anti_patterns", "compliant", "examples"} {
		for _, f := range loadCorpusFiles(t, sub) {
			writeFile(t, filepath.Join(ws, sub, f.Name), f.Content)
		}
	}

	return ws
}

// TestBqlintResolveWorkersMatchSerial runs bqlint --resolve over the whole
// corpus with one parser and with four, and requires the same bytes on
// stdout and stderr and the same exit code, for the base and the strict
// schemas, in several formats.
func TestBqlintResolveWorkersMatchSerial(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)

	for _, strict := range []bool{false, true} {
		ws := writeResolveCorpusWorkspace(t, strict)

		for _, extra := range [][]string{
			{"--format", "json"},
			{"--format", "sarif"},
			{"--format", "concise", "--select", "ALL", "--statistics"},
		} {
			name := strings.Join(extra, " ")
			if strict {
				name = "strict " + name
			}

			t.Run(name, func(t *testing.T) {
				t.Parallel()

				env := newIsolatedEnv(t)
				args := append([]string{
					"--resolve=true", "--schema-dir", "./schemas", "--project", "corp-prod",
					"--config", "dot_bqfmt.toml", "--no-cache",
				}, extra...)
				args = append(args, "anti_patterns", "compliant", "examples")

				want := runCLI(t, bin, ws, env.env, "", append([]string{"--workers", "1"}, args...)...)
				got := runCLI(t, bin, ws, env.env, "", append([]string{"--workers", "4"}, args...)...)

				assert.Equal(t, want.exitCode, got.exitCode)
				assert.Equal(t, want.stderr, got.stderr)
				assert.Equal(t, want.stdout, got.stdout)
				assert.Contains(t, want.stdout, "semantic", "the corpus should produce catalog findings")

				if strict {
					assert.Contains(t, want.stdout, "BQP002", "schemas_strict partitions order_fact")
				}
			})
		}
	}
}

// TestBqlintResolveWorkersFixMatchesSerial fixes two copies of the corpus
// with --resolve, one with a single parser and one with four, and requires
// the same report and the same files.
func TestBqlintResolveWorkersFixMatchesSerial(t *testing.T) {
	t.Parallel()

	bin := requireBqlint(t)
	env := newIsolatedEnv(t)
	one, four := writeResolveCorpusWorkspace(t, true), writeResolveCorpusWorkspace(t, true)

	args := []string{
		"--resolve=true", "--schema-dir", "./schemas", "--project", "corp-prod",
		"--config", "dot_bqfmt.toml", "--no-cache", "--format", "concise",
		"--fix", "--unsafe-fixes", "--show-fixes", "anti_patterns", "compliant", "examples",
	}

	want := runCLI(t, bin, one, env.env, "", append([]string{"--workers", "1"}, args...)...)
	got := runCLI(t, bin, four, env.env, "", append([]string{"--workers", "4"}, args...)...)

	assert.Equal(t, want.exitCode, got.exitCode)
	assert.Equal(t, want.stderr, got.stderr)
	assert.Equal(t, want.stdout, got.stdout)

	for _, sub := range []string{"anti_patterns", "compliant", "examples"} {
		for _, f := range loadCorpusFiles(t, sub) {
			a, err := os.ReadFile(filepath.Join(one, sub, f.Name))
			require.NoError(t, err)
			b, err := os.ReadFile(filepath.Join(four, sub, f.Name))
			require.NoError(t, err)
			assert.Equal(t, string(a), string(b), "%s/%s", sub, f.Name)
		}
	}
}
