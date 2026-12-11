package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strings"
	"time"
)

const (
	objectListEntryInsertColCnt = 6
	objectListEntryValueTuple   = "(?,?,?,?,?,?)"
)

var (
	routineListEntryBatch64SQL = buildRoutineListEntryInsertSQL(maxMultiRowInsertBatch)
	modelListEntryBatch64SQL   = buildModelListEntryInsertSQL(maxMultiRowInsertBatch)
)

func buildRoutineListEntryInsertSQL(n int) string {
	return `INSERT INTO routine_list_entry_cache (list_id, name_lower, name, object_type, creation_ns, modified_ns) VALUES ` +
		repeatSQLValueTuples(objectListEntryValueTuple, n)
}

func buildModelListEntryInsertSQL(n int) string {
	return `INSERT INTO model_list_entry_cache (list_id, name_lower, name, object_type, creation_ns, modified_ns) VALUES ` +
		repeatSQLValueTuples(objectListEntryValueTuple, n)
}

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

	table := "model_list_entry_cache"
	fullSQL := modelListEntryBatch64SQL
	buildInsert := buildModelListEntryInsertSQL
	if list.kind == SearchKindRoutine {
		table = "routine_list_entry_cache"
		fullSQL = routineListEntryBatch64SQL
		buildInsert = buildRoutineListEntryInsertSQL
	}
	batch := newMultiRowInsertBatcher(tx, table, fullSQL, buildInsert, len(list.entries), objectListEntryInsertColCnt)
	defer batch.close()
	listID := any(id)
	for _, entry := range list.entries {
		times := timesOf(entry.CreationTime, entry.ModifiedTime)
		if err := batch.add(ctx, listID, strings.ToLower(entry.Name), entry.Name, entry.Type, times.created, times.modified); err != nil {
			return err
		}
	}
	if err := batch.flush(ctx); err != nil {
		return err
	}

	return tx.Commit()
}

// projectRetentionPredicate handles project-specific horizons before the
// candidate LIMIT so expired rows in one project cannot crowd out live rows
// in another. The + prefix prevents SQLite from inverting onto idx_*_fetched.
func (p cacheTTLPolicy) projectRetentionPredicate(colPrefix string, now time.Time, indexTTL time.Duration, oldestCutoff int64) (string, []any) {
	fetchedCol := "+" + colPrefix + "fetched_at"
	projCol := colPrefix + "project_lower"
	baseEff := max(p.baseTTL, indexTTL)
	baseCutoff := now.Add(-baseEff).UnixNano()
	if p.baseTTL > 0 && baseCutoff == oldestCutoff && len(p.projectTTLs) == 0 {
		return fetchedCol + " >= ?", []any{baseCutoff}
	}

	var fallback any
	if p.baseTTL > 0 {
		fallback = baseCutoff
	}

	if len(p.projectTTLs) == 0 {
		return fetchedCol + " >= ?", []any{fallback}
	}

	cutoffs := make(map[string]any, len(p.projectTTLs))
	for project, ttl := range p.projectTTLs {
		key := strings.ToLower(strings.TrimSpace(project))
		if key == "" {
			continue
		}
		if ttl <= 0 {
			cutoffs[key] = nil
			continue
		}
		cutoffs[key] = now.Add(-max(ttl, indexTTL)).UnixNano()
	}

	encoded, _ := json.Marshal(cutoffs)
	encodedStr := string(encoded)
	// Avoid COALESCE: an explicit ttl <= 0 override maps to JSON null and must
	// exclude the project rather than falling back to baseTTL.
	if fallback == nil {
		return fetchedCol + ` >= (SELECT value FROM json_each(?) WHERE key = ` + projCol + `)`,
			[]any{encodedStr}
	}

	return fetchedCol + ` >= CASE WHEN EXISTS (SELECT 1 FROM json_each(?) WHERE key = ` + projCol + `) THEN (SELECT value FROM json_each(?) WHERE key = ` + projCol + `) ELSE ? END`,
		[]any{encodedStr, encodedStr, fallback}
}

