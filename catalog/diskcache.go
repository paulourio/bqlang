package catalog

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"modernc.org/sqlite" // Pure-Go (CGo-free) SQLite driver for multi-process WAL disk cache.
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/paulourio/bqlang/bqconfig"
)

// DiskCacheFilename is the SQLite database file stored inside CacheDir.
const DiskCacheFilename = "cache.db"

const (
	sqliteDriverName          = "sqlite"
	diskCacheOpTimeout        = 5 * time.Second
	maxCachePayloadBytes      = 32 << 20 // 32 MiB safety cap against corrupt gzip payloads.
	maxDiskCacheTables        = 50_000
	maxDiskCacheLists         = 10_000
	maxDiskLatestPartitions   = 4_096
	maxDiskCacheBytes         = 256 << 20 // 256 MiB SQLite used-pages cap.
	diskCacheEvictLowWaterPct = 80
	diskCacheEvictBatchSize   = 64
	defaultDisabledPruneFloor = 24 * time.Hour
	pruneTimeInterval         = 15 * time.Minute
	pruneWriteInterval        = 64
	initBusyBackoffFirst      = 2 * time.Millisecond
	initBusyBackoffCap        = 50 * time.Millisecond
	gzipMagicByte0            = 0x1f
	gzipMagicByte1            = 0x8b
)

const diskCacheSchemaSQL = `
CREATE TABLE IF NOT EXISTS table_cache (
	project_lower TEXT NOT NULL,
	dataset_lower TEXT NOT NULL,
	table_lower   TEXT NOT NULL,
	project       TEXT NOT NULL,
	dataset       TEXT NOT NULL,
	table_name    TEXT NOT NULL,
	table_type    TEXT NOT NULL DEFAULT '',
	friendly_name TEXT NOT NULL DEFAULT '',
	payload       BLOB NOT NULL,
	fetched_at    INTEGER NOT NULL,
	PRIMARY KEY (project_lower, dataset_lower, table_lower)
);
CREATE INDEX IF NOT EXISTS idx_table_cache_proj_ds
	ON table_cache (project_lower, dataset_lower);
CREATE INDEX IF NOT EXISTS idx_table_cache_fetched
	ON table_cache (fetched_at);
CREATE INDEX IF NOT EXISTS idx_table_cache_table
	ON table_cache (table_lower);

CREATE TABLE IF NOT EXISTS dataset_list_cache (
	project_lower TEXT PRIMARY KEY,
	project       TEXT NOT NULL,
	payload       BLOB NOT NULL,
	fetched_at    INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS table_list_cache (
	project_lower TEXT NOT NULL,
	dataset_lower TEXT NOT NULL,
	project       TEXT NOT NULL,
	dataset       TEXT NOT NULL,
	payload       BLOB NOT NULL,
	fetched_at    INTEGER NOT NULL,
	PRIMARY KEY (project_lower, dataset_lower)
);

CREATE TABLE IF NOT EXISTS table_list_entry_cache (
	project_lower TEXT NOT NULL,
	dataset_lower TEXT NOT NULL,
	table_lower   TEXT NOT NULL,
	project       TEXT NOT NULL,
	dataset       TEXT NOT NULL,
	table_name    TEXT NOT NULL,
	table_type    TEXT NOT NULL DEFAULT '',
	friendly_name TEXT NOT NULL DEFAULT '',
	fetched_at    INTEGER NOT NULL,
	PRIMARY KEY (project_lower, dataset_lower, table_lower)
);
CREATE INDEX IF NOT EXISTS idx_table_list_entry_table
	ON table_list_entry_cache (table_lower);
CREATE INDEX IF NOT EXISTS idx_table_list_entry_fetched
	ON table_list_entry_cache (fetched_at);

CREATE TABLE IF NOT EXISTS latest_partition_cache (
	project_lower TEXT NOT NULL,
	dataset_lower TEXT NOT NULL,
	table_lower   TEXT NOT NULL,
	payload       BLOB NOT NULL,
	fetched_at    INTEGER NOT NULL,
	PRIMARY KEY (project_lower, dataset_lower, table_lower)
);
CREATE INDEX IF NOT EXISTS idx_latest_partition_cache_fetched
	ON latest_partition_cache (fetched_at);
`

var errDiskCacheClosed = errors.New("disk cache closed")

type cacheTTLPolicy struct {
	baseTTL     time.Duration
	projectTTLs map[string]time.Duration
}

func buildCacheTTLPolicy(opts *bqconfig.LSPOptions) cacheTTLPolicy {
	if opts == nil {
		return cacheTTLPolicy{baseTTL: defaultDisabledPruneFloor}
	}

	base := max(time.Duration(0), time.Duration(opts.CacheTTLSeconds)*time.Second)
	var proj map[string]time.Duration

	for rawProj, sec := range opts.ProjectCacheTTLSeconds {
		key := strings.ToLower(strings.TrimSpace(rawProj))
		if key == "" || sec <= 0 {
			continue
		}

		dur := max(base, time.Duration(sec)*time.Second)
		if proj == nil {
			proj = make(map[string]time.Duration, len(opts.ProjectCacheTTLSeconds))
		}

		if cur, exists := proj[key]; !exists || dur > cur {
			proj[key] = dur
		}
	}

	return cacheTTLPolicy{
		baseTTL:     base,
		projectTTLs: proj,
	}
}

func (p cacheTTLPolicy) ttlForProject(project string) time.Duration {
	if proj := strings.ToLower(strings.TrimSpace(project)); proj != "" && len(p.projectTTLs) > 0 {
		if ttl, ok := p.projectTTLs[proj]; ok {
			return ttl
		}
	}

	return p.baseTTL
}

func (p cacheTTLPolicy) basePruneTTL() time.Duration {
	if p.baseTTL > 0 {
		return p.baseTTL
	}

	return defaultDisabledPruneFloor
}

func isTempDataset(dataset string) bool {
	return strings.HasPrefix(strings.TrimSpace(dataset), "_")
}

