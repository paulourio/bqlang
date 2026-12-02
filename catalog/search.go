package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

const (
	// maxSearchCachedTablesLimit caps the number of matches returned by
	// Store.SearchCachedTables regardless of the caller's requested limit.
	maxSearchCachedTablesLimit = 200
	// maxDiskSearchRows caps the number of SQLite rows read per search query.
	maxDiskSearchRows = 1024
	// maxIndexedTablesPerDataset caps how many table summaries from one
	// dataset listing are expanded into table_list_entry_cache.
	maxIndexedTablesPerDataset = 10_000
	// minSubstringSearchLen is the shortest query that enables substring
	// matching in addition to prefix matching.
	minSubstringSearchLen = 2
	// tableListEntrySchemaVersion marks a SQLite cache.db whose existing
	// table_list_cache rows have been backfilled into table_list_entry_cache.
	tableListEntrySchemaVersion = 1
)

// PutTableList stores a dataset's table listing directly into the in-memory
// table-list cache and, when configured, the persistent disk cache. It is
// safe for concurrent use and allows embedders (such as a dataset explorer)
// to seed table discovery and cross-dataset search without triggering an
// extra BigQuery REST call.
func (s *Store) PutTableList(project, dataset string, tables []TableSummary) {
	if s == nil {
		return
	}

	proj := strings.TrimSpace(project)
	ds := strings.TrimSpace(dataset)
	if proj == "" || ds == "" {
		return
	}

	clean := normalizeTableSummaries(proj, ds, tables)
	key := strings.ToLower(proj + "." + ds)
	negKey := "list:tables:" + key
	now := s.now()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return
	}

	delete(s.negCache, negKey)
	if len(clean) > 0 {
		s.putTableListLocked(key, clean, now)
	} else {
		delete(s.tableLists, key)
	}
	s.mu.Unlock()

	if s.disk != nil {
		if len(clean) > 0 {
			s.disk.putTableList(proj, ds, clean, now)
		} else {
			s.disk.deleteTableList(proj, ds)
		}
	}
}

func normalizeTableSummaries(project, dataset string, tables []TableSummary) []TableSummary {
	if len(tables) == 0 {
		return nil
	}

	out := make([]TableSummary, 0, len(tables))
	for _, ts := range tables {
		tbl := strings.TrimSpace(ts.Ref.Table)
		if tbl == "" {
			continue
		}

		ref := TableRef{
			Project: strings.TrimSpace(ts.Ref.Project),
			Dataset: strings.TrimSpace(ts.Ref.Dataset),
			Table:   tbl,
		}
		if ref.Project == "" {
			ref.Project = project
		}

		if ref.Dataset == "" {
			ref.Dataset = dataset
		}

		out = append(out, TableSummary{
			Ref:          ref,
			Type:         ts.Type,
			FriendlyName: ts.FriendlyName,
		})
	}

	return out
}

// SearchCachedTables searches all non-expired cached tables across every
// known project and dataset (in-memory schemas, cached dataset table listings,
// and the persistent SQLite disk cache) whose table name matches query
// case-insensitively.
//
// Exact matches rank first, followed by prefix matches, word-boundary
// substring matches (after "_" or "-"), and general substring matches (for
// queries of at least two bytes). At most min(limit, maxSearchCachedTablesLimit)
// results are returned. It never waits on the network.
func (s *Store) SearchCachedTables(query string, limit int) []TableSummary {
	if s == nil || limit <= 0 {
		return nil
	}

	lowerQuery := strings.ToLower(strings.TrimSpace(query))
	if lowerQuery == "" {
		return nil
	}

	capLimit := min(limit, maxSearchCachedTablesLimit)
	allowSubstring := len(lowerQuery) >= minSubstringSearchLen
	now := s.now()

	byFull := make(map[string]TableSummary)
	s.collectMemorySearchMatches(byFull, lowerQuery, allowSubstring, now)

	if s.disk != nil {
		diskMatches := s.disk.searchTables(lowerQuery, capLimit, allowSubstring, now, s.refreshAt.Load())
		for _, ts := range diskMatches {
			mergeSearchSummary(byFull, ts)
		}
	}

	if len(byFull) == 0 {
		return nil
	}

	return rankSearchMatches(byFull, lowerQuery, capLimit)
}

