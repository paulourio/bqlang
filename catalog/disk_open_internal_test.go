package catalog

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/paulourio/bqlang/bqconfig"
)

// TestDiskCacheFirstOpenWaitsForWALConversion reproduces two processes
// opening a fresh cache.db: while another connection holds the RESERVED lock
// on the file, still in rollback-journal mode, SQLite refuses the switch to
// WAL with SQLITE_BUSY without calling the busy handler. The write must wait
// for the lock instead of being dropped.
func TestDiskCacheFirstOpenWaitsForWALConversion(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	other, err := sql.Open(sqliteDriverName, "file://"+filepath.ToSlash(filepath.Join(dir, DiskCacheFilename)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = other.Close() })
	other.SetMaxOpenConns(1)

	_, err = other.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS other_process (x INTEGER)`)
	require.NoError(t, err)

	// Hold the RESERVED lock, as a process converting the file to WAL does.
	conn, err := other.Conn(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	_, err = conn.ExecContext(t.Context(), `BEGIN IMMEDIATE`)
	require.NoError(t, err)

	opts := bqconfig.DefaultLSPOptions()
	opts.CacheTTLSeconds = 3600
	cache := newDiskCache(dir, buildCacheTTLPolicy(opts), nil, nil)
	t.Cleanup(func() { _ = cache.Close() })

	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	ref := TableRef{Project: "proj", Dataset: "ds", Table: "first"}

	done := make(chan struct{})
	go func() {
		defer close(done)
		cache.putTable(&TableMeta{Ref: ref, Type: TableTypeTable, Schema: []ColumnMeta{{Name: "id", Type: "INT64"}}}, now)
	}()

	// Without the retry, putTable fails at once and returns before this
	// timeout; with it, putTable blocks until the lock is released. Neither
	// outcome depends on the delay, which only gives the write time to start.
	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
	}

	_, err = conn.ExecContext(t.Context(), `ROLLBACK`)
	require.NoError(t, err)
	<-done

	_, _, ok := cache.getTable(ref, now)
	require.True(t, ok, "the first write to a fresh cache.db was lost")
}