func filterPersistentDatasets(datasets []string) []string {
	if len(datasets) == 0 {
		return nil
	}

	out := make([]string, 0, len(datasets))
	for _, ds := range datasets {
		trimmed := strings.TrimSpace(ds)
		if trimmed == "" || isTempDataset(trimmed) {
			continue
		}

		out = append(out, trimmed)
	}

	return out
}

// diskCache provides multi-process-safe persistent caching backed by a single
// pure-Go SQLite database in WAL mode. Keeping one long-lived file handle per
// Store avoids per-file create/rename/readdir churn under corporate EDR/AV/DLP
// hooks while safely supporting concurrent IDE instances.
type diskCache struct {
	dir    string
	policy cacheTTLPolicy
	logger *slog.Logger

	maxTables          int
	maxLists           int
	maxIndexedTables   int
	maxBytes           int64
	pruneWriteInterval uint64

	mu                sync.RWMutex
	db                *sql.DB
	closed            bool
	writes            atomic.Uint64
	tableQueries      atomic.Uint64
	lastPruneUnixNano atomic.Int64
	// now is the owning store's clock, so the prune interval of a new
	// cache.db is measured on the same clock as every later prune.
	now func() time.Time
}

func newDiskCache(dir string, policy cacheTTLPolicy, logger *slog.Logger, now func() time.Time) *diskCache {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	if now == nil {
		now = time.Now
	}

	return &diskCache{
		dir:                filepath.Clean(dir),
		policy:             policy,
		logger:             logger,
		maxTables:          maxDiskCacheTables,
		maxLists:           maxDiskCacheLists,
		maxIndexedTables:   maxIndexedTablesPerDataset,
		maxBytes:           maxDiskCacheBytes,
		pruneWriteInterval: pruneWriteInterval,
		now:                now,
	}
}

func (c *diskCache) path() string {
	return filepath.Join(c.dir, DiskCacheFilename)
}

func (c *diskCache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.closed {
		return nil
	}

	c.closed = true
	if c.db == nil {
		return nil
	}

	err := c.db.Close()
	c.db = nil

	return err
}

// acquireDB returns the open *sql.DB while holding c.mu.RLock so Close() waits
// for in-flight operations to finish. When create is false and the database
// file does not exist yet, it returns os.ErrNotExist without creating files.
// Callers must invoke release when done.
func (c *diskCache) acquireDB(create bool) (db *sql.DB, release func(), err error) {
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()

		return nil, nil, errDiskCacheClosed
	}

	if c.db != nil {
		return c.db, c.mu.RUnlock, nil
	}
	c.mu.RUnlock()

	if !create {
		if _, statErr := os.Stat(c.path()); statErr != nil {
			return nil, nil, statErr
		}
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()

		return nil, nil, errDiskCacheClosed
	}

	if c.db == nil {
		opened, openErr := c.openDBLocked()
		if openErr != nil {
			c.mu.Unlock()

			return nil, nil, openErr
		}

		c.db = opened
	}
	c.mu.Unlock()

	c.mu.RLock()
	if c.closed || c.db == nil {
		c.mu.RUnlock()

		return nil, nil, errDiskCacheClosed
	}

	return c.db, c.mu.RUnlock, nil
}

func (c *diskCache) openDBLocked() (*sql.DB, error) {
	if err := os.MkdirAll(c.dir, dirPerm); err != nil {
		return nil, fmt.Errorf("create cache dir: %w", err)
	}

	dbPath := c.path()
	db, err := c.openAndInitSQLite(dbPath)
	if err == nil {
		return db, nil
	}

	if !isCorruptSQLiteErr(err) {
		return nil, err
	}

	c.logger.Warn("recreating corrupt disk cache database", slog.String("path", dbPath), slog.Any("error", err))
	removeSQLiteFiles(dbPath)

	return c.openAndInitSQLite(dbPath)
}

func (c *diskCache) openAndInitSQLite(dbPath string) (*sql.DB, error) {
	createdEmpty := false
	if info, statErr := os.Stat(dbPath); statErr == nil && info.Size() == 0 {
		createdEmpty = true
	}

	// Pre-create with 0600 atomically using O_EXCL so we never open/close an
	// already-existing SQLite file (preserving POSIX fcntl locks on Linux).
	if f, err := os.OpenFile(filepath.Clean(dbPath), os.O_CREATE|os.O_EXCL|os.O_WRONLY, cacheFilePerm); err == nil {
		createdEmpty = true
		_ = f.Close()
	}

	db, err := sql.Open(sqliteDriverName, sqliteCacheDSN(dbPath))
	if err != nil {
		return nil, fmt.Errorf("open sqlite cache: %w", err)
	}

	// One persistent connection per process avoids intra-process lock contention
	// and avoids churning file handles under endpoint security agents.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	if err := initSQLiteSchema(ctx, db); err != nil {
		_ = db.Close()

		return nil, fmt.Errorf("init sqlite cache schema: %w", err)
	}

	backfillCtx, backfillCancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer backfillCancel()

	if err := c.ensureTableListEntryBackfill(backfillCtx, db); err != nil {
		if isCorruptSQLiteErr(err) {
			_ = db.Close()

			return nil, fmt.Errorf("backfill table list entry cache: %w", err)
		}

		c.logger.Warn("table list entry cache backfill incomplete; continuing with open database",
			slog.String("path", dbPath), slog.Any("error", err))
	}

	if createdEmpty {
		c.lastPruneUnixNano.CompareAndSwap(0, c.now().UnixNano())
	}

	return db, nil
}

// initSQLiteSchema opens the first connection, which switches a new database
// to WAL, and creates the tables. SQLite enters WAL mode by upgrading a read
// transaction to an exclusive lock, and to avoid deadlock it returns
// SQLITE_BUSY at once, without calling the busy handler, when another process
// holds a lock during that upgrade. Only concurrent first opens of a fresh
// cache.db race this way; the failed attempt holds no lock, and once the file
// is in WAL mode the pragma is a no-op, so the open is retried until ctx ends.
func initSQLiteSchema(ctx context.Context, db *sql.DB) error {
	delay := initBusyBackoffFirst

	for {
		_, err := db.ExecContext(ctx, diskCacheSchemaSQL)
		if err == nil || !isSQLiteBusy(err) {
			return err
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()

			return err
		case <-timer.C:
		}

		delay = min(2*delay, initBusyBackoffCap)
	}
}