func (s *Store) collectMemorySearchMatches(
	byFull map[string]TableSummary,
	lowerQuery string,
	allowSubstring bool,
	now time.Time,
) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	s.collectMemTableMatchesLocked(byFull, lowerQuery, allowSubstring, now)
	s.collectMemTableListMatchesLocked(byFull, lowerQuery, allowSubstring, now)
}

func (s *Store) collectMemTableMatchesLocked(
	byFull map[string]TableSummary,
	lowerQuery string,
	allowSubstring bool,
	now time.Time,
) {
	for _, entry := range s.mem {
		if entry.meta == nil || s.isMemEntryExpiredLocked(entry, now) {
			continue
		}

		ref := entry.meta.Ref
		if ref.Table == "" || isTempDataset(ref.Dataset) || !matchesTableQuery(ref.Table, lowerQuery, allowSubstring) {
			continue
		}

		mergeSearchSummary(byFull, TableSummary{
			Ref:          ref,
			Type:         entry.meta.Type,
			FriendlyName: entry.meta.FriendlyName,
		})
	}
}

func (s *Store) collectMemTableListMatchesLocked(
	byFull map[string]TableSummary,
	lowerQuery string,
	allowSubstring bool,
	now time.Time,
) {
	for key, entry := range s.tableLists {
		projLower, _, _ := strings.Cut(key, ".")
		ttl := s.policy.ttlForProject(projLower)
		if ttl > 0 && now.Sub(entry.loadedAt) > ttl {
			continue
		}

		for _, ts := range entry.tables {
			if ts.Ref.Table == "" || isTempDataset(ts.Ref.Dataset) || !matchesTableQuery(ts.Ref.Table, lowerQuery, allowSubstring) {
				continue
			}

			mergeSearchSummary(byFull, ts)
		}
	}
}

func matchesTableQuery(tableName, lowerQuery string, allowSubstring bool) bool {
	lowerTbl := strings.ToLower(tableName)
	if strings.HasPrefix(lowerTbl, lowerQuery) {
		return true
	}

	return allowSubstring && strings.Contains(lowerTbl, lowerQuery)
}

func tableSearchRank(tableName, lowerQuery string) int {
	lowerTbl := strings.ToLower(tableName)
	if lowerTbl == lowerQuery {
		return 0
	}

	if strings.HasPrefix(lowerTbl, lowerQuery) {
		return 1
	}

	if strings.Contains(lowerTbl, "_"+lowerQuery) || strings.Contains(lowerTbl, "-"+lowerQuery) {
		return 2
	}

	return 3
}

func mergeSearchSummary(byFull map[string]TableSummary, ts TableSummary) {
	if ts.Ref.Table == "" {
		return
	}

	k := strings.ToLower(ts.Ref.FullName())
	if k == "" {
		return
	}

	if existing, ok := byFull[k]; ok {
		if existing.Type == "" && ts.Type != "" {
			existing.Type = ts.Type
		}

		if existing.FriendlyName == "" && ts.FriendlyName != "" {
			existing.FriendlyName = ts.FriendlyName
		}

		byFull[k] = existing

		return
	}

	byFull[k] = ts
}

func rankSearchMatches(byFull map[string]TableSummary, lowerQuery string, limit int) []TableSummary {
	type scored struct {
		summary   TableSummary
		rank      int
		tblLower  string
		fullLower string
		fullExact string
	}

	items := make([]scored, 0, len(byFull))
	for _, ts := range byFull {
		full := ts.Ref.FullName()
		items = append(items, scored{
			summary:   ts,
			rank:      tableSearchRank(ts.Ref.Table, lowerQuery),
			tblLower:  strings.ToLower(ts.Ref.Table),
			fullLower: strings.ToLower(full),
			fullExact: full,
		})
	}

	slices.SortFunc(items, func(a, b scored) int {
		if c := cmp.Compare(a.rank, b.rank); c != 0 {
			return c
		}

		if c := strings.Compare(a.tblLower, b.tblLower); c != 0 {
			return c
		}

		if c := strings.Compare(a.fullLower, b.fullLower); c != 0 {
			return c
		}

		return strings.Compare(a.fullExact, b.fullExact)
	})

	n := min(limit, len(items))
	out := make([]TableSummary, n)
	for i := range n {
		out[i] = items[i].summary
	}

	return out
}

