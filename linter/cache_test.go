package linter_test

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/linter"
)

func TestLintCacheLazyCreationAndCleanPreservesCatalogDB(t *testing.T) {
	t.Parallel()

	cacheDir := filepath.Join(t.TempDir(), "cache")
	c, err := linter.OpenLintCache(cacheDir, 64)
	require.NoError(t, err)

	dbPath := filepath.Join(cacheDir, linter.LintCacheFilename)
	_, statErr := os.Stat(dbPath)
	require.ErrorIs(t, statErr, os.ErrNotExist, "OpenLintCache must be lazy and not create lint_cache.db")

	cfgHash := linter.ComputeConfigDigest(linter.CacheConfigInput{Version: "test"})
	miss := c.GetByStat(t.Context(), "/tmp/q.sql", cfgHash, 100, 10, false, nil, 0)
	assert.False(t, miss.Hit)

	_, statErr = os.Stat(dbPath)
	require.ErrorIs(t, statErr, os.ErrNotExist, "GetByStat miss must not create lint_cache.db")

	// Flushing with no puts/touches also leaves disk clean.
	require.NoError(t, c.Flush(t.Context()))
	_, statErr = os.Stat(dbPath)
	require.ErrorIs(t, statErr, os.ErrNotExist)

	// Create a sibling catalog cache.db and verify Put+Close creates lint_cache.db and CleanLintCache preserves cache.db.
	require.NoError(t, os.MkdirAll(cacheDir, 0o750))
	catalogDB := filepath.Join(cacheDir, "cache.db")
	require.NoError(t, os.WriteFile(catalogDB, []byte("catalog-data"), 0o600))

	content := []byte("SELECT COUNT(1) FROM t\n")
	require.NoError(t, c.Put(
		"/tmp/q.sql",
		cfgHash,
		100,
		int64(len(content)),
		sha256.Sum256(content),
		[]byte{},
		nil,
		[]linter.Diagnostic{{Code: "CV04", Severity: bqconfig.SeverityWarning, Message: "use COUNT(*)"}},
	))
	require.NoError(t, c.Close())

	_, statErr = os.Stat(dbPath)
	require.NoError(t, statErr)

	// Clean removes lint_cache.db* while keeping cache.db intact and is idempotent.
	require.NoError(t, linter.CleanLintCache(cacheDir))
	_, statErr = os.Stat(dbPath)
	require.ErrorIs(t, statErr, os.ErrNotExist)
	_, catErr := os.Stat(catalogDB)
	require.NoError(t, catErr)
	require.NoError(t, linter.CleanLintCache(cacheDir))
}

func TestLintCacheStatHitContentTouchAndSameSizeInvalidation(t *testing.T) {
	t.Parallel()

	cacheDir := filepath.Join(t.TempDir(), "cache")
	c, err := linter.OpenLintCache(cacheDir, 64)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	cfgHash := linter.ComputeConfigDigest(linter.CacheConfigInput{Version: "1.0"})
	src1 := []byte("SELECT COUNT(1) FROM users\n")
	diags := []linter.Diagnostic{{Code: "CV04", Severity: bqconfig.SeverityWarning, Message: "COUNT(*)"}}

	require.NoError(t, c.Put("/ws/q.sql", cfgHash, 1000, int64(len(src1)), sha256.Sum256(src1), []byte{}, nil, diags))
	require.NoError(t, c.Flush(t.Context()))

	// Stat fast-path hit.
	hit := c.GetByStat(t.Context(), "/ws/q.sql", cfgHash, 1000, int64(len(src1)), false, nil, 0)
	require.True(t, hit.Hit)
	require.Len(t, hit.Diagnostics, 1)
	assert.Equal(t, "CV04", hit.Diagnostics[0].Code)

	// Changed mtime misses stat fast-path, hits content SHA-256, and queues mtime touch.
	statMiss := c.GetByStat(t.Context(), "/ws/q.sql", cfgHash, 2000, int64(len(src1)), false, nil, 0)
	assert.False(t, statMiss.Hit)

	contentHit := c.GetByContent(t.Context(), "/ws/q.sql", cfgHash, 2000, int64(len(src1)), src1, false, nil, 0)
	require.True(t, contentHit.Hit)
	assert.True(t, contentHit.NeedsTouch)
	require.NoError(t, c.Flush(t.Context()))

	// After Flush, new mtime hits GetByStat directly.
	afterTouch := c.GetByStat(t.Context(), "/ws/q.sql", cfgHash, 2000, int64(len(src1)), false, nil, 0)
	require.True(t, afterTouch.Hit)

	// Same-size content edit misses GetByContent.
	src2 := []byte("SELECT COUNT(*) FROM users\n")
	require.Len(t, src2, len(src1))
	sameSizeMiss := c.GetByContent(t.Context(), "/ws/q.sql", cfgHash, 2000, int64(len(src2)), src2, false, nil, 0)
	assert.False(t, sameSizeMiss.Hit)
}

