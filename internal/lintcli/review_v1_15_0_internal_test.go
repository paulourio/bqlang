package lintcli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
)

func TestM10WorkerOptionsOmitPathsAndProgrammaticExecuteUsesWorkers(t *testing.T) {
	t.Run("encodeWorkerOptions omits positional Paths even for 5000 files", func(t *testing.T) {
		paths := make([]string, 5000)
		for i := range paths {
			paths[i] = fmt.Sprintf("/very/long/repository/path/to/models/mart_%04d/query_%04d.sql", i, i)
		}

		rm := bqconfig.ResolveModeTrue
		opts := Options{
			Profile:         ProfileBQPLS,
			Version:         "v1.15.0",
			ResolveOverride: &rm,
			Select:          []string{"CV05", "AL05"},
			SelectSet:       true,
			Project:         "proj-a",
			Dataset:         "ds_a",
			Paths:           paths,
		}

		encoded, err := encodeWorkerOptions(opts)
		require.NoError(t, err)
		assert.Less(t, len(encoded), 2048, "BQLANG_LINT_WORKER_ARGS must stay tiny and never include positional Paths")
		assert.NotContains(t, string(encoded), "query_0000.sql")

		decoded, err := decodeWorkerOptions(ProfileStandalone, "dev", encoded)
		require.NoError(t, err)
		assert.Equal(t, ProfileBQPLS, decoded.Profile)
		assert.Equal(t, "v1.15.0", decoded.Version)
		require.NotNil(t, decoded.ResolveOverride)
		assert.Equal(t, bqconfig.ResolveModeTrue, *decoded.ResolveOverride)
		assert.Equal(t, []string{"CV05", "AL05"}, decoded.Select)
		assert.Equal(t, "proj-a", decoded.Project)
		assert.Equal(t, "ds_a", decoded.Dataset)
		assert.Empty(t, decoded.Paths)
	})

	t.Run("programmatic Execute uses worker processes without Run", func(t *testing.T) {
		dir := t.TempDir()
		paths := make([]string, 0, 8)
		for i := range 8 {
			p := filepath.Join(dir, fmt.Sprintf("q%d.sql", i))
			require.NoError(t, os.WriteFile(p, []byte("SELECT a FROM t WHERE x = NULL;\n"), 0o600))
			paths = append(paths, p)
		}

		var stdout, stderr bytes.Buffer
		workersStarted.Store(0)
		code := Execute(t.Context(), Options{
			Profile: ProfileStandalone,
			Version: "dev",
			NoCache: true,
			Workers: 4,
			Paths:   paths,
		}, strings.NewReader(""), &stdout, &stderr)

		assert.Equal(t, 1, code)
		assert.Contains(t, stdout.String(), "CV05")
		assert.GreaterOrEqual(t, workersStarted.Load(), int64(1), "programmatic Execute must be able to spawn worker processes")
	})
}

func TestM10WorkerPrefetchedStoreIsolation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	fileA := filepath.Join(dir, "a.sql")
	fileB := filepath.Join(dir, "b.sql")

	sess, err := newSession(normalizeOptions(Options{
		Profile: ProfileStandalone,
		Project: "p",
		Dataset: "d",
		NoCache: true,
	}), &bytes.Buffer{})
	require.NoError(t, err)
	t.Cleanup(func() {
		sess.closeLintCaches()
		sess.closeStores()
	})

	loaded, err := sess.loader.ConfigFor(fileA, false)
	require.NoError(t, err)

	// Request 1 seeds table "events_20260101" (and "users") for file A.
	respA := sess.resolvePrefetchedLocally(t.Context(), checkRequest{
		Path:        fileA,
		Source:      "SELECT id FROM `events_*`;\n",
		Resolve:     true,
		ResolveMode: bqconfig.ResolveModeTrue,
		Prefetched:  true,
		PrefetchedTables: []*catalog.TableMeta{
			{
				Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "events_20260101"},
				Type: catalog.TableTypeTable,
				Schema: []catalog.ColumnMeta{
					{Name: "id", Type: "INT64"},
				},
			},
			{
				Ref:  catalog.TableRef{Project: "p", Dataset: "d", Table: "users"},
				Type: catalog.TableTypeTable,
				Schema: []catalog.ColumnMeta{
					{Name: "id", Type: "INT64"},
				},
			},
		},
	}, loaded, bqconfig.ResolveModeTrue)
	assert.Empty(t, respA.Err)

	// Request 2 has NO prefetched tables: it must NOT see file A's "users" in
	// SuggestTableName or "events_20260101" in MatchWildcardTable.
	respB := sess.resolvePrefetchedLocally(t.Context(), checkRequest{
		Path:        fileB,
		Source:      "SELECT nonexistent_col FROM `events_*`;\n",
		Resolve:     true,
		ResolveMode: bqconfig.ResolveModeTrue,
		Prefetched:  true,
	}, loaded, bqconfig.ResolveModeTrue)
	assert.Empty(t, respB.Err)
	for _, d := range respB.Diagnostics {
		assert.NotContains(t, d.Message, "nonexistent_col",
			"file B must not resolve against file A's leaked prefetched wildcard table")
		assert.NotContains(t, d.Message, "users",
			"file B must not see file A's leaked prefetched table in suggestions")
	}
}

func TestM10WalkTargetsSkipsFIFOInDirectory(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("FIFOs are Unix-only")
	}

	dir := t.TempDir()
	regPath := filepath.Join(dir, "good.sql")
	require.NoError(t, os.WriteFile(regPath, []byte("SELECT 1;\n"), 0o600))

	fifoPath := filepath.Join(dir, "pipe.sql")
	require.NoError(t, syscall.Mkfifo(fifoPath, 0o600))

	res := WalkTargets(t.Context(), []string{dir}, WalkConfig{CWD: dir})
	assert.Empty(t, res.Errors)
	require.Len(t, res.Files, 1)
	assert.Equal(t, regPath, res.Files[0].Path)
}
