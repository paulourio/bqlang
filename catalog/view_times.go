package catalog

import (
	"cmp"
	"context"
	"crypto/sha1" //nolint:gosec // a change detector, not a security boundary
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"strings"
	"time"
)

// View times. A view's modification time is the latest of its own and its
// base tables' modification times, through views of views. The bases come
// from the view SQL (tables.get, or INFORMATION_SCHEMA.VIEWS during
// RefreshObjectTimes) and are kept as lineage in cache.db; the derived base
// time is stored as base_modified_ns, which the time window reads as
// max(modified_ns, base_modified_ns).

const (
	maxViewBaseTables     = 16     // direct bases per view
	maxLineageViews       = 20_000 // view_lineage_state rows; the least recently computed go first
	maxViewDepth          = 4      // hops from a view to the bases that count
	maxViewLineageNodes   = 256    // refs visited per view
	maxViewRecomputes     = 10_000 // views recomputed per call
	maxPutTableDependents = 1_000  // views recomputed after one tables.get

	lineageStatusOK      = "ok"
	lineageStatusUnknown = "unknown"
)

// viewLimits overrides the view lineage bounds in tests; zero fields use
// the constants.
type viewLimits struct {
	lineageViews, recomputes, putTableDependents, lineageNodes int
}

func (l viewLimits) lineageViewsCap() int { return cmp.Or(l.lineageViews, maxLineageViews) }
func (l viewLimits) recomputesCap() int   { return cmp.Or(l.recomputes, maxViewRecomputes) }
func (l viewLimits) putTableDependentsCap() int {
	return cmp.Or(l.putTableDependents, maxPutTableDependents)
}
func (l viewLimits) lineageNodesCap() int { return cmp.Or(l.lineageNodes, maxViewLineageNodes) }

// tableKey is a lowercased table reference.
type tableKey struct {
	project, dataset, table string
}

func keyOf(ref TableRef) tableKey {
	return tableKey{strings.ToLower(ref.Project), strings.ToLower(ref.Dataset), strings.ToLower(ref.Table)}
}

// resolveViewTime returns the latest own time of view's bases, walking the
// lineage breadth first up to maxViewDepth hops and maxNodes refs.
// A base that is itself a view counts with its own time, and its bases are
// walked in turn; a visited set stops cycles. Refs with no known time (0)
// are skipped, so with none known the result is 0 and the view keeps its
// own time.
func resolveViewTime(view tableKey, maxNodes int, bases func(tableKey) []tableKey, own func(tableKey) int64) int64 {
	visited := map[tableKey]struct{}{view: {}}
	frontier := []tableKey{view}

	var newest int64

	for depth := 1; depth <= maxViewDepth && len(frontier) > 0; depth++ {
		var next []tableKey

		for _, node := range frontier {
			for _, base := range bases(node) {
				if _, seen := visited[base]; seen {
					continue
				}
				// visited holds the view itself plus the refs read so far.
				if len(visited)-1 >= maxNodes {
					return newest
				}
				visited[base] = struct{}{}
				newest = max(newest, own(base))
				next = append(next, base)
			}
		}

		frontier = next
	}

	return newest
}

// lineageReader looks lineage and own times up inside one connection.
type lineageReader struct {
	ctx      context.Context //nolint:containedctx // scoped to one disk operation
	bases    *sql.Stmt
	own      *sql.Stmt
	wildcard *sql.Stmt
	failures int
}

