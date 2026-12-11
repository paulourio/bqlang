package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

const pickerDiskPageSize = 64

var (
	pickerMaxMetadataRecords   = 20000
	pickerMaxCachePayloadBytes = maxCachePayloadBytes
)

// PickerReader reads retained catalog data without filling the editor's caches.
// Close it after cancelling and joining the session's reads.
type PickerReader struct {
	store *Store
	db    *sql.DB
}

// OpenPickerReader opens an independent read connection if the cache exists.
// A store with no disk cache still supplies its in-memory catalog.
func (s *Store) OpenPickerReader(ctx context.Context) (*PickerReader, error) {
	r := &PickerReader{store: s}
	if s == nil || s.disk == nil || !s.disk.canUseSWRIndex() {
		return r, nil
	}
	path := s.disk.path()
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return r, nil
	} else if err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&_busy_timeout=5000"}
	db, err := sql.Open(sqliteDriverName, uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	// Use the normal store initializer for legacy caches. Current caches only
	// need the private read-only connection, including on their first open.
	var version int
	if err = db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err == nil && version < catalogIndexSchemaVersion {
		var release func()
		_, release, err = s.disk.acquireDB(false)
		if err == nil {
			release()
			err = ctx.Err()
		}
	}
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	r.db = db
	return r, nil
}

// Close releases the private database connection.
func (r *PickerReader) Close() error {
	if r != nil && r.db != nil {
		return r.db.Close()
	}
	return nil
}

// Names uses the same search filters, shard grouping and ranking as the Explorer.
func (r *PickerReader) Names(ctx context.Context, req SearchRequest) SearchUpdate {
	u := SearchUpdate{Phase: SearchPhaseLocal}
	if r == nil {
		u.Err = ctx.Err()
		return u
	}
	s := r.store
	if u.Err = ctx.Err(); u.Err != nil || s == nil {
		return u
	}
	parsed := parseSearchQuery(req.Query)
	pred := compileSearchPredicate(req.Predicate)
	if parsed.empty() && pred.empty() {
		u.Truncated = pred.truncated

		return u
	}
	limit := req.Limit
	if limit <= 0 {
		limit = defaultSearchCachedLimit
	}
	limit = min(limit, maxSearchCachedTablesLimit)
	now := s.now()
	filter := buildSearchFilter(req, parsed, pred, s.opts.DefaultProject)
	if filter.impossible {
		u.Truncated = pred.truncated

		return u
	}
	acc := s.newSearchAccumulator(filter, limit)

	if u.Err = ctx.Err(); u.Err != nil {
		return u
	}
	s.mu.RLock()
	s.collectMemorySWRHitsLocked(acc, parsed, filter, limit, now)
	s.mu.RUnlock()
	if u.Err = ctx.Err(); u.Err != nil {
		return u
	}

	var (
		extra           *searchAccumulator
		hasObjectLabels bool
	)
	if r.db == nil {
		extra = acc.fuzzyFallback(parsed, limit)
	} else {
		indexTTL := s.disk.effectiveRetentionTTL()
		extra, hasObjectLabels, u.Err = s.collectSearchSnapshot(ctx, r.db, acc, parsed, filter, limit, now, max(indexTTL, s.disk.policy.maxTTL()), indexTTL)
	}
	if u.Err = cmp.Or(u.Err, ctx.Err()); u.Err != nil {
		return u
	}
	if extra != nil {
		s.mu.RLock()
		s.collectMemorySWRHitsLocked(extra, parsed, filter, limit, now)
		s.mu.RUnlock()
		if u.Err = ctx.Err(); u.Err != nil {
			return u
		}
		acc.mergeFuzzyHits(extra)
	}
	if u.Err = ctx.Err(); u.Err != nil {
		return u
	}
	acc.timesCheck = windowCheck(ctx, r.db, filter.pred.window)
	u.Hits, _, u.Truncated = acc.finalize(parsed, filter, limit)
	if hasObjectLabels && r.db != nil {
		hydrateSearchHitLabels(ctx, r.db, u.Hits)
	}
	if r.db != nil {
		u.Hits = viewHitTimes(ctx, r.db, u.Hits, filter.pred.window)
	}
	return u
}

func lowerTableRef(ref TableRef) TableRef {
	return TableRef{
		Project: strings.ToLower(ref.Project),
		Dataset: strings.ToLower(ref.Dataset),
		Table:   strings.ToLower(ref.Table),
	}
}

// WalkMetadata visits memory first and then readable retained disk-only tables.
// Returning false ends the walk. Each disk record is detached from SQLite before
// decoding or calling visit. Large/corrupt records are reported as partial.
func (r *PickerReader) WalkMetadata(ctx context.Context, visit func(*TableMeta) bool) (partial bool, err error) {
	return r.WalkMetadataFiltered(ctx, SearchPredicate{}, visit)
}