func (p cacheTTLPolicy) maxTTL() time.Duration {
	m := p.baseTTL
	for _, ttl := range p.projectTTLs {
		if ttl > m {
			m = ttl
		}
	}

	return m
}

// prefixUpperBound returns the smallest string strictly greater than every
// string with prefix under byte-wise UTF-8 (SQLite BINARY) comparison.
func prefixUpperBound(prefix string) (string, bool) {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++

			return string(b[:i+1]), true
		}
	}

	return "", false
}

func (c *diskCache) writeTableListTx(
	ctx context.Context,
	db *sql.DB,
	project, dataset string,
	tables []TableSummary,
	payload []byte,
	fetchedAt int64,
) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin table list tx: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	projLower := strings.ToLower(project)
	dsLower := strings.ToLower(dataset)

	if _, err := tx.ExecContext(
		ctx,
		`INSERT INTO table_list_cache (
			project_lower, dataset_lower, project, dataset, payload, fetched_at
		) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_lower, dataset_lower) DO UPDATE SET
			project    = excluded.project,
			dataset    = excluded.dataset,
			payload    = excluded.payload,
			fetched_at = excluded.fetched_at`,
		projLower,
		dsLower,
		project,
		dataset,
		payload,
		fetchedAt,
	); err != nil {
		return fmt.Errorf("upsert table_list_cache: %w", err)
	}

	if err := c.replaceTableListEntriesTx(ctx, tx, project, dataset, tables, fetchedAt); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit table list tx: %w", err)
	}

	return nil
}

func (c *diskCache) replaceTableListEntriesTx(
	ctx context.Context,
	tx *sql.Tx,
	project, dataset string,
	tables []TableSummary,
	fetchedAt int64,
) error {
	projLower := strings.ToLower(project)
	dsLower := strings.ToLower(dataset)

	if _, err := tx.ExecContext(
		ctx,
		`DELETE FROM table_list_entry_cache WHERE project_lower = ? AND dataset_lower = ?`,
		projLower,
		dsLower,
	); err != nil {
		return fmt.Errorf("clear table_list_entry_cache: %w", err)
	}

	if len(tables) == 0 {
		return nil
	}

	maxIndexed := c.maxIndexedTables
	if maxIndexed <= 0 {
		maxIndexed = maxIndexedTablesPerDataset
	}

	limit := min(len(tables), maxIndexed)
	if len(tables) > maxIndexed {
		c.logger.WarnContext(
			ctx,
			"table list exceeds search index cap; extra tables were omitted from cross-dataset search",
			slog.String("project", project),
			slog.String("dataset", dataset),
			slog.Int("tables", len(tables)),
			slog.Int("max_indexed", maxIndexed),
		)
	}

	stmt, err := tx.PrepareContext(
		ctx,
		`INSERT INTO table_list_entry_cache (
			project_lower, dataset_lower, table_lower,
			project, dataset, table_name, table_type, friendly_name, fetched_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_lower, dataset_lower, table_lower) DO UPDATE SET
			project       = excluded.project,
			dataset       = excluded.dataset,
			table_name    = excluded.table_name,
			table_type    = excluded.table_type,
			friendly_name = excluded.friendly_name,
			fetched_at    = excluded.fetched_at`,
	)
	if err != nil {
		return fmt.Errorf("prepare table_list_entry_cache insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	for _, ts := range tables[:limit] {
		if ts.Ref.Table == "" {
			continue
		}

		if ts.Ref.Project != "" && !strings.EqualFold(ts.Ref.Project, project) {
			continue
		}

		if ts.Ref.Dataset != "" && !strings.EqualFold(ts.Ref.Dataset, dataset) {
			continue
		}

		if _, err := stmt.ExecContext(
			ctx,
			projLower,
			dsLower,
			strings.ToLower(ts.Ref.Table),
			project,
			dataset,
			ts.Ref.Table,
			string(ts.Type),
			ts.FriendlyName,
			fetchedAt,
		); err != nil {
			return fmt.Errorf("insert table_list_entry_cache: %w", err)
		}
	}

	return nil
}

type tableListBlobRow struct {
	project   string
	dataset   string
	payload   []byte
	fetchedAt int64
}

func (c *diskCache) ensureTableListEntryBackfill(ctx context.Context, db *sql.DB) error {
	var userVersion int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&userVersion); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}

	if userVersion >= tableListEntrySchemaVersion {
		return nil
	}

	blobRows, err := readTableListBlobsForBackfill(ctx, db, c.maxLists)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin table list backfill tx: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	for _, row := range blobRows {
		if err := ctx.Err(); err != nil {
			return err
		}

		if row.project == "" || row.dataset == "" || isTempDataset(row.dataset) {
			continue
		}

		tables, ok := decodeCachedTableSummaries(row.payload)
		if !ok || len(tables) == 0 {
			continue
		}

		if err := c.replaceTableListEntriesTx(ctx, tx, row.project, row.dataset, tables, row.fetchedAt); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx, `PRAGMA user_version = 1`); err != nil {
		return fmt.Errorf("set user_version: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit table list backfill tx: %w", err)
	}

	return nil
}