func (s *Store) queryDiskObjectList(ctx context.Context, db *sql.Conn, acc *searchAccumulator, parsed parsedSearchQuery,
	kind SearchObjectKind, cutoff int64, limit int, now time.Time, indexTTL time.Duration,
) error {
	project, dataset, term := qualifiedFilters(parsed)
	if dataset != "" && isTempDataset(dataset) {
		return nil
	}

	if len(acc.filter.priorityProjects) > 0 || len(acc.filter.priorityDatasets) > 0 {
		limit = max(limit, maxDiskSearchRows)
	}

	join := " JOIN "
	if project == "" && dataset == "" && len(acc.filter.allowedProjects) == 0 {
		// Start unqualified searches at the name index instead of probing
		// every dataset for the same name range.
		join = " CROSS JOIN "
	}
	retention, cutoffs := s.policy.projectRetentionPredicate("p.", now, indexTTL, cutoff)
	query := `SELECT p.project, p.dataset, e.name, e.object_type, p.fetched_at, e.creation_ns, e.modified_ns FROM ` + objectListEntryTable(kind) +
		` e` + join + `object_list_cache p ON p.id = e.list_id WHERE p.kind = ? AND p.dataset_lower NOT LIKE '\_%' ESCAPE '\' AND ` + retention
	args := appendSQLArgs([]any{kind}, cutoffs)
	if dataset != "" {
		query += ` AND p.dataset_lower = ?`
		args = append(args, dataset)
	}
	if project != "" {
		query += ` AND p.project_lower = ?`
		args = append(args, project)
	}
	clause, projects := projectFilterSQLCol(acc.filter, "p.project_lower", false)
	query += clause
	args = append(args, projects...)

	// Give prefixes their own row budget so earlier substring matches cannot
	// displace an exact match before the accumulator ranks the results.
	const order = ` ORDER BY e.name_lower, p.project_lower, p.dataset_lower LIMIT ?`
	var searchSQL string
	var params []any
	if acc.fuzzy != nil {
		searchSQL = query + ` AND e.name_lower LIKE ? ESCAPE '\'` + order
		params = appendSQLArgs(args, nil, acc.fuzzy.matcher.likePattern(), maxDiskSearchRows+1)
	} else {
		searchSQL, params = objectListSearchSQL(query, order, args, term, limit)
	}

	rows, err := db.QueryContext(ctx, searchSQL, params...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	rowCount := 0
	var (
		proj, ds              string
		entry                 ObjectSummary
		ts                    int64
		createdNS, modifiedNS int64
	)
	for rows.Next() {
		if acc.fuzzy != nil && rowCount >= maxDiskSearchRows {
			acc.truncated = true
			break
		}
		rowCount++
		if err := rows.Scan(&proj, &ds, &entry.Name, &entry.Type, &ts, &createdNS, &modifiedNS); err != nil {
			return err
		}
		entry.CreationTime, entry.ModifiedTime = nsToTime(createdNS), nsToTime(modifiedNS)
		if isTempDataset(ds) {
			continue
		}
		addObjectListHit(acc, kind, proj, ds, entry, SearchSourceDiskCache, time.Unix(0, ts))
	}

	return rows.Err()
}

func objectListSearchSQL(query, order string, args []any, term string, limit int) (string, []any) {
	prefix := ` AND e.name_lower >= ?`
	params := appendSQLArgs(args, nil, term)
	if upper, ok := prefixUpperBound(term); ok {
		prefix += ` AND e.name_lower < ?`
		params = append(params, upper)
	}

	searchSQL := query + prefix + order
	params = append(params, limit)
	if len(term) >= minSubstringSearchLen {
		// Both branches read the same SQLite snapshot during replacement.
		const columns = "project, dataset, name, object_type, fetched_at, creation_ns, modified_ns"
		searchSQL = "SELECT " + columns + " FROM (" + searchSQL + ") UNION ALL SELECT " + columns +
			" FROM (" + query + ` AND instr(e.name_lower, ?) > 1` + order + ")"
		params = appendSQLArgs(params, args, term, limit)
	}

	return searchSQL, params
}