func isSQLiteBusy(err error) bool {
	var sqliteErr *sqlite.Error

	return errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_BUSY
}

func (c *diskCache) resetIfCorrupt(badDB *sql.DB, err error) {
	if !isCorruptSQLiteErr(err) {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.db != badDB {
		return
	}

	c.logger.Warn("resetting corrupt disk cache database", slog.String("path", c.path()), slog.Any("error", err))
	_ = c.db.Close()
	c.db = nil
	removeSQLiteFiles(c.path())
}

func (c *diskCache) getTable(ref TableRef, now time.Time) (*TableMeta, time.Time, bool) {
	ttl := c.policy.ttlForProject(ref.Project)
	if ttl <= 0 || !ref.IsComplete() || isTempDataset(ref.Dataset) {
		return nil, time.Time{}, false
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil, time.Time{}, false
	}

	c.tableQueries.Add(1)

	ctx := diskReadContext()

	var (
		payload   []byte
		fetchedAt int64
	)

	queryErr := db.QueryRowContext(
		ctx,
		`SELECT payload, fetched_at
		   FROM table_cache
		  WHERE project_lower = ? AND dataset_lower = ? AND table_lower = ?`,
		strings.ToLower(ref.Project),
		strings.ToLower(ref.Dataset),
		strings.ToLower(ref.Table),
	).Scan(&payload, &fetchedAt)

	if queryErr != nil {
		release()
		if !errors.Is(queryErr, sql.ErrNoRows) {
			c.resetIfCorrupt(db, queryErr)
		}

		return nil, time.Time{}, false
	}

	if isCacheExpired(now, fetchedAt, ttl) {
		release()

		return nil, time.Time{}, false
	}

	meta, ok := c.decodeCachedTablePayload(ctx, db, ref, payload)
	release()
	if !ok {
		return nil, time.Time{}, false
	}

	return meta, time.Unix(0, fetchedAt), true
}

func (c *diskCache) decodeCachedTablePayload(
	ctx context.Context,
	db *sql.DB,
	ref TableRef,
	payload []byte,
) (*TableMeta, bool) {
	raw, decErr := decompressPayload(payload)
	if decErr != nil {
		delCtx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
		c.deleteTableRow(delCtx, db, ref)
		cancel()
		c.logger.DebugContext(ctx, "ignoring corrupt disk cache entry", slog.String("table", ref.FullName()), slog.Any("error", decErr))

		return nil, false
	}

	meta, metaErr := DecodeTableJSON(raw, ref)
	if metaErr != nil {
		delCtx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
		c.deleteTableRow(delCtx, db, ref)
		cancel()
		c.logger.DebugContext(ctx, "ignoring corrupt disk cache entry", slog.String("table", ref.FullName()), slog.Any("error", metaErr))

		return nil, false
	}

	return meta, true
}

func (c *diskCache) putTable(meta *TableMeta, now time.Time) {
	if meta == nil || !meta.Ref.IsComplete() || isTempDataset(meta.Ref.Dataset) {
		return
	}

	if c.policy.ttlForProject(meta.Ref.Project) <= 0 {
		return
	}

	raw, err := meta.MarshalJSON()
	if err != nil {
		return
	}

	payload, err := compressPayload(raw)
	if err != nil {
		return
	}

	db, release, err := c.acquireDB(true)
	if err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	_, execErr := db.ExecContext(
		ctx,
		`INSERT INTO table_cache (
			project_lower, dataset_lower, table_lower,
			project, dataset, table_name, table_type, friendly_name,
			payload, fetched_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_lower, dataset_lower, table_lower) DO UPDATE SET
			project       = excluded.project,
			dataset       = excluded.dataset,
			table_name    = excluded.table_name,
			table_type    = excluded.table_type,
			friendly_name = excluded.friendly_name,
			payload       = excluded.payload,
			fetched_at    = excluded.fetched_at`,
		strings.ToLower(meta.Ref.Project),
		strings.ToLower(meta.Ref.Dataset),
		strings.ToLower(meta.Ref.Table),
		meta.Ref.Project,
		meta.Ref.Dataset,
		meta.Ref.Table,
		string(meta.Type),
		meta.FriendlyName,
		payload,
		now.UnixNano(),
	)

	if execErr == nil {
		c.maybePruneOnWrite(ctx, db, now)
		release()

		return
	}

	release()
	c.resetIfCorrupt(db, execErr)
}

func (c *diskCache) listProjects(now time.Time) []string {
	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	out, queryErr := queryDiskProjects(ctx, db, now, c.policy)
	release()
	if queryErr != nil {
		c.resetIfCorrupt(db, queryErr)

		return nil
	}

	return out
}

func queryDiskProjects(ctx context.Context, db *sql.DB, now time.Time, policy cacheTTLPolicy) ([]string, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT project, MAX(fetched_at)
		   FROM (
		       SELECT project_lower, project, fetched_at
		         FROM table_cache
		        WHERE dataset_lower NOT LIKE '\_%' ESCAPE '\'
		       UNION ALL
		       SELECT project_lower, project, fetched_at
		         FROM dataset_list_cache
		   )
		  GROUP BY project_lower`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var (
			project   string
			fetchedAt int64
		)
		if scanErr := rows.Scan(&project, &fetchedAt); scanErr != nil || project == "" {
			continue
		}

		ttl := policy.ttlForProject(project)
		if !isCacheExpired(now, fetchedAt, ttl) {
			out = append(out, project)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

func (c *diskCache) listDatasets(project string, now time.Time) []string {
	ttl := c.policy.ttlForProject(project)
	if project == "" || ttl <= 0 {
		return nil
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	cutoff := now.Add(-ttl).UnixNano()
	out, queryErr := queryDiskDatasets(ctx, db, project, cutoff)
	release()
	if queryErr != nil {
		c.resetIfCorrupt(db, queryErr)

		return nil
	}

	return out
}

func queryDiskDatasets(ctx context.Context, db *sql.DB, project string, cutoff int64) ([]string, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT DISTINCT dataset
		   FROM table_cache
		  WHERE project_lower = ?
		    AND fetched_at >= ?
		    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'`,
		strings.ToLower(project),
		cutoff,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var ds string
		if scanErr := rows.Scan(&ds); scanErr == nil && ds != "" && !isTempDataset(ds) {
			out = append(out, ds)
		}
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

func (c *diskCache) listTableSummaries(project, dataset string, now time.Time) []TableSummary {
	ttl := c.policy.ttlForProject(project)
	if project == "" || dataset == "" || isTempDataset(dataset) || ttl <= 0 {
		return nil
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil
	}

	ctx := diskReadContext()
	cutoff := now.Add(-ttl).UnixNano()
	out, queryErr := queryDiskTableSummaries(ctx, db, project, dataset, cutoff)
	release()
	if queryErr != nil {
		c.resetIfCorrupt(db, queryErr)

		return nil
	}

	return out
}

func queryDiskTableSummaries(ctx context.Context, db *sql.DB, project, dataset string, cutoff int64) ([]TableSummary, error) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT project, dataset, table_name, table_type, friendly_name
		   FROM table_cache
		  WHERE project_lower = ?
		    AND dataset_lower = ?
		    AND fetched_at >= ?`,
		strings.ToLower(project),
		strings.ToLower(dataset),
		cutoff,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []TableSummary
	for rows.Next() {
		var proj, ds, tbl, typ, friendly string
		if scanErr := rows.Scan(&proj, &ds, &tbl, &typ, &friendly); scanErr != nil || tbl == "" {
			continue
		}

		tableType := TableType(typ)
		if tableType == "" {
			tableType = TableTypeTable
		}

		out = append(out, TableSummary{
			Ref:          TableRef{Project: proj, Dataset: ds, Table: tbl},
			Type:         tableType,
			FriendlyName: friendly,
		})
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return out, nil
}

func (c *diskCache) matchWildcardTable(project, dataset, tablePrefix string, now time.Time) (*TableMeta, time.Time, bool) {
	summaries := c.listTableSummaries(project, dataset, now)
	if len(summaries) == 0 {
		return nil, time.Time{}, false
	}

	slices.SortFunc(summaries, func(a, b TableSummary) int {
		return strings.Compare(a.Ref.FullName(), b.Ref.FullName())
	})

	for _, ts := range summaries {
		if strings.HasPrefix(ts.Ref.Table, tablePrefix) {
			if meta, fetchedAt, ok := c.getTable(ts.Ref, now); ok {
				return meta, fetchedAt, true
			}
		}
	}

	lowerPrefix := strings.ToLower(tablePrefix)
	for _, ts := range summaries {
		if strings.HasPrefix(strings.ToLower(ts.Ref.Table), lowerPrefix) {
			if meta, fetchedAt, ok := c.getTable(ts.Ref, now); ok {
				return meta, fetchedAt, true
			}
		}
	}

	return nil, time.Time{}, false
}

func (c *diskCache) getDatasetList(project string, now time.Time) ([]string, time.Time, bool) {
	ttl := c.policy.ttlForProject(project)
	if ttl <= 0 || project == "" {
		return nil, time.Time{}, false
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil, time.Time{}, false
	}

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	var (
		payload   []byte
		fetchedAt int64
	)

	queryErr := db.QueryRowContext(
		ctx,
		`SELECT payload, fetched_at FROM dataset_list_cache WHERE project_lower = ?`,
		strings.ToLower(project),
	).Scan(&payload, &fetchedAt)

	if queryErr != nil {
		release()
		if !errors.Is(queryErr, sql.ErrNoRows) {
			c.resetIfCorrupt(db, queryErr)
		}

		return nil, time.Time{}, false
	}

	release()

	if isCacheExpired(now, fetchedAt, ttl) {
		return nil, time.Time{}, false
	}

	datasets, ok := decodeCachedDatasets(payload)
	if !ok || len(datasets) == 0 {
		return nil, time.Time{}, false
	}

	return datasets, time.Unix(0, fetchedAt), true
}

func decodeCachedDatasets(payload []byte) ([]string, bool) {
	raw, decErr := decompressPayload(payload)
	if decErr != nil {
		return nil, false
	}

	var datasets []string
	if err := json.Unmarshal(raw, &datasets); err != nil {
		return nil, false
	}

	return filterPersistentDatasets(datasets), true
}

func (c *diskCache) putDatasetList(project string, datasets []string, now time.Time) {
	if project == "" || c.policy.ttlForProject(project) <= 0 {
		return
	}

	clean := filterPersistentDatasets(datasets)
	if len(clean) == 0 {
		c.deleteDatasetList(project)

		return
	}

	raw, err := json.Marshal(clean)
	if err != nil {
		return
	}

	payload, err := compressPayload(raw)
	if err != nil {
		return
	}

	db, release, err := c.acquireDB(true)
	if err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	_, execErr := db.ExecContext(
		ctx,
		`INSERT INTO dataset_list_cache (project_lower, project, payload, fetched_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(project_lower) DO UPDATE SET
		     project    = excluded.project,
		     payload    = excluded.payload,
		     fetched_at = excluded.fetched_at`,
		strings.ToLower(project),
		project,
		payload,
		now.UnixNano(),
	)

	if execErr == nil {
		c.maybePruneOnWrite(ctx, db, now)
		release()

		return
	}

	release()
	c.resetIfCorrupt(db, execErr)
}

func (c *diskCache) getTableList(project, dataset string, now time.Time) ([]TableSummary, time.Time, bool) {
	ttl := c.policy.ttlForProject(project)
	if ttl <= 0 || project == "" || dataset == "" || isTempDataset(dataset) {
		return nil, time.Time{}, false
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil, time.Time{}, false
	}

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	var (
		payload   []byte
		fetchedAt int64
	)

	queryErr := db.QueryRowContext(
		ctx,
		`SELECT payload, fetched_at
		   FROM table_list_cache
		  WHERE project_lower = ? AND dataset_lower = ?`,
		strings.ToLower(project),
		strings.ToLower(dataset),
	).Scan(&payload, &fetchedAt)

	if queryErr != nil {
		release()
		if !errors.Is(queryErr, sql.ErrNoRows) {
			c.resetIfCorrupt(db, queryErr)
		}

		return nil, time.Time{}, false
	}

	release()

	if isCacheExpired(now, fetchedAt, ttl) {
		return nil, time.Time{}, false
	}

	tables, ok := decodeCachedTableSummaries(payload)
	if !ok || len(tables) == 0 {
		return nil, time.Time{}, false
	}

	return tables, time.Unix(0, fetchedAt), true
}

func decodeCachedTableSummaries(payload []byte) ([]TableSummary, bool) {
	raw, decErr := decompressPayload(payload)
	if decErr != nil {
		return nil, false
	}

	var tables []TableSummary
	if err := json.Unmarshal(raw, &tables); err != nil {
		return nil, false
	}

	return tables, true
}

func (c *diskCache) putTableList(project, dataset string, tables []TableSummary, now time.Time) {
	if project == "" || dataset == "" || isTempDataset(dataset) || len(tables) == 0 {
		return
	}

	if c.policy.ttlForProject(project) <= 0 {
		return
	}

	raw, err := json.Marshal(tables)
	if err != nil {
		return
	}

	payload, err := compressPayload(raw)
	if err != nil {
		return
	}

	db, release, err := c.acquireDB(true)
	if err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	execErr := c.writeTableListTx(ctx, db, project, dataset, tables, payload, now.UnixNano())
	if execErr == nil {
		c.maybePruneOnWrite(ctx, db, now)
		release()

		return
	}

	release()
	c.resetIfCorrupt(db, execErr)
}

// deleteTable removes the cached row of ref, if the database exists.
func (c *diskCache) deleteTable(ref TableRef) {
	db, release, err := c.acquireDB(false)
	if err != nil {
		return
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	c.deleteTableRow(ctx, db, ref)
}

func (c *diskCache) deleteDatasetList(project string) {
	if project == "" {
		return
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	_, _ = db.ExecContext(ctx, `DELETE FROM dataset_list_cache WHERE project_lower = ?`, strings.ToLower(project))
}

func (c *diskCache) deleteTableList(project, dataset string) {
	if project == "" || dataset == "" {
		return
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	projLower := strings.ToLower(project)
	dsLower := strings.ToLower(dataset)

	tx, txErr := db.BeginTx(ctx, nil)
	if txErr != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM table_list_cache WHERE project_lower = ? AND dataset_lower = ?`,
		projLower,
		dsLower,
	); err != nil {
		return
	}

	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM table_list_entry_cache WHERE project_lower = ? AND dataset_lower = ?`,
		projLower,
		dsLower,
	); err != nil {
		return
	}

	_ = tx.Commit()
}

func (c *diskCache) getLatestPartition(ref TableRef, now time.Time, ttl time.Duration) (*LatestPartitionResult, time.Time, bool) {
	if ttl <= 0 || !ref.IsComplete() || isTempDataset(ref.Dataset) {
		return nil, time.Time{}, false
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil, time.Time{}, false
	}

	ctx := diskReadContext()

	var (
		payload   []byte
		fetchedAt int64
	)

	queryErr := db.QueryRowContext(
		ctx,
		`SELECT payload, fetched_at
		   FROM latest_partition_cache
		  WHERE project_lower = ? AND dataset_lower = ? AND table_lower = ?`,
		strings.ToLower(ref.Project),
		strings.ToLower(ref.Dataset),
		strings.ToLower(ref.Table),
	).Scan(&payload, &fetchedAt)

	if queryErr != nil {
		release()
		if !errors.Is(queryErr, sql.ErrNoRows) {
			c.resetIfCorrupt(db, queryErr)
		}

		return nil, time.Time{}, false
	}

	if isCacheExpired(now, fetchedAt, ttl) {
		release()

		return nil, time.Time{}, false
	}

	raw, decErr := decompressPayload(payload)
	if decErr != nil {
		delCtx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
		c.deleteLatestPartitionRow(delCtx, db, ref)
		cancel()
		release()

		return nil, time.Time{}, false
	}

	var res LatestPartitionResult
	if err := json.Unmarshal(raw, &res); err != nil {
		delCtx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
		c.deleteLatestPartitionRow(delCtx, db, ref)
		cancel()
		release()

		return nil, time.Time{}, false
	}

	release()

	return &res, time.Unix(0, fetchedAt), true
}

func (c *diskCache) putLatestPartition(ref TableRef, res *LatestPartitionResult, now time.Time) {
	if res == nil || !ref.IsComplete() || isTempDataset(ref.Dataset) {
		return
	}

	raw, err := json.Marshal(res)
	if err != nil {
		return
	}

	payload, err := compressPayload(raw)
	if err != nil {
		return
	}

	db, release, err := c.acquireDB(true)
	if err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	_, execErr := db.ExecContext(
		ctx,
		`INSERT INTO latest_partition_cache (
			project_lower, dataset_lower, table_lower, payload, fetched_at
		) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(project_lower, dataset_lower, table_lower) DO UPDATE SET
			payload    = excluded.payload,
			fetched_at = excluded.fetched_at`,
		strings.ToLower(ref.Project),
		strings.ToLower(ref.Dataset),
		strings.ToLower(ref.Table),
		payload,
		now.UnixNano(),
	)

	if execErr == nil {
		c.maybePruneOnWrite(ctx, db, now)
	}

	release()

	if execErr != nil {
		c.resetIfCorrupt(db, execErr)
	}
}

func (c *diskCache) deleteLatestPartition(ref TableRef) {
	if !ref.IsComplete() {
		return
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	c.deleteLatestPartitionRow(ctx, db, ref)
}

func (c *diskCache) deleteLatestPartitionRow(ctx context.Context, db *sql.DB, ref TableRef) {
	_, _ = db.ExecContext(
		ctx,
		`DELETE FROM latest_partition_cache WHERE project_lower = ? AND dataset_lower = ? AND table_lower = ?`,
		strings.ToLower(ref.Project),
		strings.ToLower(ref.Dataset),
		strings.ToLower(ref.Table),
	)
}

func (c *diskCache) deleteTableRow(ctx context.Context, db *sql.DB, ref TableRef) {
	projLower := strings.ToLower(ref.Project)
	dsLower := strings.ToLower(ref.Dataset)
	tblLower := strings.ToLower(ref.Table)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM table_cache WHERE project_lower = ? AND dataset_lower = ? AND table_lower = ?`,
		projLower,
		dsLower,
		tblLower,
	); err != nil {
		return
	}

	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM table_list_entry_cache WHERE project_lower = ? AND dataset_lower = ? AND table_lower = ?`,
		projLower,
		dsLower,
		tblLower,
	); err != nil {
		return
	}

	_ = tx.Commit()
}

func (c *diskCache) shouldPruneByTime(now time.Time) bool {
	nowNano := now.UnixNano()
	prev := c.lastPruneUnixNano.Load()
	if prev != 0 && nowNano-prev < int64(pruneTimeInterval) {
		return false
	}

	return c.lastPruneUnixNano.CompareAndSwap(prev, nowNano)
}

func (c *diskCache) maybePruneOnWrite(ctx context.Context, db *sql.DB, now time.Time) {
	interval := c.pruneWriteInterval
	if interval == 0 {
		interval = pruneWriteInterval
	}

	byWrites := c.writes.Add(1)%interval == 0
	byTime := c.shouldPruneByTime(now)
	if !byWrites && !byTime {
		return
	}

	if byWrites && !byTime {
		c.lastPruneUnixNano.Store(now.UnixNano())
	}

	c.pruneExpired(ctx, db, now)
}

func (c *diskCache) pruneNow(now time.Time) {
	db, release, err := c.acquireDB(false)
	if err != nil {
		return
	}
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	defer cancel()

	c.lastPruneUnixNano.Store(now.UnixNano())
	c.pruneExpired(ctx, db, now)
}

// pruneExpired removes temporary (_-prefixed) dataset entries and rows older
// than each project's effective TTL (or the base TTL) so cache.db stays bounded
// across sessions without evicting projects configured with extended TTLs.
func (c *diskCache) pruneExpired(ctx context.Context, db *sql.DB, now time.Time) {
	baseRetention := c.policy.basePruneTTL()
	baseCutoff := now.Add(-baseRetention).UnixNano()

	if len(c.policy.projectTTLs) == 0 {
		_, _ = db.ExecContext(
			ctx,
			`DELETE FROM table_cache WHERE dataset_lower LIKE '\_%' ESCAPE '\' OR fetched_at < ?`,
			baseCutoff,
		)
		_, _ = db.ExecContext(ctx, `DELETE FROM dataset_list_cache WHERE fetched_at < ?`, baseCutoff)
		_, _ = db.ExecContext(
			ctx,
			`DELETE FROM table_list_cache WHERE dataset_lower LIKE '\_%' ESCAPE '\' OR fetched_at < ?`,
			baseCutoff,
		)
		_, _ = db.ExecContext(
			ctx,
			`DELETE FROM table_list_entry_cache WHERE dataset_lower LIKE '\_%' ESCAPE '\' OR fetched_at < ?`,
			baseCutoff,
		)
		_, _ = db.ExecContext(
			ctx,
			`DELETE FROM latest_partition_cache WHERE dataset_lower LIKE '\_%' ESCAPE '\' OR fetched_at < ?`,
			now.Add(-defaultLatestPartitionTTL).UnixNano(),
		)

		c.enforceCaps(ctx, db)

		return
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(
		ctx,
		`CREATE TEMP TABLE IF NOT EXISTS _prune_projects (
			project_lower TEXT PRIMARY KEY,
			cutoff_ns     INTEGER NOT NULL
		)`,
	); err != nil {
		return
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM _prune_projects`); err != nil {
		return
	}

	projects := make([]string, 0, len(c.policy.projectTTLs))
	for proj := range c.policy.projectTTLs {
		projects = append(projects, proj)
	}
	slices.Sort(projects)

	for _, proj := range projects {
		retention := max(baseRetention, c.policy.projectTTLs[proj])
		projCutoff := now.Add(-retention).UnixNano()
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO _prune_projects (project_lower, cutoff_ns) VALUES (?, ?)`,
			proj,
			projCutoff,
		); err != nil {
			return
		}
	}

	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM table_cache
		  WHERE dataset_lower LIKE '\_%' ESCAPE '\'
		     OR fetched_at < COALESCE(
		          (SELECT cutoff_ns FROM _prune_projects p WHERE p.project_lower = table_cache.project_lower),
		          ?
		        )`,
		baseCutoff,
	); err != nil {
		return
	}

	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM dataset_list_cache
		  WHERE fetched_at < COALESCE(
		          (SELECT cutoff_ns FROM _prune_projects p WHERE p.project_lower = dataset_list_cache.project_lower),
		          ?
		        )`,
		baseCutoff,
	); err != nil {
		return
	}

	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM table_list_cache
		  WHERE dataset_lower LIKE '\_%' ESCAPE '\'
		     OR fetched_at < COALESCE(
		          (SELECT cutoff_ns FROM _prune_projects p WHERE p.project_lower = table_list_cache.project_lower),
		          ?
		        )`,
		baseCutoff,
	); err != nil {
		return
	}

	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM table_list_entry_cache
		  WHERE dataset_lower LIKE '\_%' ESCAPE '\'
		     OR fetched_at < COALESCE(
		          (SELECT cutoff_ns FROM _prune_projects p WHERE p.project_lower = table_list_entry_cache.project_lower),
		          ?
		        )`,
		baseCutoff,
	); err != nil {
		return
	}

	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM latest_partition_cache WHERE dataset_lower LIKE '\_%' ESCAPE '\' OR fetched_at < ?`,
		now.Add(-defaultLatestPartitionTTL).UnixNano(),
	); err != nil {
		return
	}

	if err := tx.Commit(); err != nil {
		return
	}

	c.enforceCaps(ctx, db)
}