func TestLintCacheConfigDigestSensitivity(t *testing.T) {
	t.Parallel()

	base := linter.CacheConfigInput{
		Version:        "1.0",
		Resolve:        true,
		DefaultProject: "p1",
		DefaultDataset: "d1",
		PrintOptions:   formatter.DefaultPrintOptions(),
		FormatAfterFix: bqconfig.FormatAfterFixAuto,
		MaxFixIters:    32,
		RuleOptions: map[string]bqconfig.RuleOptions{
			"bqp004": {"exempt_tables": []string{"t1"}},
		},
	}
	baseSum := linter.ComputeConfigDigest(base)

	changedPrint := base
	po := formatter.DefaultPrintOptions()
	po.KeywordStyle = formatter.LowerCase
	changedPrint.PrintOptions = po
	assert.NotEqual(t, baseSum, linter.ComputeConfigDigest(changedPrint))

	changedRuleOpts := base
	changedRuleOpts.RuleOptions = map[string]bqconfig.RuleOptions{
		"bqp004": {"exempt_tables": []string{"t2"}},
	}
	assert.NotEqual(t, baseSum, linter.ComputeConfigDigest(changedRuleOpts))

	changedSev := base
	changedSev.Severities[0] = bqconfig.SeverityError
	assert.NotEqual(t, baseSum, linter.ComputeConfigDigest(changedSev))

	// When Resolve == false, DefaultProject/DefaultDataset do not alter config digest.
	noResA := base
	noResA.Resolve = false
	noResA.DefaultProject = "proj-a"
	noResB := base
	noResB.Resolve = false
	noResB.DefaultProject = "proj-b"
	assert.Equal(t, linter.ComputeConfigDigest(noResA), linter.ComputeConfigDigest(noResB))
}

