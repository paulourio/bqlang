package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strings"
)

// compiledTimeWindow is TimeWindow in stored form: inclusive bounds in
// ms-truncated Unix nanoseconds. since is at least 1, so an unknown time (0)
// never matches a set window.
type compiledTimeWindow struct {
	set          bool
	since, until int64
}

func compileTimeWindow(w TimeWindow) compiledTimeWindow {
	if w.Empty() {
		return compiledTimeWindow{}
	}

	out := compiledTimeWindow{set: true, since: 1, until: math.MaxInt64}
	if !w.Since.IsZero() {
		// A bound before the epoch leaves no lower bound beyond "known".
		out.since = max(timeNS(w.Since), 1)
	}
	if !w.Until.IsZero() {
		// Until at or before the epoch yields 0, which inverts the window.
		out.until = timeNS(w.Until)
	}

	return out
}

// inverted reports a window that no time can satisfy.
func (w compiledTimeWindow) inverted() bool {
	return w.set && w.since > w.until
}

func (w compiledTimeWindow) inRange(ns int64) bool {
	return ns >= w.since && ns <= w.until
}

// matches reports whether t passes the window; an unset window passes all.
func (w compiledTimeWindow) matches(t objectTimes) bool {
	if !w.set {
		return true
	}

	return w.inRange(t.created) || w.inRange(t.modified)
}

// appendTimeWindowSQL appends the window as a residual filter on the given
// creation and modification expressions. It writes nothing for an unset
// window.
func appendTimeWindowSQL(b *strings.Builder, args *[]any, w compiledTimeWindow, createdCol, modifiedCol string) {
	if !w.set {
		return
	}

	b.WriteString(` AND (` + createdCol + ` BETWEEN ? AND ? OR ` + modifiedCol + ` BETWEEN ? AND ?)`)
	*args = append(*args, w.since, w.until, w.since, w.until)
}

func hitTimes(h *SearchHit) objectTimes {
	return timesOf(h.CreationTime, h.ModifiedTime)
}

func setHitTimes(h *SearchHit, t objectTimes) {
	h.CreationTime, h.ModifiedTime = t.createdTime(), t.modifiedTime()
}

const hydrateTimesBatch = 64

type hydrateTimesKey struct {
	project, dataset, name string
}

// hydrateSearchHitTimes fills hit times from cache.db by primary key. It
// never drops a hit, and it ignores errors the way hydrateSearchHitLabels
// does: times are informational once the window has filtered the hits.
func hydrateSearchHitTimes(ctx context.Context, db sqlQuerier, hits []SearchHit) {
	byKind := map[SearchObjectKind][]int{}
	for i := range hits {
		switch hits[i].Kind {
		case SearchKindDataset, SearchKindTable, SearchKindShardGroup, SearchKindRoutine, SearchKindModel:
			byKind[hits[i].Kind] = append(byKind[hits[i].Kind], i)
		default:
		}
	}

	for kind, idx := range byKind {
		for start := 0; start < len(idx); start += hydrateTimesBatch {
			chunk := idx[start:min(start+hydrateTimesBatch, len(idx))]
			found, err := queryHitTimes(ctx, db, kind, hits, chunk)
			if err != nil {
				continue
			}
			for _, i := range chunk {
				if t, ok := found[hitTimesKey(&hits[i])]; ok {
					setHitTimes(&hits[i], mergeHitTimes(hitTimes(&hits[i]), t))
				}
			}
		}
	}
}

func hitTimesKey(h *SearchHit) hydrateTimesKey {
	name := h.Name
	if h.Kind == SearchKindShardGroup && h.NewestShard != "" {
		name = h.NewestShard
	}
	if h.Kind == SearchKindDataset {
		name = ""
	}

	return hydrateTimesKey{strings.ToLower(h.Project), strings.ToLower(h.Dataset), strings.ToLower(name)}
}

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryHitTimes(ctx context.Context, db sqlQuerier, kind SearchObjectKind, hits []SearchHit, chunk []int) (map[hydrateTimesKey]objectTimes, error) {
	var (
		b    strings.Builder
		args []any
	)
	b.WriteString(`(VALUES `)
	for n, i := range chunk {
		if n > 0 {
			b.WriteByte(',')
		}
		k := hitTimesKey(&hits[i])
		b.WriteString(`(?,?,?)`)
		args = append(args, k.project, k.dataset, k.name)
	}
	b.WriteString(`)`)
	keys := b.String()

	var query string
	switch kind {
	case SearchKindDataset:
		query = `SELECT project_lower, dataset_lower, '', creation_ns, modified_ns FROM dataset_list_entry_cache
		  WHERE (project_lower, dataset_lower, '') IN ` + keys
	case SearchKindTable, SearchKindShardGroup:
		// A view's modification time is the latest of its own and its
		// base tables' (base_modified_ns, 0 for other tables).
		query = `SELECT project_lower, dataset_lower, table_lower, creation_ns, max(modified_ns, base_modified_ns)
		   FROM table_list_entry_cache
		  WHERE (project_lower, dataset_lower, table_lower) IN ` + keys + `
		  UNION ALL
		 SELECT project_lower, dataset_lower, table_lower, creation_ns, max(modified_ns, base_modified_ns)
		   FROM table_cache
		  WHERE (project_lower, dataset_lower, table_lower) IN ` + keys
		args = append(args, args...)
	case SearchKindRoutine, SearchKindModel:
		query = `SELECT p.project_lower, p.dataset_lower, e.name_lower, e.creation_ns, e.modified_ns
		   FROM ` + objectListEntryTable(kind) + ` e JOIN object_list_cache p ON p.id = e.list_id
		  WHERE p.kind = ? AND (p.project_lower, p.dataset_lower, e.name_lower) IN ` + keys
		args = append([]any{kind}, args...)
	default:
		return nil, fmt.Errorf("no stored times for %s hits", kind)
	}

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[hydrateTimesKey]objectTimes, len(chunk))
	for rows.Next() {
		var (
			k hydrateTimesKey
			t objectTimes
		)
		if err := rows.Scan(&k.project, &k.dataset, &k.name, &t.created, &t.modified); err != nil {
			return nil, err
		}
		if !t.known() {
			continue
		}
		out[k] = mergeHitTimes(out[k], t)
	}

	return out, rows.Err()
}