func newLineageReader(ctx context.Context, q interface {
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
},
) (*lineageReader, error) {
	r := &lineageReader{ctx: ctx}

	var err error

	r.bases, err = q.PrepareContext(ctx, `SELECT base_project_lower, base_dataset_lower, base_table_lower
		   FROM view_lineage
		  WHERE view_project_lower = ? AND view_dataset_lower = ? AND view_table_lower = ?`)
	if err != nil {
		return nil, err
	}

	// A table's own time: the latest any source gives. Creation counts too:
	// a table was last changed no earlier than it was created.
	r.own, err = q.PrepareContext(ctx, `SELECT coalesce(max(t), 0) FROM (
		 SELECT max(creation_ns, modified_ns) AS t FROM table_list_entry_cache
		  WHERE project_lower = ?1 AND dataset_lower = ?2 AND table_lower = ?3
		  UNION ALL
		 SELECT max(creation_ns, modified_ns) FROM table_cache
		  WHERE project_lower = ?1 AND dataset_lower = ?2 AND table_lower = ?3
		  UNION ALL
		 SELECT max(creation_ns, modified_ns) FROM stored_table_times
		  WHERE project_lower = ?1 AND dataset_lower = ?2 AND table_lower = ?3)`)
	if err != nil {
		r.close()

		return nil, err
	}

	// A wildcard base (`d.events_*`) reads every table whose name starts
	// with the prefix; its time is the newest of theirs. ?3 and ?4 bound the
	// prefix range.
	r.wildcard, err = q.PrepareContext(ctx, `SELECT coalesce(max(t), 0) FROM (
		 SELECT max(creation_ns, modified_ns) AS t FROM table_list_entry_cache
		  WHERE project_lower = ?1 AND dataset_lower = ?2 AND table_lower >= ?3 AND table_lower < ?4
		  UNION ALL
		 SELECT max(creation_ns, modified_ns) FROM table_cache
		  WHERE project_lower = ?1 AND dataset_lower = ?2 AND table_lower >= ?3 AND table_lower < ?4
		  UNION ALL
		 SELECT max(creation_ns, modified_ns) FROM stored_table_times
		  WHERE project_lower = ?1 AND dataset_lower = ?2 AND table_lower >= ?3 AND table_lower < ?4)`)
	if err != nil {
		r.close()

		return nil, err
	}

	return r, nil
}

func (r *lineageReader) close() {
	for _, stmt := range []*sql.Stmt{r.bases, r.own, r.wildcard} {
		if stmt != nil {
			_ = stmt.Close()
		}
	}
}

func (r *lineageReader) basesOf(k tableKey) []tableKey {
	out, err := scanTableKeys(r.ctx, r.bases, k)
	if err != nil {
		r.failures++
	}

	return out
}

func (r *lineageReader) ownTime(k tableKey) int64 {
	var (
		ns  int64
		row *sql.Row
	)
	if prefix, ok := strings.CutSuffix(k.table, "*"); ok {
		row = r.wildcard.QueryRowContext(r.ctx, k.project, k.dataset, prefix, prefix+"\xff")
	} else {
		row = r.own.QueryRowContext(r.ctx, k.project, k.dataset, k.table)
	}

	if err := row.Scan(&ns); err != nil {
		r.failures++

		return 0
	}

	return ns
}

func viewSQLHash(standardSQL bool, query string) string {
	if !standardSQL {
		return "legacy"
	}

	h := sha1.Sum([]byte(query)) //nolint:gosec // see import

	return hex.EncodeToString(h[:])
}

// viewDefinition is one view's SQL, from tables.get or INFORMATION_SCHEMA.VIEWS.
type viewDefinition struct {
	ref         TableRef
	query       string
	standardSQL bool
}

// putViewLineage replaces the lineage of each view whose SQL changed since
// its lineage was stored, and returns the views it changed. Legacy SQL, SQL
// that does not resolve, and more than maxViewBaseTables bases leave the
// view with no lineage (status unknown), so it keeps its own time.
func (c *diskCache) putViewLineage(views []viewDefinition, now time.Time) []TableRef {
	var changed []TableRef

	ok := c.runDiskWriteChunk(now, false, func(ctx context.Context, db *sql.DB) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		changed = changed[:0]
		for _, v := range views {
			did, err := putOneViewLineageTx(ctx, tx, v, now)
			if err != nil {
				return err
			}
			if did {
				changed = append(changed, v.ref)
			}
		}

		return tx.Commit()
	})
	if !ok {
		return nil
	}

	return changed
}