func TestLintCachePerFileSchemaDigestInvalidation(t *testing.T) {
	t.Parallel()

	// !resolve must return non-nil empty slice.
	assert.Equal(t, []byte{}, linter.ComputeSchemaDigest(t.Context(), nil, false, nil, 0))

	store := setupLinterTestStore(t)
	cacheDir := filepath.Join(t.TempDir(), "cache")
	c, err := linter.OpenLintCache(cacheDir, 64)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	cfgHash := linter.ComputeConfigDigest(linter.CacheConfigInput{Version: "1.0", Resolve: true})
	ordersRef := []catalog.TableRef{{Project: "proj", Dataset: "ds", Table: "req_orders"}}
	usersRef := []catalog.TableRef{{Project: "proj", Dataset: "ds", Table: "telemetry"}}

	ordersSQL := []byte("SELECT order_id FROM req_orders\n")
	usersSQL := []byte("SELECT kind FROM telemetry\n")

	shOrdersCold := linter.ComputeSchemaDigest(t.Context(), store, true, ordersRef, 0)
	shUsersCold := linter.ComputeSchemaDigest(t.Context(), store, true, usersRef, 0)

	require.NoError(t, c.Put("/ws/affected.sql", cfgHash, 100, int64(len(ordersSQL)), sha256.Sum256(ordersSQL), shOrdersCold, ordersRef, nil))
	require.NoError(t, c.Put("/ws/untouched.sql", cfgHash, 100, int64(len(usersSQL)), sha256.Sum256(usersSQL), shUsersCold, usersRef, nil))
	require.NoError(t, c.Flush(t.Context()))

	// Warm hit before schema evolution.
	assert.True(t, c.GetByStat(t.Context(), "/ws/affected.sql", cfgHash, 100, int64(len(ordersSQL)), true, store, 0).Hit)
	assert.True(t, c.GetByStat(t.Context(), "/ws/untouched.sql", cfgHash, 100, int64(len(usersSQL)), true, store, 0).Hit)

	// Evolve req_orders metadata only: invalidates affected.sql while untouched.sql stays warm.
	updatedOrders := &catalog.TableMeta{
		Ref:                    catalog.TableRef{Project: "proj", Dataset: "ds", Table: "req_orders"},
		Type:                   catalog.TableTypeTable,
		RequirePartitionFilter: false,
		Schema: []catalog.ColumnMeta{
			{Name: "order_id", Type: "INT64", Mode: catalog.ModeRequired},
		},
	}
	updatedOrders.Normalize(updatedOrders.Ref)
	store.PutTable(updatedOrders)

	assert.False(t, c.GetByStat(t.Context(), "/ws/affected.sql", cfgHash, 100, int64(len(ordersSQL)), true, store, 0).Hit)
	assert.True(t, c.GetByStat(t.Context(), "/ws/untouched.sql", cfgHash, 100, int64(len(usersSQL)), true, store, 0).Hit)
}

func TestLintCacheCorruptTruncatedAndSchemaMismatchRecovery(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, dbPath string)
	}{
		{
			name: "garbage_bytes",
			setup: func(t *testing.T, dbPath string) {
				t.Helper()
				require.NoError(t, os.WriteFile(dbPath, []byte("NOT_SQLITE_GARBAGE"), 0o600))
			},
		},
		{
			name: "truncated_header",
			setup: func(t *testing.T, dbPath string) {
				t.Helper()
				require.NoError(t, os.WriteFile(dbPath, []byte("SQLite format 3\x00"), 0o600))
			},
		},
		{
			name: "wrong_table_schema",
			setup: func(t *testing.T, dbPath string) {
				t.Helper()
				db, err := sql.Open("sqlite", dbPath)
				require.NoError(t, err)
				_, execErr := db.ExecContext(t.Context(), `CREATE TABLE lint_file_cache (old_col TEXT PRIMARY KEY)`)
				require.NoError(t, execErr)
				require.NoError(t, db.Close())
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cacheDir := filepath.Join(t.TempDir(), "cache")
			require.NoError(t, os.MkdirAll(cacheDir, 0o750))
			dbPath := filepath.Join(cacheDir, linter.LintCacheFilename)
			tc.setup(t, dbPath)

			c, err := linter.OpenLintCache(cacheDir, 64)
			require.NoError(t, err)
			t.Cleanup(func() { _ = c.Close() })

			cfgHash := linter.ComputeConfigDigest(linter.CacheConfigInput{Version: "1.0"})
			assert.False(t, c.GetByStat(t.Context(), "/ws/q.sql", cfgHash, 10, 10, false, nil, 0).Hit)

			src := []byte("SELECT COUNT(1) FROM t\n")
			require.NoError(t, c.Put("/ws/q.sql", cfgHash, 10, int64(len(src)), sha256.Sum256(src), []byte{}, nil, nil))
			require.NoError(t, c.Flush(t.Context()))

			assert.True(t, c.GetByStat(t.Context(), "/ws/q.sql", cfgHash, 10, int64(len(src)), false, nil, 0).Hit)
		})
	}
}

