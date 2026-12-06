package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"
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
	uri := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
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
	if r.db != nil {
		return r.db.Close()
	}
	return nil
}

// Names uses the same search filters, shard grouping and ranking as the Explorer.
func (r *PickerReader) Names(ctx context.Context, req SearchRequest) SearchUpdate {
	u := SearchUpdate{Phase: SearchPhaseLocal}
	s := r.store
	if u.Err = ctx.Err(); u.Err != nil || s == nil {
		return u
	}
	parsed := parseSearchQuery(req.Query)
	if parsed.empty() {
		return u
	}
	limit := req.Limit
	if limit <= 0 {
		limit = defaultSearchCachedLimit
	}
	limit = min(limit, maxSearchCachedTablesLimit)
	now := s.now()
	filter := buildSearchFilter(req, parsed, s.opts.DefaultProject)
	acc := s.newSearchAccumulator(filter, limit)
	s.collectPickerMemory(ctx, acc, parsed, limit, now)
	if u.Err = ctx.Err(); u.Err != nil {
		return u
	}
	var extra *searchAccumulator
	if r.db == nil {
		extra = acc.fuzzyFallback(parsed, limit)
	} else {
		indexTTL := s.disk.effectiveRetentionTTL()
		extra, u.Err = s.collectSearchSnapshot(ctx, r.db, acc, parsed, filter, limit, now, max(indexTTL, s.disk.policy.maxTTL()), indexTTL)
	}
	if u.Err == nil && extra != nil && ctx.Err() == nil {
		s.collectPickerMemory(ctx, extra, parsed, limit, now)
		if ctx.Err() == nil {
			acc.mergeFuzzyHits(ctx, extra)
		}
	}
	if ctx.Err() != nil {
		u.Err = ctx.Err()
		return u
	}
	u.Hits, _, u.Truncated = acc.finalize(parsed, filter, limit)
	return u
}

// WalkMetadata visits memory first and then readable retained disk-only tables.
// Returning false ends the walk. Each disk record is detached from SQLite before
// decoding or calling visit. Large/corrupt records are reported as partial.
func (r *PickerReader) WalkMetadata(ctx context.Context, visit func(*TableMeta) bool) (partial bool, err error) {
	s := r.store
	if err := ctx.Err(); err != nil || s == nil {
		return false, err
	}
	seen := make(map[TableRef]bool)
	cfg := s.currentIndexConfig()
	allowed := func(ref TableRef) bool {
		return !isTempDataset(ref.Dataset) && projectAllowedByGlobs(ref.Project, cfg.IncludeProjects, cfg.ExcludeProjects)
	}
	now := s.now()
	for _, entry := range pickerMap(ctx, &s.mu, &s.mem) {
		m := entry.meta
		if m != nil && !s.isMemEntryExpiredLocked(entry, now) && allowed(m.Ref) {
			seen[m.Ref] = true
			if !visit(m) {
				return true, ctx.Err()
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return partial, err
	}
	return r.walkDiskMetadata(ctx, seen, allowed, visit)
}

func (r *PickerReader) walkDiskMetadata(ctx context.Context, seen map[TableRef]bool, allowed func(TableRef) bool,
	visit func(*TableMeta) bool,
) (partial bool, err error) {
	s := r.store
	if r.db == nil {
		return partial, nil
	}
	now := s.now()
	cutoff := now.Add(-max(s.disk.policy.maxTTL(), s.disk.effectiveRetentionTTL())).UnixNano()
	var cursor int64
	const maxRecords = 20000
	for range maxRecords {
		var ref TableRef
		var payload []byte
		var fetched int64
		err = r.db.QueryRowContext(ctx, `SELECT rowid,project,dataset,table_name,fetched_at,
 CASE WHEN length(payload)<=? THEN payload END FROM table_cache
 WHERE rowid>? AND fetched_at>=? ORDER BY rowid LIMIT 1`, maxCachePayloadBytes, cursor, cutoff).Scan(&cursor, &ref.Project, &ref.Dataset, &ref.Table, &fetched, &payload)
		if errors.Is(err, sql.ErrNoRows) {
			return partial, nil
		}
		if err != nil {
			return partial, fmt.Errorf("read retained table: %w", err)
		}
		if seen[ref] || !allowed(ref) || time.Unix(0, fetched).Before(now.Add(-max(s.disk.policy.ttlForProject(ref.Project), s.disk.effectiveRetentionTTL()))) {
			continue
		}
		if len(payload) == 0 {
			partial = true
			continue
		}
		raw, e := decompressPayload(payload)
		if e != nil {
			partial = true
			continue
		}
		meta, e := DecodeTableJSON(raw, ref)
		if e != nil {
			partial = true
			continue
		}
		if !visit(meta) {
			return true, nil
		}
	}
	return true, nil
}