// viewTimesBatch caps the view keys of one base-time lookup (3 parameters
// each).
const viewTimesBatch = hydrateTimesBatch

// queryViewBaseTimes returns the derived base time of each view in refs that
// has one, keyed by its lowercased reference. Lookup errors leave views out.
func queryViewBaseTimes(ctx context.Context, db sqlQuerier, refs []TableRef) map[tableKey]int64 {
	out := map[tableKey]int64{}

	for chunk := range slices.Chunk(refs, viewTimesBatch) {
		_ = queryViewBaseTimesChunk(ctx, db, chunk, out)
	}

	return out
}

func queryViewBaseTimesChunk(ctx context.Context, db sqlQuerier, refs []TableRef, out map[tableKey]int64) error {
	var (
		b    strings.Builder
		args []any
	)
	for i, ref := range refs {
		if i > 0 {
			b.WriteByte(',')
		}
		k := keyOf(ref)
		b.WriteString(`(?,?,?)`)
		args = append(args, k.project, k.dataset, k.table)
	}

	rows, err := db.QueryContext(ctx, `SELECT view_project_lower, view_dataset_lower, view_table_lower, base_modified_ns
		   FROM view_lineage_state
		  WHERE base_modified_ns != 0
		    AND (view_project_lower, view_dataset_lower, view_table_lower) IN (VALUES `+b.String()+`)`, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			k  tableKey
			ns int64
		)
		if err := rows.Scan(&k.project, &k.dataset, &k.table, &ns); err != nil {
			return err
		}
		out[k] = ns
	}

	return rows.Err()
}

// applyViewTimesToHits raises the modification time of view hits to their
// base tables' time, so a view has one modification time, max(own, bases),
// whatever API returns it.
func applyViewTimesToHits(ctx context.Context, db sqlQuerier, hits []SearchHit) {
	var refs []TableRef
	for i := range hits {
		if hits[i].Kind == SearchKindTable && hits[i].TableType == TableTypeView {
			refs = append(refs, TableRef{Project: hits[i].Project, Dataset: hits[i].Dataset, Table: hits[i].Name})
		}
	}
	if len(refs) == 0 {
		return
	}

	base := queryViewBaseTimes(ctx, db, refs)
	for i := range hits {
		h := &hits[i]
		if h.Kind != SearchKindTable || h.TableType != TableTypeView {
			continue
		}
		if ns, ok := base[keyOf(TableRef{Project: h.Project, Dataset: h.Dataset, Table: h.Name})]; ok {
			setHitTimes(h, mergeHitTimes(hitTimes(h), objectTimes{modified: ns}))
		}
	}
}

// applyViewTimesToSummaries does for table summaries what
// applyViewTimesToHits does for hits.
func applyViewTimesToSummaries(ctx context.Context, db sqlQuerier, tables []TableSummary) {
	var refs []TableRef
	for i := range tables {
		if tables[i].Type == TableTypeView {
			refs = append(refs, tables[i].Ref)
		}
	}
	if len(refs) == 0 {
		return
	}

	base := queryViewBaseTimes(ctx, db, refs)
	for i := range tables {
		ts := &tables[i]
		if ns, ok := base[keyOf(ts.Ref)]; ok && ts.Type == TableTypeView {
			ts.ModifiedTime = nsToTime(max(timeNS(ts.ModifiedTime), ns))
		}
	}
}

// viewHitTimes gives the view hits of an unwindowed search their base
// tables' time. Windowed searches complete their times before LIMIT
// (windowCheck).
func viewHitTimes(ctx context.Context, db sqlQuerier, hits []SearchHit, w compiledTimeWindow) []SearchHit {
	if !w.set {
		applyViewTimesToHits(ctx, db, hits)
	}

	return hits
}

// windowCheck returns the accumulator check of a windowed search: it
// hydrates every candidate's times from db (nil: memory only), gives views
// their base tables' time, and keeps the candidates whose merged times pass
// w. It runs before ranking and LIMIT, so a candidate that only a stale
// source put in the window does not take the place of one that matches, and
// every returned hit passes TimeWindow.Matches.
func windowCheck(ctx context.Context, db *sql.DB, w compiledTimeWindow) func(hits []SearchHit) []bool {
	if !w.set {
		return nil
	}

	return func(hits []SearchHit) []bool {
		if db != nil {
			hydrateSearchHitTimes(ctx, db, hits)
			applyViewTimesToHits(ctx, db, hits)
		}

		keep := make([]bool, len(hits))
		for i := range hits {
			keep[i] = w.matches(hitTimes(&hits[i]))
		}

		return keep
	}
}

// withViewTimes applies applyViewTimesToSummaries through the store's
// cache.db, when it has one.
func (s *Store) withViewTimes(tables []TableSummary) []TableSummary {
	if s.disk == nil || !slices.ContainsFunc(tables, func(ts TableSummary) bool { return ts.Type == TableTypeView }) {
		return tables
	}

	db, release, err := s.disk.acquireDB(false)
	if err != nil {
		return tables
	}
	defer release()

	applyViewTimesToSummaries(diskReadContext(), db, tables)

	return tables
}
