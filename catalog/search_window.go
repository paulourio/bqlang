package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"math"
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
