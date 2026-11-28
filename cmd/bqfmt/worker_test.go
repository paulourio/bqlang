package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeFormatCorpus writes formatter fixture inputs, plus one file that does
// not parse, as separate .sql files and returns their directory.
func writeFormatCorpus(t *testing.T, limit int) string {
	t.Helper()

	dir := t.TempDir()

	files, err := filepath.Glob(filepath.Join("..", "..", "formatter", "testdata", "*.toml"))
	require.NoError(t, err)

	n := 0

	for _, p := range files {
		var td struct {
			Cases []struct {
				Input string `toml:"input"`
			} `toml:"cases"`
		}

		_, err := toml.DecodeFile(p, &td)
		require.NoError(t, err, p)

		for _, c := range td.Cases {
			if n == limit {
				break
			}

			name := filepath.Join(dir, fmt.Sprintf("case_%04d.sql", n))
			require.NoError(t, os.WriteFile(name, []byte(c.Input), 0o600))
			n++
		}
	}

	require.NoError(t, os.WriteFile(filepath.Join(dir, "broken.sql"), []byte("SELECT FROM WHERE (;\n"), 0o600))

	return dir
}

// TestWorkersMatchInProcess runs bqfmt with one parser and with four and
// requires byte-identical output, errors and exit codes.
func TestWorkersMatchInProcess(t *testing.T) {
	dir := writeFormatCorpus(t, 300)

	for _, mode := range [][]string{{"-l"}, {"-d"}, {}} {
		name := "stdout"
		if len(mode) > 0 {
			name = strings.TrimPrefix(mode[0], "-")
		}

		t.Run(name, func(t *testing.T) {
			runWith := func(workers string) (string, string, int, int64) {
				var stdout, stderr bytes.Buffer

				workersStarted.Store(0)
				args := append(append([]string{"-workers", workers}, mode...), dir)
				code := run(args, strings.NewReader(""), &stdout, &stderr)

				return stdout.String(), stderr.String(), code, workersStarted.Load()
			}

			wantOut, wantErr, wantCode, _ := runWith("1")
			gotOut, gotErr, gotCode, started := runWith("4")

			require.Positive(t, started, "the parallel run started no worker")
			assert.Equal(t, wantCode, gotCode)
			assert.Equal(t, wantErr, gotErr)
			assert.Equal(t, wantOut, gotOut)
			assert.Contains(t, wantErr, "broken.sql: cannot format input")
		})
	}
}

// TestWorkersWriteSameFiles checks that -w through workers leaves the same
// file contents as formatting in this process.
func TestWorkersWriteSameFiles(t *testing.T) {
	src := writeFormatCorpus(t, 120)

	copyDir := func() string {
		dst := t.TempDir()
		entries, err := os.ReadDir(src)
		require.NoError(t, err)

		for _, e := range entries {
			b, err := os.ReadFile(filepath.Join(src, e.Name()))
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dst, e.Name()), b, 0o600))
		}

		return dst
	}

	one, four := copyDir(), copyDir()

	var discard bytes.Buffer

	run([]string{"-workers", "1", "-w", one}, strings.NewReader(""), &discard, &discard)
	workersStarted.Store(0)
	run([]string{"-workers", "4", "-w", four}, strings.NewReader(""), &discard, &discard)
	require.Positive(t, workersStarted.Load())

	entries, err := os.ReadDir(one)
	require.NoError(t, err)

	for _, e := range entries {
		a, err := os.ReadFile(filepath.Join(one, e.Name()))
		require.NoError(t, err)
		b, err := os.ReadFile(filepath.Join(four, e.Name()))
		require.NoError(t, err)
		assert.Equal(t, string(a), string(b), e.Name())
	}
}

// TestSingleFileStartsNoWorker checks that formatting one file never pays
// for a worker process.
func TestSingleFileStartsNoWorker(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "one.sql")
	require.NoError(t, os.WriteFile(file, []byte("select a from t\n"), 0o600))

	var stdout, stderr bytes.Buffer

	workersStarted.Store(-1)
	code := run([]string{"-workers", "4", "-l", file}, strings.NewReader(""), &stdout, &stderr)
	require.Equal(t, 0, code, stderr.String())
	assert.Equal(t, int64(0), workersStarted.Load())
}