// enforceCaps bounds row counts and used SQLite bytes by evicting the oldest
// rows first and returning freed pages via incremental_vacuum.
func (c *diskCache) enforceCaps(ctx context.Context, db *sql.DB) {
	evicted := c.enforceRowCap(ctx, db, "table_cache", c.maxTables)
	if c.enforceRowCap(ctx, db, "table_list_cache", c.maxLists) {
		evicted = true
	}

	if c.enforceRowCap(ctx, db, "dataset_list_cache", c.maxLists) {
		evicted = true
	}

	if c.enforceRowCap(ctx, db, "latest_partition_cache", maxDiskLatestPartitions) {
		evicted = true
	}

	if c.enforceByteCap(ctx, db) {
		evicted = true
	}

	if evicted {
		_, _ = db.ExecContext(ctx, "PRAGMA incremental_vacuum")
	}
}

func (c *diskCache) enforceRowCap(ctx context.Context, db *sql.DB, table string, limit int) bool {
	if limit <= 0 {
		return false
	}

	var countQuery, deleteQuery string
	switch table {
	case "table_cache":
		countQuery = `SELECT COUNT(*) FROM table_cache`
		deleteQuery = `DELETE FROM table_cache WHERE rowid IN (SELECT rowid FROM table_cache ORDER BY fetched_at ASC LIMIT ?)`
	case "table_list_cache":
		countQuery = `SELECT COUNT(*) FROM table_list_cache`
		deleteQuery = `DELETE FROM table_list_cache WHERE rowid IN (SELECT rowid FROM table_list_cache ORDER BY fetched_at ASC LIMIT ?)`
	case "dataset_list_cache":
		countQuery = `SELECT COUNT(*) FROM dataset_list_cache`
		deleteQuery = `DELETE FROM dataset_list_cache WHERE rowid IN (SELECT rowid FROM dataset_list_cache ORDER BY fetched_at ASC LIMIT ?)`
	case "latest_partition_cache":
		countQuery = `SELECT COUNT(*) FROM latest_partition_cache`
		deleteQuery = `DELETE FROM latest_partition_cache WHERE rowid IN (SELECT rowid FROM latest_partition_cache ORDER BY fetched_at ASC LIMIT ?)`
	default:
		return false
	}

	var count int
	if err := db.QueryRowContext(ctx, countQuery).Scan(&count); err != nil || count <= limit {
		return false
	}

	res, err := db.ExecContext(ctx, deleteQuery, count-limit)
	if err != nil {
		return false
	}

	affected, _ := res.RowsAffected()
	if affected > 0 && table == "table_list_cache" {
		_, _ = db.ExecContext(
			ctx,
			`DELETE FROM table_list_entry_cache
			  WHERE NOT EXISTS (
			      SELECT 1 FROM table_list_cache t
			       WHERE t.project_lower = table_list_entry_cache.project_lower
			         AND t.dataset_lower = table_list_entry_cache.dataset_lower
			  )`,
		)
	}

	return affected > 0
}