func TestLintCacheMaxMBLRUEviction(t *testing.T) {
	t.Parallel()

	cacheDir := filepath.Join(t.TempDir(), "cache")
	c, err := linter.OpenLintCache(cacheDir, 1) // 1 MiB cap
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	cfgHash := linter.ComputeConfigDigest(linter.CacheConfigInput{Version: "1.0"})

	// Generate incompressible deterministic ASCII payloads so gzipped entries exceed the 1 MiB cap.
	var state uint64 = 0x9e3779b97f4a7c15
	buf := make([]byte, 8192)
	for i := range 220 {
		for j := range buf {
			state ^= state << 13
			state ^= state >> 7
			state ^= state << 17
			buf[j] = '!' + byte(state%90)
		}

		entryDiags := []linter.Diagnostic{{
			Code:     "CV04",
			Severity: bqconfig.SeverityWarning,
			Message:  string(buf),
		}}

		path := fmt.Sprintf("/ws/f_%03d.sql", i)
		require.NoError(t, c.Put(path, cfgHash, int64(i+1), 100, sha256.Sum256([]byte(path)), []byte{}, nil, entryDiags))
		time.Sleep(100 * time.Microsecond)
	}

	require.NoError(t, c.Flush(t.Context()))

	db, err := sql.Open("sqlite", filepath.Join(cacheDir, linter.LintCacheFilename))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM lint_file_cache`).Scan(&count))
	assert.Less(t, count, 220, "LRU eviction should drop oldest rows when exceeding maxMB")
}

// incompressibleDiags returns one diagnostic whose message gzip cannot
// shrink, so each cache entry occupies about size bytes.
func incompressibleDiags(seed uint64, size int) []linter.Diagnostic {
	state := seed*0x9e3779b97f4a7c15 + 1
	buf := make([]byte, size)
	for j := range buf {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		buf[j] = '!' + byte(state%90)
	}

	return []linter.Diagnostic{{Code: "CV04", Severity: bqconfig.SeverityWarning, Message: string(buf)}}
}

func lintCacheRows(t *testing.T, dbPath string) int {
	t.Helper()

	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM lint_file_cache`).Scan(&count))

	return count
}

func lintCacheFileBytes(t *testing.T, dbPath string) int64 {
	t.Helper()

	var total int64
	for _, p := range []string{dbPath, dbPath + "-wal"} {
		if info, err := os.Stat(p); err == nil {
			total += info.Size()
		}
	}

	return total
}

func TestLintCacheMaxMBEvictsToLowWaterAndShrinksFile(t *testing.T) {
	t.Parallel()

	const capMB = 1
	cacheDir := filepath.Join(t.TempDir(), "cache")
	dbPath := filepath.Join(cacheDir, linter.LintCacheFilename)
	c, err := linter.OpenLintCache(cacheDir, capMB)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	cfgHash := linter.ComputeConfigDigest(linter.CacheConfigInput{Version: "1.0"})
	put := func(i int) {
		path := fmt.Sprintf("/ws/f_%03d.sql", i)
		require.NoError(t, c.Put(path, cfgHash, int64(i+1), 100, sha256.Sum256([]byte(path)), []byte{}, nil, incompressibleDiags(uint64(i), 8192)))
	}

	// Below the cap nothing is evicted.
	for i := range 40 {
		put(i)
	}
	require.NoError(t, c.Flush(t.Context()))
	require.Equal(t, 40, lintCacheRows(t, dbPath))

	// Far above the cap, eviction keeps the most recent entries that fit
	// under the low-water mark and returns the freed pages to the
	// filesystem.
	for i := 40; i < 400; i++ {
		put(i)
	}
	require.NoError(t, c.Flush(t.Context()))
	kept := lintCacheRows(t, dbPath)
	t.Logf("rows kept=%d file bytes=%d", kept, lintCacheFileBytes(t, dbPath))
	assert.Greater(t, kept, 40, "eviction must stop at the low-water mark, not empty the cache")
	assert.Less(t, kept, 400)
	assert.LessOrEqual(t, lintCacheFileBytes(t, dbPath), int64(capMB<<20), "evicted pages must leave the file")

	// The headroom below the cap absorbs the next flush without evicting.
	put(400)
	require.NoError(t, c.Flush(t.Context()))
	assert.Equal(t, kept+1, lintCacheRows(t, dbPath))
}