func readTableListBlobsForBackfill(ctx context.Context, db *sql.DB, maxDatasets int) ([]tableListBlobRow, error) {
	if maxDatasets <= 0 {
		maxDatasets = maxDiskCacheLists
	}

	rows, err := db.QueryContext(
		ctx,
		`SELECT project, dataset, payload, fetched_at
		   FROM table_list_cache
		  WHERE dataset_lower NOT LIKE '\_%' ESCAPE '\'
		  ORDER BY fetched_at DESC
		  LIMIT ?`,
		maxDatasets,
	)
	if err != nil {
		return nil, fmt.Errorf("query table_list_cache for backfill: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []tableListBlobRow
	for rows.Next() {
		var r tableListBlobRow
		if scanErr := rows.Scan(&r.project, &r.dataset, &r.payload, &r.fetchedAt); scanErr != nil {
			continue
		}

		out = append(out, r)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate table_list_cache for backfill: %w", err)
	}

	return out, nil
}

func (c *diskCache) searchTables(
	lowerQuery string,
	limit int,
	allowSubstring bool,
	now time.Time,
	minListFetchedAt int64,
) []TableSummary {
	maxTTL := c.policy.maxTTL()
	if maxTTL <= 0 || lowerQuery == "" || limit <= 0 {
		return nil
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil
	}

	ctx := diskReadContext()
	sqlLimit := min(max(limit*4, 256), maxDiskSearchRows)
	minCutoff := now.Add(-maxTTL).UnixNano()
	listCutoff := max(minCutoff, minListFetchedAt)

	byFull := make(map[string]TableSummary)
	if queryErr := c.queryDiskPrefixMatches(ctx, db, byFull, lowerQuery, minCutoff, listCutoff, sqlLimit, now); queryErr != nil {
		release()
		c.resetIfCorrupt(db, queryErr)

		return nil
	}

	if allowSubstring && len(byFull) < limit {
		if queryErr := c.queryDiskSubstringMatches(ctx, db, byFull, lowerQuery, minCutoff, listCutoff, sqlLimit, now); queryErr != nil {
			release()
			c.resetIfCorrupt(db, queryErr)

			return nil
		}
	}

	release()

	out := make([]TableSummary, 0, len(byFull))
	for _, ts := range byFull {
		out = append(out, ts)
	}

	return out
}

func (c *diskCache) queryDiskPrefixMatches(
	ctx context.Context,
	db *sql.DB,
	byFull map[string]TableSummary,
	lowerQuery string,
	minCutoff, listCutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	upper, hasUpper := prefixUpperBound(lowerQuery)

	if err := c.scanDiskPrefixTable(ctx, db, byFull, "table_cache", lowerQuery, upper, hasUpper, minCutoff, sqlLimit, now); err != nil {
		return err
	}

	return c.scanDiskPrefixTable(ctx, db, byFull, "table_list_entry_cache", lowerQuery, upper, hasUpper, listCutoff, sqlLimit, now)
}

func (c *diskCache) scanDiskPrefixTable(
	ctx context.Context,
	db *sql.DB,
	byFull map[string]TableSummary,
	table, lowerQuery, upper string,
	hasUpper bool,
	cutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	q, args := buildDiskPrefixQuery(table, lowerQuery, upper, hasUpper, cutoff, sqlLimit)
	if q == "" {
		return nil
	}

	return c.scanDiskSearchQuery(ctx, db, byFull, q, args, now)
}

func buildDiskPrefixQuery(table, lowerQuery, upper string, hasUpper bool, cutoff int64, sqlLimit int) (string, []any) {
	switch table {
	case "table_cache":
		if hasUpper {
			return `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			          FROM table_cache
			         WHERE table_lower >= ? AND table_lower < ?
			           AND fetched_at >= ?
			           AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
			         ORDER BY table_lower ASC, project_lower ASC, dataset_lower ASC
			         LIMIT ?`, []any{lowerQuery, upper, cutoff, sqlLimit}
		}

		return `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		          FROM table_cache
		         WHERE table_lower >= ?
		           AND fetched_at >= ?
		           AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		         ORDER BY table_lower ASC, project_lower ASC, dataset_lower ASC
		         LIMIT ?`, []any{lowerQuery, cutoff, sqlLimit}
	case "table_list_entry_cache":
		if hasUpper {
			return `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			          FROM table_list_entry_cache
			         WHERE table_lower >= ? AND table_lower < ?
			           AND fetched_at >= ?
			           AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
			         ORDER BY table_lower ASC, project_lower ASC, dataset_lower ASC
			         LIMIT ?`, []any{lowerQuery, upper, cutoff, sqlLimit}
		}

		return `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		          FROM table_list_entry_cache
		         WHERE table_lower >= ?
		           AND fetched_at >= ?
		           AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		         ORDER BY table_lower ASC, project_lower ASC, dataset_lower ASC
		         LIMIT ?`, []any{lowerQuery, cutoff, sqlLimit}
	default:
		return "", nil
	}
}

func (c *diskCache) queryDiskSubstringMatches(
	ctx context.Context,
	db *sql.DB,
	byFull map[string]TableSummary,
	lowerQuery string,
	minCutoff, listCutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	if err := c.scanDiskSearchQuery(
		ctx,
		db,
		byFull,
		`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		   FROM table_cache
		  WHERE instr(table_lower, ?) > 1
		    AND fetched_at >= ?
		    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		  ORDER BY table_lower ASC, project_lower ASC, dataset_lower ASC
		  LIMIT ?`,
		[]any{lowerQuery, minCutoff, sqlLimit},
		now,
	); err != nil {
		return err
	}

	return c.scanDiskSearchQuery(
		ctx,
		db,
		byFull,
		`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		   FROM table_list_entry_cache
		  WHERE instr(table_lower, ?) > 1
		    AND fetched_at >= ?
		    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
		  ORDER BY table_lower ASC, project_lower ASC, dataset_lower ASC
		  LIMIT ?`,
		[]any{lowerQuery, listCutoff, sqlLimit},
		now,
	)
}

func (c *diskCache) scanDiskSearchQuery(
	ctx context.Context,
	db *sql.DB,
	byFull map[string]TableSummary,
	query string,
	args []any,
	now time.Time,
) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			proj, ds, tbl, typ, friendly string
			fetchedAt                    int64
		)
		if scanErr := rows.Scan(&proj, &ds, &tbl, &typ, &friendly, &fetchedAt); scanErr != nil {
			continue
		}

		if proj == "" || ds == "" || tbl == "" || isTempDataset(ds) {
			continue
		}

		if isCacheExpired(now, fetchedAt, c.policy.ttlForProject(proj)) {
			continue
		}

		tableType := TableType(typ)
		if tableType == "" {
			tableType = TableTypeTable
		}

		mergeSearchSummary(byFull, TableSummary{
			Ref:          TableRef{Project: proj, Dataset: ds, Table: tbl},
			Type:         tableType,
			FriendlyName: friendly,
		})
	}

	return rows.Err()
}