func (c *diskCache) enforceByteCap(ctx context.Context, db *sql.DB) bool {
	if c.maxBytes <= 0 {
		return false
	}

	used, err := queryDiskCacheUsedBytes(ctx, db)
	if err != nil || used <= c.maxBytes {
		return false
	}

	lowWater := c.maxBytes * diskCacheEvictLowWaterPct / 100
	evicted := false

	for used > lowWater {
		table, rowIDs := selectOldestDiskRowIDs(ctx, db)
		if len(rowIDs) == 0 {
			break
		}

		if !deleteDiskRowsBatch(ctx, db, table, rowIDs) {
			break
		}

		evicted = true

		used, err = queryDiskCacheUsedBytes(ctx, db)
		if err != nil {
			break
		}
	}

	return evicted
}

type diskCacheEvictTarget struct {
	table     string
	minQuery  string
	rowsQuery string
}

var diskCacheEvictTargets = []diskCacheEvictTarget{
	{
		table:     "table_cache",
		minQuery:  `SELECT MIN(fetched_at) FROM table_cache`,
		rowsQuery: `SELECT rowid FROM table_cache ORDER BY fetched_at ASC LIMIT ?`,
	},
	{
		table:     "table_list_cache",
		minQuery:  `SELECT MIN(fetched_at) FROM table_list_cache`,
		rowsQuery: `SELECT rowid FROM table_list_cache ORDER BY fetched_at ASC LIMIT ?`,
	},
	{
		table:     "dataset_list_cache",
		minQuery:  `SELECT MIN(fetched_at) FROM dataset_list_cache`,
		rowsQuery: `SELECT rowid FROM dataset_list_cache ORDER BY fetched_at ASC LIMIT ?`,
	},
	{
		table:     "latest_partition_cache",
		minQuery:  `SELECT MIN(fetched_at) FROM latest_partition_cache`,
		rowsQuery: `SELECT rowid FROM latest_partition_cache ORDER BY fetched_at ASC LIMIT ?`,
	},
}

