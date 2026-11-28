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
// under its legacy name .bqfmt.toml, so each file's configuration is
// discovered from disk.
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
			rel = ".bqfmt.toml"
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
	require.NoError(t, os.Remove(filepath.Join(dir, ".bqfmt.toml")))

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