func TestLintCacheEnablesIncrementalAutoVacuum(t *testing.T) {
	t.Parallel()

	autoVacuum := func(t *testing.T, dbPath string) int {
		t.Helper()

		db, err := sql.Open("sqlite", dbPath)
		require.NoError(t, err)
		defer func() { _ = db.Close() }()

		var mode int
		require.NoError(t, db.QueryRowContext(t.Context(), `PRAGMA auto_vacuum`).Scan(&mode))

		return mode
	}
	putOne := func(t *testing.T, cacheDir string) {
		t.Helper()

		c, err := linter.OpenLintCache(cacheDir, 1)
		require.NoError(t, err)
		cfgHash := linter.ComputeConfigDigest(linter.CacheConfigInput{Version: "1.0"})
		require.NoError(t, c.Put("/ws/q.sql", cfgHash, 1, 1, sha256.Sum256([]byte("q")), []byte{}, nil, nil))
		require.NoError(t, c.Close())
	}

	t.Run("new database", func(t *testing.T) {
		t.Parallel()

		cacheDir := t.TempDir()
		putOne(t, cacheDir)
		assert.Equal(t, 2, autoVacuum(t, filepath.Join(cacheDir, linter.LintCacheFilename)), "auto_vacuum must be INCREMENTAL")
	})

	t.Run("database created without it", func(t *testing.T) {
		t.Parallel()

		cacheDir := t.TempDir()
		dbPath := filepath.Join(cacheDir, linter.LintCacheFilename)
		db, err := sql.Open("sqlite", dbPath)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `PRAGMA journal_mode = WAL; CREATE TABLE t (x INTEGER)`)
		require.NoError(t, err)
		require.NoError(t, db.Close())
		require.Equal(t, 0, autoVacuum(t, dbPath))

		putOne(t, cacheDir)
		assert.Equal(t, 2, autoVacuum(t, dbPath), "opening the cache must migrate it to INCREMENTAL")
	})
}

func TestStmtArenaCacheShardsAndConcurrentReuse(t *testing.T) {
	t.Parallel()

	stmtCache := linter.NewStmtArenaCache(64)
	l, err := linter.New(linter.WithStmtCache(stmtCache))
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })

	// Populate cache via ParseInput for valid and invalid SQL.
	validSQL := "SELECT COUNT(1) AS c FROM users;\n"
	invalidSQL := "SELECT ((( FROM;\n"

	p1, err := l.ParseInput(t.Context(), validSQL, linter.CheckOptions{Filename: "a.sql"})
	require.NoError(t, err)
	require.Len(t, p1.Prepared.Statements, 1)
	require.NotNil(t, p1.Prepared.Statements[0].FlatAST)

	pErr, err := l.ParseInput(t.Context(), invalidSQL, linter.CheckOptions{Filename: "err.sql"})
	require.NoError(t, err)
	require.Len(t, pErr.Prepared.Statements, 1)
	require.Error(t, pErr.Prepared.Statements[0].ParseErr)

	// Re-parsing identical SQL hits StmtArenaCache and returns exact same *FlatAST pointer.
	p2, err := l.ParseInput(t.Context(), validSQL, linter.CheckOptions{Filename: "b.sql"})
	require.NoError(t, err)
	require.Len(t, p2.Prepared.Statements, 1)
	assert.Same(t, p1.Prepared.Statements[0].FlatAST, p2.Prepared.Statements[0].FlatAST)

	// Concurrent -race checks across many goroutines sharing StmtArenaCache.
	var wg sync.WaitGroup
	for g := range 12 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			diags, checkErr := l.Check(t.Context(), validSQL, linter.CheckOptions{
				Filename:  fmt.Sprintf("concurrent_%d.sql", idx),
				StmtCache: stmtCache,
			})
			assert.NoError(t, checkErr)
			assert.NotEmpty(t, diags)

			errDiags, errCheck := l.Check(t.Context(), invalidSQL, linter.CheckOptions{
				Filename:  fmt.Sprintf("err_%d.sql", idx),
				StmtCache: stmtCache,
			})
			assert.NoError(t, errCheck)
			assert.NotEmpty(t, errDiags)
		}(g)
	}
	wg.Wait()
}
