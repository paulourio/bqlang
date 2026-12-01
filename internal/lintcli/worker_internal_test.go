package lintcli

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

// copyLintCorpus copies the e2e lint corpus into a temp dir with its config
// under .bqlang/config.toml (migrating dot_bqfmt.toml when present), so each
// file's configuration is discovered from disk.
func copyLintCorpus(t *testing.T) string {
	t.Helper()

	src := filepath.Join("..", "..", "e2e", "testdata", "bqlint_corpus")
	dst := t.TempDir()

	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}

		if rel == "dot_bqfmt.toml" {
			data, readErr := os.ReadFile(p)
			if readErr != nil {
				return readErr
			}

			if _, loadErr := bqconfig.NewLoader(p); loadErr != nil {
				migrated, _, migErr := bqconfig.MigrateLegacy(p)
				if migErr != nil {
					return migErr
				}
				data = migrated
			}

			cfgPath := bqconfig.FolderConfigPath(dst)
			if mkErr := os.MkdirAll(filepath.Dir(cfgPath), 0o750); mkErr != nil {
				return mkErr
			}

			return os.WriteFile(cfgPath, data, 0o600)
		}

		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o750)
		}

		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}

		return os.WriteFile(target, b, 0o600)
	})
	require.NoError(t, err)

	return dst
}

type lintRun struct {
	stdout, stderr string
	code           int
	started        int64
}

func runLint(t *testing.T, dir string, args ...string) lintRun {
	t.Helper()

	var stdout, stderr bytes.Buffer

	workersStarted.Store(0)
	code := Run(context.Background(), ProfileStandalone, "dev", append(args, dir), strings.NewReader(""), &stdout, &stderr)

	return lintRun{stdout: stdout.String(), stderr: stderr.String(), code: code, started: workersStarted.Load()}
}

// TestLintWorkersMatchInProcess lints the corpus with one parser and with
// four and requires identical output, errors and exit codes in every format.
func TestLintWorkersMatchInProcess(t *testing.T) {
	dir := copyLintCorpus(t)

	cases := [][]string{
		{"--format", "text"},
		{"--format", "concise"},
		{"--format", "full"},
		{"--format", "json"},
		{"--format", "sarif"},
		{"--format", "github"},
		{"--format", "gitlab"},
		{"--format", "concise", "--select", "ALL", "--statistics"},
	}

	for _, extra := range cases {
		t.Run(strings.Join(extra, " "), func(t *testing.T) {
			base := append([]string{"--no-cache"}, extra...)
			want := runLint(t, dir, append([]string{"--workers", "1"}, base...)...)
			got := runLint(t, dir, append([]string{"--workers", "4"}, base...)...)

			require.Positive(t, got.started, "the parallel run started no worker")
			assert.Zero(t, want.started)
			assert.Equal(t, want.code, got.code)
			assert.Equal(t, want.stderr, got.stderr)
			assert.Equal(t, want.stdout, got.stdout)
			assert.NotEmpty(t, want.stdout, "the corpus should produce findings")
		})
	}
}

// TestLintWorkersHandleAutoResolveWithoutCatalog covers resolve = "auto"
// with nothing to resolve against: the parent opens no catalog store and
// sends the files to workers, which must lint them the same way.
func TestLintWorkersHandleAutoResolveWithoutCatalog(t *testing.T) {
	dir := copyLintCorpus(t)

	cfg := bqconfig.FolderConfigPath(dir)
	require.NoError(t, os.MkdirAll(filepath.Dir(cfg), 0o750))
	require.NoError(t, os.WriteFile(cfg, []byte("[lint]\nresolve = \"auto\"\n"), 0o600))

	want := runLint(t, dir, "--workers", "1", "--no-cache", "--format", "concise")
	got := runLint(t, dir, "--workers", "4", "--no-cache", "--format", "concise")

	require.Positive(t, got.started, "the parallel run started no worker")
	assert.Equal(t, want.code, got.code)
	assert.Equal(t, want.stderr, got.stderr)
	assert.Equal(t, want.stdout, got.stdout)
	assert.NotEmpty(t, want.stdout)
}

// TestLintWorkersFillTheCache checks that diagnostics from workers go into
// the lint cache unchanged: a warm run after a parallel cold run prints what
// an uncached single-process run prints.
func TestLintWorkersFillTheCache(t *testing.T) {
	dir := copyLintCorpus(t)
	cacheDir := t.TempDir()

	want := runLint(t, dir, "--workers", "1", "--no-cache", "--format", "json")
	cold := runLint(t, dir, "--workers", "4", "--cache-dir", cacheDir, "--format", "json")
	warm := runLint(t, dir, "--workers", "4", "--cache-dir", cacheDir, "--format", "json")

	require.Positive(t, cold.started)
	assert.Zero(t, warm.started, "a fully cached run needs no parser")
	assert.Equal(t, want.stdout, cold.stdout)
	assert.Equal(t, want.stdout, warm.stdout)
	assert.Equal(t, want.code, warm.code)
}

// readTree returns every regular file under dir by its slash-separated
// relative path.
func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()

	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}

		b, err := os.ReadFile(p)
		out[filepath.ToSlash(rel)] = string(b)

		return err
	})
	require.NoError(t, err)

	return out
}

// TestLintWorkersFixMatchesInProcess fixes two copies of the corpus, one
// with a single parser and one with four, and requires the same report and
// the same resulting files.
func TestLintWorkersFixMatchesInProcess(t *testing.T) {
	for _, extra := range [][]string{
		{"--fix", "--show-fixes"},
		{"--fix", "--unsafe-fixes"},
	} {
		t.Run(strings.Join(extra, " "), func(t *testing.T) {
			one, four := copyLintCorpus(t), copyLintCorpus(t)
			before := readTree(t, one)

			args := append([]string{"--no-cache", "--format", "concise"}, extra...)
			want := runLint(t, one, append([]string{"--workers", "1"}, args...)...)
			got := runLint(t, four, append([]string{"--workers", "4"}, args...)...)

			require.Positive(t, got.started, "the parallel run started no worker")
			assert.Equal(t, want.code, got.code)
			assert.Equal(t, strings.ReplaceAll(want.stderr, one, "<dir>"), strings.ReplaceAll(got.stderr, four, "<dir>"))
			assert.Equal(t, strings.ReplaceAll(want.stdout, one, "<dir>"), strings.ReplaceAll(got.stdout, four, "<dir>"))

			fixedOne, fixedFour := readTree(t, one), readTree(t, four)
			assert.Equal(t, fixedOne, fixedFour)
			assert.NotEqual(t, before, fixedOne, "the corpus should receive fixes")
		})
	}
}

// TestLintWorkersDiffMatchesInProcess checks --diff through workers: the
// same diffs and no file written.
func TestLintWorkersDiffMatchesInProcess(t *testing.T) {
	dir := copyLintCorpus(t)
	before := readTree(t, dir)

	want := runLint(t, dir, "--workers", "1", "--no-cache", "--diff")
	got := runLint(t, dir, "--workers", "4", "--no-cache", "--diff")

	require.Positive(t, got.started)
	assert.Equal(t, want.code, got.code)
	assert.Equal(t, want.stderr, got.stderr)
	assert.Equal(t, want.stdout, got.stdout)
	assert.Contains(t, want.stdout, "@@", "the corpus should produce diffs")
	assert.Equal(t, before, readTree(t, dir))
}