func selectOldestDiskRowIDs(ctx context.Context, db *sql.DB) (string, []int64) {
	const limit = diskCacheEvictBatchSize

	var (
		bestIdx       = -1
		bestFetchedAt int64
	)

	for i, item := range diskCacheEvictTargets {
		var minFetched sql.NullInt64
		if err := db.QueryRowContext(ctx, item.minQuery).Scan(&minFetched); err != nil || !minFetched.Valid {
			continue
		}

		if bestIdx < 0 || minFetched.Int64 < bestFetchedAt {
			bestIdx = i
			bestFetchedAt = minFetched.Int64
		}
	}

	if bestIdx < 0 {
		return "", nil
	}

	// Probe limit+1 rows so we know whether the table holds more than one full
	// batch. When it holds <= limit rows, evict a quarter-batch (at least 1) so
	// small caches drop oldest rows without wiping the newest entry in one shot.
	ids := queryOldestDiskRowIDs(ctx, db, diskCacheEvictTargets[bestIdx].rowsQuery, limit+1)
	if len(ids) == 0 {
		return "", nil
	}

	if len(ids) > limit {
		ids = ids[:limit]
	} else {
		ids = ids[:max(1, len(ids)/4)]
	}

	return diskCacheEvictTargets[bestIdx].table, ids
}