// WalkMetadataFiltered visits cached tables matching pred's structural
// filters (Project, Dataset, Leaf, and Labels), pushing those predicates
// into SQLite before decoding table_cache.payload. Predicate.Any is ignored
// here because callers match bare terms against column names and descriptions.
func (r *PickerReader) WalkMetadataFiltered(
	ctx context.Context,
	pred SearchPredicate,
	visit func(*TableMeta) bool,
) (partial bool, err error) {
	if r == nil {
		return false, ctx.Err()
	}
	s := r.store
	if ctxErr := ctx.Err(); ctxErr != nil || s == nil {
		return false, ctxErr
	}

	structural := pred
	structural.Any = TextFilter{}
	compiled := compileSearchPredicate(structural)
	partial = compiled.truncated

	cfg := s.currentIndexConfig()
	allowed := func(ref TableRef) bool {
		return !isTempDataset(ref.Dataset) && projectAllowedByGlobs(ref.Project, cfg.IncludeProjects, cfg.ExcludeProjects)
	}
	now := s.now()
	retention := cfg.RetentionTTL
	if s.disk != nil {
		retention = s.disk.effectiveRetentionTTL()
	}

	memEntries, static := s.snapshotRetainedMemoryTables(now, retention, allowed)
	deferViews := func(m *TableMeta) bool { return r.db != nil && !static[m] }
	seen, stopped, ctxErr := walkMemoryMetadata(ctx, memEntries, compiled, deferViews, visit)
	if stopped || ctxErr != nil {
		return partial || stopped, ctxErr
	}

	diskPartial, diskErr := r.walkDiskMetadata(ctx, now, seen, allowed, compiled, visit)

	return partial || diskPartial, diskErr
}

// snapshotRetainedMemoryTables returns the memory tables a walk visits and
// the static ones among them (PutTable, schema_dirs), which live in memory
// only.
func (s *Store) snapshotRetainedMemoryTables(
	now time.Time, retention time.Duration, allowed func(TableRef) bool,
) (memEntries []*TableMeta, static map[*TableMeta]bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	memEntries = make([]*TableMeta, 0, len(s.mem))
	static = make(map[*TableMeta]bool)
	for _, entry := range s.mem {
		m := entry.meta
		if m == nil || !allowed(m.Ref) {
			continue
		}
		ttl := s.policy.ttlForProject(m.Ref.Project)
		if entry.static || entry.fetchedAt.IsZero() || ttl <= 0 || now.Sub(entry.fetchedAt) <= max(ttl, retention) {
			memEntries = append(memEntries, m)
		}
		if entry.static {
			static[m] = true
		}
	}

	return memEntries, static
}

func walkMemoryMetadata(
	ctx context.Context,
	memEntries []*TableMeta,
	compiled compiledSearchPredicate,
	deferViews func(*TableMeta) bool,
	visit func(*TableMeta) bool,
) (seen map[TableRef]bool, stopped bool, err error) {
	seen = make(map[TableRef]bool, len(memEntries))
	for _, m := range memEntries {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return seen, false, ctxErr
		}
		// Memory has no view lineage: under a time window, cache.db
		// matches views on max(own, base tables). Static views live in
		// memory only and stay here.
		if compiled.window.set && m.Type == TableTypeView && deferViews(m) {
			continue
		}
		lowerRef := lowerTableRef(m.Ref)
		if seen[lowerRef] {
			continue
		}
		seen[lowerRef] = true
		if !compiled.empty() && !compiled.matchesTableStructural(m.Ref, m.Labels, timesFromMeta(m)) {
			continue
		}
		if !visit(m) {
			return seen, true, ctx.Err()
		}
	}

	return seen, false, ctx.Err()
}

type pickerDiskMetaRow struct {
	rowid      int64
	lowerRef   TableRef
	ref        TableRef
	fetchedAt  int64
	payloadLen int
}

