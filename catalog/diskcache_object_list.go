package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strings"
	"time"
)

func objectListEntryTable(kind SearchObjectKind) string {
	if kind == SearchKindRoutine {
		return "routine_list_entry_cache"
	}

	return "model_list_entry_cache"
}

func (c *diskCache) putObjectList(list objectList) {
	ok := c.runDiskWriteChunk(list.fetchedAt, true, func(ctx context.Context, db *sql.DB) error {
		return replaceObjectList(ctx, db, list)
	})
	if !ok {
		c.logger.Warn("could not persist catalog listing", slog.String("kind", string(list.kind)),
			slog.String("project", list.project), slog.String("dataset", list.dataset))
	}
}

func replaceObjectList(ctx context.Context, db *sql.DB, list objectList) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	project, dataset := strings.ToLower(list.project), strings.ToLower(list.dataset)
	// Deleting the parent also deletes its entries. Readers see either complete
	// generation, including when the replacement is empty or an insert fails.
	if _, err = tx.ExecContext(ctx, `DELETE FROM object_list_cache WHERE kind = ? AND dataset_lower = ? AND project_lower = ?`,
		list.kind, dataset, project); err != nil {
		return err
	}

	if len(list.entries) == 0 {
		return tx.Commit()
	}
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO object_list_cache (kind, dataset_lower, project_lower, dataset, project, fetched_at)
		VALUES (?, ?, ?, ?, ?, ?) RETURNING id`, list.kind, dataset, project, list.dataset, list.project, list.fetchedAt.UnixNano()).Scan(&id)
	if err != nil {
		return err
	}

	table := objectListEntryTable(list.kind)
	buildInsert := func(n int) string {
		return `INSERT INTO ` + table + ` (list_id, name_lower, name, object_type) VALUES ` + repeatSQLValueTuples("(?,?,?,?)", n)
	}
	batch := newMultiRowInsertBatcher(tx, table, buildInsert(maxMultiRowInsertBatch), buildInsert, len(list.entries), 4)
	defer batch.close()
	for _, entry := range list.entries {
		if err := batch.add(ctx, id, strings.ToLower(entry.Name), entry.Name, entry.Type); err != nil {
			return err
		}
	}
	if err := batch.flush(ctx); err != nil {
		return err
	}

	return tx.Commit()
}

// objectListRetentionPredicate handles project-specific horizons before the
// candidate LIMIT. Expired names in one project must not crowd out live names
// in another. The common case uses a single timestamp bound.
func (p cacheTTLPolicy) objectListRetentionPredicate(now time.Time, indexTTL time.Duration, oldestCutoff int64) (string, []any, error) {
	baseTTL := max(p.baseTTL, indexTTL)
	baseCutoff := now.Add(-baseTTL).UnixNano()
	if baseTTL > 0 && baseCutoff == oldestCutoff {
		return "p.fetched_at >= ?", []any{baseCutoff}, nil
	}

	cutoffs := make(map[string]int64)
	for project, ttl := range p.projectTTLs {
		if ttl > baseTTL {
			cutoffs[project] = now.Add(-ttl).UnixNano()
		}
	}
	encoded, err := json.Marshal(cutoffs)
	if err != nil {
		return "", nil, err
	}

	var fallback any
	if baseTTL > 0 {
		fallback = baseCutoff
	}

	return `p.fetched_at >= COALESCE((SELECT value FROM json_each(?) WHERE key = p.project_lower), ?)`,
		[]any{string(encoded), fallback}, nil
}

func (s *Store) queryDiskObjectList(ctx context.Context, db *sql.DB, acc *searchAccumulator, parsed parsedSearchQuery,
	kind SearchObjectKind, cutoff int64, limit int, now time.Time, indexTTL time.Duration,
) error {
	project, dataset, term := qualifiedFilters(parsed)
	join := " JOIN "
	if project == "" && dataset == "" && len(acc.filter.allowedProjects) == 0 {
		// Start unqualified searches at the name index instead of probing
		// every dataset for the same name range.
		join = " CROSS JOIN "
	}
	retention, cutoffs, err := s.policy.objectListRetentionPredicate(now, indexTTL, cutoff)
	if err != nil {
		return err
	}
	query := `SELECT p.project, p.dataset, e.name, e.object_type, p.fetched_at FROM ` + objectListEntryTable(kind) +
		` e` + join + `object_list_cache p ON p.id = e.list_id WHERE p.kind = ? AND ` + retention
	args := appendSQLArgs([]any{kind}, cutoffs)
	if dataset != "" {
		query += ` AND p.dataset_lower = ?`
		args = append(args, dataset)
	}
	if project != "" {
		query += ` AND p.project_lower = ?`
		args = append(args, project)
	}
	clause, projects := projectFilterSQL(acc.filter, false)
	if len(acc.filter.allowedProjects) > maxSQLProjectInFilter {
		encoded, encErr := json.Marshal(acc.filter.allowedProjects)
		if encErr != nil {
			return encErr
		}
		clause, projects = ` AND p.project_lower IN (SELECT key FROM json_each(?))`, []any{string(encoded)}
	}
	query += clause
	args = append(args, projects...)

	// Give prefixes their own row budget so earlier substring matches cannot
	// displace an exact match before the accumulator ranks the results.
	const order = ` ORDER BY e.name_lower, p.project_lower, p.dataset_lower LIMIT ?`
	prefix := ` AND e.name_lower >= ?`
	params := appendSQLArgs(args, nil, term)
	if upper, ok := prefixUpperBound(term); ok {
		prefix += ` AND e.name_lower < ?`
		params = append(params, upper)
	}

	//nolint:gosec // The query consists of fixed clauses and placeholders. All search data is bound.
	searchSQL := query + prefix + order
	params = append(params, limit)
	if len(term) >= minSubstringSearchLen {
		// Both branches read the same SQLite snapshot during replacement.
		const columns = "project, dataset, name, object_type, fetched_at"
		searchSQL = "SELECT " + columns + " FROM (" + searchSQL + ") UNION ALL SELECT " + columns +
			" FROM (" + query + ` AND instr(e.name_lower, ?) > 1` + order + ")"
		params = appendSQLArgs(params, args, term, limit)
	}

	rows, err := db.QueryContext(ctx, searchSQL, params...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var proj, ds string
		var entry ObjectSummary
		var ts int64
		if err := rows.Scan(&proj, &ds, &entry.Name, &entry.Type, &ts); err != nil {
			return err
		}
		addObjectListHit(acc, kind, proj, ds, entry, SearchSourceDiskCache, time.Unix(0, ts))
	}

	return rows.Err()
}