func queryOldestDiskRowIDs(ctx context.Context, db *sql.DB, query string, limit int) []int64 {
	rows, err := db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()

	var ids []int64
	for rows.Next() {
		var id int64
		if scanErr := rows.Scan(&id); scanErr == nil {
			ids = append(ids, id)
		}
	}

	if rows.Err() != nil {
		return nil
	}

	return ids
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}

	var b strings.Builder
	b.Grow(n*2 - 1)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
	}

	return b.String()
}

func deleteDiskRowsBatch(ctx context.Context, db *sql.DB, table string, rowIDs []int64) bool {
	if len(rowIDs) == 0 {
		return false
	}

	placeholders := sqlPlaceholders(len(rowIDs))
	args := make([]any, len(rowIDs))
	for i, id := range rowIDs {
		args[i] = id
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer func() { _ = tx.Rollback() }()

	var deleteQuery string
	switch table {
	case "table_cache":
		deleteQuery = `DELETE FROM table_cache WHERE rowid IN (` + placeholders + `)`
	case "table_list_cache":
		//nolint:gosec // placeholders contains only "?" tokens from sqlPlaceholders.
		entryQuery := `DELETE FROM table_list_entry_cache
		 WHERE EXISTS (
		     SELECT 1 FROM table_list_cache t
		      WHERE t.rowid IN (` + placeholders + `)
		        AND t.project_lower = table_list_entry_cache.project_lower
		        AND t.dataset_lower = table_list_entry_cache.dataset_lower
		 )`
		if _, entryErr := tx.ExecContext(ctx, entryQuery, args...); entryErr != nil {
			return false
		}

		deleteQuery = `DELETE FROM table_list_cache WHERE rowid IN (` + placeholders + `)`
	case "dataset_list_cache":
		deleteQuery = `DELETE FROM dataset_list_cache WHERE rowid IN (` + placeholders + `)`
	case "latest_partition_cache":
		deleteQuery = `DELETE FROM latest_partition_cache WHERE rowid IN (` + placeholders + `)`
	default:
		return false
	}

	res, execErr := tx.ExecContext(ctx, deleteQuery, args...)
	if execErr != nil {
		return false
	}

	n, _ := res.RowsAffected()
	if commitErr := tx.Commit(); commitErr != nil {
		return false
	}

	return n > 0
}

func queryDiskCacheUsedBytes(ctx context.Context, db *sql.DB) (int64, error) {
	var pageCount, freePages, pageSize int64
	if err := db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount); err != nil {
		return 0, fmt.Errorf("query page_count: %w", err)
	}

	if err := db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freePages); err != nil {
		return 0, fmt.Errorf("query freelist_count: %w", err)
	}

	if err := db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return 0, fmt.Errorf("query page_size: %w", err)
	}

	return (pageCount - freePages) * pageSize, nil
}