func (r *PickerReader) walkDiskMetadata(
	ctx context.Context,
	now time.Time,
	seen map[TableRef]bool,
	allowed func(TableRef) bool,
	pred compiledSearchPredicate,
	visit func(*TableMeta) bool,
) (partial bool, err error) {
	s := r.store
	if r.db == nil || s.disk == nil {
		return partial, nil
	}
	retention := s.disk.effectiveRetentionTTL()
	cutoff := now.Add(-max(s.disk.policy.maxTTL(), retention)).UnixNano()

	predSQL, predArgs := pred.structuralTablePredicateSQL("table_cache")
	//nolint:gosec // predSQL contains only static parameterized SQL clauses.
	pageQuery := `SELECT rowid, project_lower, dataset_lower, table_lower, project, dataset, table_name, fetched_at, length(payload)
 FROM table_cache
 WHERE rowid > ? AND fetched_at >= ? AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + predSQL + `
 ORDER BY rowid LIMIT 64`

	pageStmt, err := r.db.PrepareContext(ctx, pageQuery)
	if err != nil {
		return partial, fmt.Errorf("prepare retained tables: %w", err)
	}
	defer func() { _ = pageStmt.Close() }()

	payloadStmt, err := r.db.PrepareContext(ctx, `SELECT payload FROM table_cache WHERE rowid = ?`)
	if err != nil {
		return partial, fmt.Errorf("prepare retained table payload: %w", err)
	}
	defer func() { _ = payloadStmt.Close() }()

	w := diskMetaWalker{
		ctx:         ctx,
		store:       s,
		now:         now,
		retention:   retention,
		seen:        seen,
		allowed:     allowed,
		visit:       visit,
		payloadStmt: payloadStmt,
		predArgs:    predArgs,
		pageArgs:    make([]any, 2+len(predArgs)),
		batch:       make([]pickerDiskMetaRow, 0, pickerDiskPageSize),
	}
	copy(w.pageArgs[2:], predArgs)

	var cursor int64
	for {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return w.partial, ctxErr
		}
		if pageErr := w.readPage(pageStmt, cursor, cutoff); pageErr != nil {
			return w.partial, fmt.Errorf("read retained tables: %w", pageErr)
		}
		if len(w.batch) == 0 {
			return w.partial, nil
		}
		cursor = w.batch[len(w.batch)-1].rowid
		done, stepErr := w.processBatch()
		if stepErr != nil || done {
			return w.partial, stepErr
		}
		if len(w.batch) < pickerDiskPageSize {
			return w.partial, nil
		}
	}
}

type diskMetaWalker struct {
	ctx         context.Context
	store       *Store
	now         time.Time
	retention   time.Duration
	seen        map[TableRef]bool
	allowed     func(TableRef) bool
	visit       func(*TableMeta) bool
	payloadStmt *sql.Stmt
	predArgs    []any
	pageArgs    []any
	scanRow     pickerDiskMetaRow
	batch       []pickerDiskMetaRow
	payload     []byte
	scanned     int
	eligible    int
	partial     bool
}

func (w *diskMetaWalker) readPage(pageStmt *sql.Stmt, cursor, cutoff int64) error {
	w.batch = w.batch[:0]
	w.pageArgs[0] = cursor
	w.pageArgs[1] = cutoff
	rows, err := pageStmt.QueryContext(w.ctx, w.pageArgs...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if scanErr := rows.Scan(
			&w.scanRow.rowid,
			&w.scanRow.lowerRef.Project, &w.scanRow.lowerRef.Dataset, &w.scanRow.lowerRef.Table,
			&w.scanRow.ref.Project, &w.scanRow.ref.Dataset, &w.scanRow.ref.Table,
			&w.scanRow.fetchedAt, &w.scanRow.payloadLen,
		); scanErr != nil {
			return scanErr
		}
		w.batch = append(w.batch, w.scanRow)
	}
	return rows.Err()
}

func (w *diskMetaWalker) processBatch() (done bool, err error) {
	for _, row := range w.batch {
		if ctxErr := w.ctx.Err(); ctxErr != nil {
			return true, ctxErr
		}
		w.scanned++
		if w.scanned > maxDiskCacheTables {
			w.partial = true
			return true, nil
		}
		if !w.rowEligible(row) {
			continue
		}
		if row.payloadLen <= 0 || row.payloadLen > pickerMaxCachePayloadBytes {
			w.partial = true
			continue
		}
		w.eligible++
		if w.eligible > pickerMaxMetadataRecords {
			w.partial = true
			return true, nil
		}
		meta, ok, loadErr := w.loadRowMeta(row)
		if loadErr != nil {
			return true, loadErr
		}
		if !ok {
			continue
		}
		w.seen[row.lowerRef] = true
		if !w.visit(meta) {
			w.partial = true
			return true, w.ctx.Err()
		}
	}
	return false, nil
}

func (w *diskMetaWalker) rowEligible(row pickerDiskMetaRow) bool {
	if w.seen[row.lowerRef] || !w.allowed(row.ref) {
		return false
	}
	ttl := w.store.disk.policy.ttlForProject(row.ref.Project)
	return ttl > 0 && !time.Unix(0, row.fetchedAt).Before(w.now.Add(-max(ttl, w.retention)))
}

func (w *diskMetaWalker) loadRowMeta(row pickerDiskMetaRow) (*TableMeta, bool, error) {
	w.payload = w.payload[:0]
	err := w.payloadStmt.QueryRowContext(w.ctx, row.rowid).Scan(&w.payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read retained table: %w", err)
	}
	meta := decodeRetainedTable(w.payload, row.ref)
	if meta == nil {
		w.partial = true
		return nil, false, nil
	}
	return meta, true, nil
}

func decodeRetainedTable(payload []byte, ref TableRef) *TableMeta {
	raw, err := decompressPayload(payload)
	if err != nil {
		return nil
	}
	meta, err := DecodeTableJSON(raw, ref)
	if err != nil {
		return nil
	}
	return meta
}