func putOneViewLineageTx(ctx context.Context, tx *sql.Tx, v viewDefinition, now time.Time) (bool, error) {
	k := keyOf(v.ref)
	hash := viewSQLHash(v.standardSQL, v.query)

	var stored string

	err := tx.QueryRowContext(ctx, `SELECT sql_hash FROM view_lineage_state
		  WHERE view_project_lower = ? AND view_dataset_lower = ? AND view_table_lower = ?`,
		k.project, k.dataset, k.table).Scan(&stored)
	switch {
	case err == nil && stored == hash:
		// Unchanged SQL: only note that it was read.
		_, err = tx.ExecContext(ctx, `UPDATE view_lineage_state SET read_at = ?
		  WHERE view_project_lower = ? AND view_dataset_lower = ? AND view_table_lower = ?`,
			now.UnixNano(), k.project, k.dataset, k.table)

		return false, err
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return false, err
	}

	var (
		refs   []TableRef
		status = lineageStatusUnknown
	)
	if v.standardSQL {
		if got, ok := extractViewBaseTables(v.query, v.ref.Project, v.ref.Dataset, v.ref); ok {
			refs, status = got, lineageStatusOK
		}
	}

	if _, err = tx.ExecContext(ctx, `DELETE FROM view_lineage
		  WHERE view_project_lower = ? AND view_dataset_lower = ? AND view_table_lower = ?`,
		k.project, k.dataset, k.table); err != nil {
		return false, err
	}

	for _, r := range refs {
		b := keyOf(r)
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO view_lineage (
			view_project_lower, view_dataset_lower, view_table_lower,
			base_project_lower, base_dataset_lower, base_table_lower) VALUES (?, ?, ?, ?, ?, ?)`,
			k.project, k.dataset, k.table, b.project, b.dataset, b.table); err != nil {
			return false, err
		}
	}

	_, err = tx.ExecContext(ctx, `INSERT INTO view_lineage_state (
		view_project_lower, view_dataset_lower, view_table_lower, sql_hash, status, base_modified_ns, computed_at, read_at)
		VALUES (?, ?, ?, ?, ?, 0, ?6, ?6)
		ON CONFLICT (view_project_lower, view_dataset_lower, view_table_lower) DO UPDATE SET
			sql_hash = excluded.sql_hash, status = excluded.status,
			computed_at = excluded.computed_at, read_at = excluded.read_at`,
		k.project, k.dataset, k.table, hash, status, now.UnixNano())

	return err == nil, err
}

// evictLineage keeps view_lineage_state within its cap, dropping the least
// recently computed views and their lineage. It runs with the periodic
// prune (enforceCaps), so a tables.get write never counts the state rows.
// It reports whether it dropped any.
func (c *diskCache) evictLineage(ctx context.Context, db *sql.DB) bool {
	limit := c.viewLimits.lineageViewsCap()

	var n int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM view_lineage_state`).Scan(&n); err != nil || n <= limit {
		return false
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer func() { _ = tx.Rollback() }()

	const oldest = `SELECT view_project_lower, view_dataset_lower, view_table_lower FROM view_lineage_state
		 ORDER BY computed_at ASC LIMIT ?`
	if _, err := tx.ExecContext(ctx, `DELETE FROM view_lineage
		  WHERE (view_project_lower, view_dataset_lower, view_table_lower) IN (`+oldest+`)`, n-limit); err != nil {
		return false
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM view_lineage_state
		  WHERE (view_project_lower, view_dataset_lower, view_table_lower) IN (`+oldest+`)`, n-limit); err != nil {
		return false
	}

	if tx.Commit() != nil {
		return false
	}

	c.logger.WarnContext(ctx, "view lineage exceeds its cap; the least recently computed views were dropped",
		slog.Int("max_views", limit), slog.Int("dropped", n-limit))

	return true
}

// recomputeSet collects views to recompute, in order, up to limit.
type recomputeSet struct {
	seen   map[tableKey]struct{}
	out    []tableKey
	limit  int
	capped bool
}

func (r *recomputeSet) add(k tableKey) bool {
	if _, dup := r.seen[k]; dup {
		return true
	}
	if len(r.out) >= r.limit {
		r.capped = true

		return false
	}
	r.seen[k] = struct{}{}
	r.out = append(r.out, k)

	return true
}

// viewsToRecompute returns the views among changed (those with stored
// lineage state) and every view that reads one of them, up to maxViewDepth
// levels up, at most limit views; capped reports that the limit cut them.
func viewsToRecompute(ctx context.Context, db *sql.DB, changed []TableRef, limit int) (views []tableKey, capped bool, err error) {
	// A view reading a wildcard base (`d.events_*`) depends on every table
	// whose name starts with the prefix.
	dependents, err := db.PrepareContext(ctx, `SELECT view_project_lower, view_dataset_lower, view_table_lower
		   FROM view_lineage
		  WHERE base_project_lower = ?1 AND base_dataset_lower = ?2
		    AND (base_table_lower = ?3
		         OR (base_table_lower LIKE '%*'
		             AND substr(?3, 1, length(base_table_lower) - 1) = substr(base_table_lower, 1, length(base_table_lower) - 1)))`)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = dependents.Close() }()

	isView, err := db.PrepareContext(ctx, `SELECT 1 FROM view_lineage_state
		  WHERE view_project_lower = ? AND view_dataset_lower = ? AND view_table_lower = ?`)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = isView.Close() }()

	set := &recomputeSet{seen: map[tableKey]struct{}{}, limit: limit}

	frontier := make([]tableKey, 0, len(changed))
	for _, ref := range changed {
		k := keyOf(ref)
		frontier = append(frontier, k)

		var one int
		if isView.QueryRowContext(ctx, k.project, k.dataset, k.table).Scan(&one) == nil && !set.add(k) {
			return set.out, true, nil
		}
	}

	err = addDependents(ctx, dependents, frontier, set)

	return set.out, set.capped, err
}

// addDependents adds the views reading frontier, then the views reading
// those, up to maxViewDepth levels, until set is full.
func addDependents(ctx context.Context, dependents *sql.Stmt, frontier []tableKey, set *recomputeSet) error {
	visited := map[tableKey]struct{}{}

	for depth := 1; depth <= maxViewDepth && len(frontier) > 0; depth++ {
		var next []tableKey

		for _, base := range frontier {
			if _, done := visited[base]; done {
				continue
			}
			visited[base] = struct{}{}

			views, err := scanTableKeys(ctx, dependents, base)
			if err != nil {
				return err
			}
			for _, v := range views {
				if !set.add(v) {
					return nil
				}
				next = append(next, v)
			}
		}

		frontier = next
	}

	return nil
}

func scanTableKeys(ctx context.Context, stmt *sql.Stmt, k tableKey) ([]tableKey, error) {
	rows, err := stmt.QueryContext(ctx, k.project, k.dataset, k.table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []tableKey
	for rows.Next() {
		var v tableKey
		if err := rows.Scan(&v.project, &v.dataset, &v.table); err != nil {
			return nil, err
		}
		out = append(out, v)
	}

	return out, rows.Err()
}

// extraViews selects views recomputeViewTimes adds to the changed ones.
type extraViews int

const (
	extraViewsNone  extraViews = iota
	extraViewsStale            // views with lineage whose derived time is still 0
	extraViewsAll              // every view with lineage
)

// lineageViews returns the views extra selects, at most limit, least
// recently computed first.
func lineageViews(ctx context.Context, db *sql.DB, extra extraViews, limit int) ([]TableRef, error) {
	if extra == extraViewsNone {
		return nil, nil
	}

	cond := ""
	if extra == extraViewsStale {
		cond = " AND s.base_modified_ns = 0"
	}

	rows, err := db.QueryContext(ctx, `SELECT s.view_project_lower, s.view_dataset_lower, s.view_table_lower
		   FROM view_lineage_state s
		  WHERE s.status = 'ok'`+cond+`
		  ORDER BY s.computed_at ASC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []TableRef
	for rows.Next() {
		var r TableRef
		if err := rows.Scan(&r.Project, &r.Dataset, &r.Table); err != nil {
			return nil, err
		}
		out = append(out, r)
	}

	return out, rows.Err()
}

// recomputeViewTimes recomputes base_modified_ns for the views among changed
// and the views that read them, plus the views extra selects, at most limit.
// Past the limit it logs a warning; the rest
// are recomputed when their bases next change or on the next
// RefreshObjectTimes.
func (c *diskCache) recomputeViewTimes(changed []TableRef, extra extraViews, limit int, now time.Time) {
	c.runDiskWriteChunk(now, false, func(ctx context.Context, db *sql.DB) error {
		more, err := lineageViews(ctx, db, extra, limit)
		if err != nil {
			return err
		}

		views, capped, err := viewsToRecompute(ctx, db, append(changed, more...), limit)
		if err != nil {
			return err
		}
		if capped {
			c.logger.WarnContext(ctx, "view times: too many views to recompute at once; the rest follow later",
				slog.Int("max_views", limit))
		}
		if len(views) == 0 {
			return nil
		}

		return c.writeViewTimes(ctx, db, views, now)
	})
}

// writeViewTimes resolves each view's base time and writes it to the
// lineage state and to the view's listing and tables.get rows.
func (c *diskCache) writeViewTimes(ctx context.Context, db *sql.DB, views []tableKey, now time.Time) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	reader, err := newLineageReader(ctx, tx)
	if err != nil {
		return err
	}
	defer reader.close()

	for _, v := range views {
		ns := resolveViewTime(v, c.viewLimits.lineageNodesCap(), reader.basesOf, reader.ownTime)
		for _, q := range []string{
			`UPDATE view_lineage_state SET base_modified_ns = ?1, computed_at = ?5
			  WHERE view_project_lower = ?2 AND view_dataset_lower = ?3 AND view_table_lower = ?4`,
			`UPDATE table_list_entry_cache SET base_modified_ns = ?1
			  WHERE project_lower = ?2 AND dataset_lower = ?3 AND table_lower = ?4 AND base_modified_ns != ?1`,
			`UPDATE table_cache SET base_modified_ns = ?1
			  WHERE project_lower = ?2 AND dataset_lower = ?3 AND table_lower = ?4 AND base_modified_ns != ?1`,
		} {
			if _, err := tx.ExecContext(ctx, q, ns, v.project, v.dataset, v.table, now.UnixNano()); err != nil {
				return err
			}
		}
	}

	if reader.failures > 0 {
		c.logger.WarnContext(ctx, "view times: some lineage lookups failed", slog.Int("failures", reader.failures))
	}

	return tx.Commit()
}

// pickUpViewBaseTimesTx copies the stored derived base times of a dataset's
// views onto its freshly written listing rows.
func pickUpViewBaseTimesTx(ctx context.Context, tx *sql.Tx, projLower, dsLower string) error {
	_, err := tx.ExecContext(ctx, `UPDATE table_list_entry_cache
	    SET base_modified_ns = s.base_modified_ns
	   FROM view_lineage_state s
	  WHERE s.view_project_lower = table_list_entry_cache.project_lower
	    AND s.view_dataset_lower = table_list_entry_cache.dataset_lower
	    AND s.view_table_lower = table_list_entry_cache.table_lower
	    AND table_list_entry_cache.project_lower = ?
	    AND table_list_entry_cache.dataset_lower = ?
	    AND s.base_modified_ns != table_list_entry_cache.base_modified_ns`, projLower, dsLower)

	return err
}

// viewDefinitionOf returns meta's view SQL when meta is a view.
func viewDefinitionOf(meta *TableMeta) (viewDefinition, bool) {
	if meta == nil || meta.Type != TableTypeView || meta.View == nil {
		return viewDefinition{}, false
	}

	return viewDefinition{ref: meta.Ref, query: meta.View.Query, standardSQL: !meta.View.UseLegacySQL}, true
}

// afterPutTable keeps view times current after a tables.get write: a view's
// lineage is refreshed from its SQL, and the view and the views reading the
// table are recomputed.
//
// A table no view reads, which is most of them, costs one indexed read on a
// read connection and takes no write connection.
func (c *diskCache) afterPutTable(meta *TableMeta, now time.Time) {
	if v, ok := viewDefinitionOf(meta); ok {
		c.putViewLineage([]viewDefinition{v}, now)
	} else if !c.hasDependentViews(meta.Ref) {
		return
	}

	c.recomputeViewTimes([]TableRef{meta.Ref}, extraViewsNone, c.viewLimits.putTableDependentsCap(), now)
}

// hasDependentViews reports whether a stored view reads ref, directly or
// through a wildcard base.
func (c *diskCache) hasDependentViews(ref TableRef) bool {
	k := keyOf(ref)
	found := false

	c.withExistingDB(func(ctx context.Context, db *sql.DB) {
		var one int
		found = db.QueryRowContext(ctx, `SELECT 1 FROM view_lineage
		  WHERE base_project_lower = ?1 AND base_dataset_lower = ?2
		    AND (base_table_lower = ?3
		         OR (base_table_lower LIKE '%*'
		             AND substr(?3, 1, length(base_table_lower) - 1) = substr(base_table_lower, 1, length(base_table_lower) - 1)))
		  LIMIT 1`, k.project, k.dataset, k.table).Scan(&one) == nil
	})

	return found
}