func sqliteCacheDSN(dbPath string) string {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		absPath = filepath.Clean(dbPath)
	}

	slashPath := filepath.ToSlash(absPath)
	if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}

	escaped := (&url.URL{Path: slashPath}).EscapedPath()

	return "file://" + escaped +
		"?_busy_timeout=5000" +
		"&_journal_mode=WAL" +
		"&_synchronous=NORMAL" +
		"&_foreign_keys=OFF" +
		"&_defensive=1" +
		"&_pragma=auto_vacuum(INCREMENTAL)" +
		"&_pragma=temp_store(MEMORY)"
}

func isCacheExpired(now time.Time, fetchedAt int64, ttl time.Duration) bool {
	if ttl <= 0 {
		return true
	}

	age := now.Sub(time.Unix(0, fetchedAt))

	return age > ttl
}

var gzipWriterPool = sync.Pool{
	New: func() any {
		gw, err := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		if err != nil {
			return nil
		}

		return gw
	},
}

func compressPayload(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw, _ := gzipWriterPool.Get().(*gzip.Writer)
	if gw == nil {
		var err error
		gw, err = gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if err != nil {
			return nil, fmt.Errorf("create gzip writer: %w", err)
		}
	} else {
		gw.Reset(&buf)
	}

	_, writeErr := gw.Write(raw)
	closeErr := gw.Close()
	gw.Reset(io.Discard)
	gzipWriterPool.Put(gw)

	if writeErr != nil {
		return nil, fmt.Errorf("write gzip payload: %w", writeErr)
	}

	if closeErr != nil {
		return nil, fmt.Errorf("close gzip payload: %w", closeErr)
	}

	return buf.Bytes(), nil
}

func decompressPayload(blob []byte) ([]byte, error) {
	if len(blob) >= 2 && blob[0] == gzipMagicByte0 && blob[1] == gzipMagicByte1 {
		gr, err := gzip.NewReader(bytes.NewReader(blob))
		if err != nil {
			return nil, fmt.Errorf("open gzip payload: %w", err)
		}
		defer func() { _ = gr.Close() }()

		out, err := io.ReadAll(io.LimitReader(gr, maxCachePayloadBytes+1))
		if err != nil {
			return nil, fmt.Errorf("read gzip payload: %w", err)
		}

		if len(out) > maxCachePayloadBytes {
			return nil, fmt.Errorf("gzip payload exceeds %d bytes", maxCachePayloadBytes)
		}

		return out, nil
	}

	return blob, nil
}

func isCorruptSQLiteErr(err error) bool {
	if err == nil {
		return false
	}

	msg := strings.ToLower(err.Error())

	return strings.Contains(msg, "not a database") ||
		strings.Contains(msg, "malformed") ||
		strings.Contains(msg, "corrupt")
}

func removeSQLiteFiles(dbPath string) {
	_ = os.Remove(dbPath)
	_ = os.Remove(dbPath + "-wal")
	_ = os.Remove(dbPath + "-shm")
}
