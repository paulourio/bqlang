package catalog

import (
	"context"
	"database/sql"
	"time"
)

func fuzzySQLScope(filter searchFilter, project, dataset string) (string, []any) {
	clause, args := projectFilterSQLCol(filter, "project_lower", true)
	if project != "" {
		clause += " AND project_lower = ?"
		args = append(args, project)
	}
	if dataset != "" {
		clause += " AND dataset_lower = ?"
		args = append(args, dataset)
	}

	return clause, args
}

func fuzzyDatePrefixSQL(filter searchFilter, matcher *fuzzyMatcher, pattern string) (string, []any) {
	if filter.collapseShards || matcher.datePrefix == "" {
		return "", nil
	}

	dp := matcher.datePrefix
	if len(dp) == 4 && !hasShardYearPrefix(dp) {
		return ` AND (shard_base_lower = '' OR shard_base_lower LIKE ? ESCAPE '\' OR SUBSTR(table_lower, -8) LIKE ? OR SUBSTR(table_lower, -4) = ?)`,
			[]any{pattern, dp + "%", dp}
	}

	return ` AND (shard_base_lower = '' OR shard_base_lower LIKE ? ESCAPE '\' OR SUBSTR(table_lower, -8) LIKE ?)`,
		[]any{pattern, dp + "%"}
}

func (s *Store) queryFuzzyCatalog(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	cutoff int64,
	now time.Time,
	indexTTL time.Duration,
	hasTableCache, hasObjectLists bool,
) error {
	const publicDatasets = ` AND dataset_lower NOT LIKE '\_%' ESCAPE '\'`

	pattern := acc.fuzzy.matcher.likePattern()
	filter := acc.filter
	probeLimit := maxDiskSearchRows + 1
	retClause, retArgs := s.policy.projectRetentionPredicate("", now, indexTTL, cutoff)

	project := ""
	if len(parsed.segments) == 2 {
		project = parsed.segments[0]
	}
	scope, scopeArgs := fuzzySQLScope(filter, project, "")
	if len(parsed.segments) == 1 && filter.allowsKind(SearchKindProject) {
		query := `SELECT project, friendly_name, fetched_at
			        FROM project_cache
			       WHERE project_lower LIKE ? ESCAPE '\' AND ` + retClause + scope + `
			       ORDER BY project_lower
			       LIMIT ?`
		args := appendSQLArgs([]any{pattern}, retArgs)
		args = appendSQLArgs(args, scopeArgs, probeLimit)
		if err := s.scanProjectHits(ctx, db, acc, query, args, maxDiskSearchRows); err != nil {
			return err
		}
	}

	if len(parsed.segments) <= 2 && filter.allowsKind(SearchKindDataset) {
		query := `SELECT project, dataset, friendly_name, location, fetched_at
			        FROM dataset_list_entry_cache
			       WHERE dataset_lower LIKE ? ESCAPE '\'` + publicDatasets + ` AND ` + retClause + scope + `
			       ORDER BY dataset_lower
			       LIMIT ?`
		args := appendSQLArgs([]any{pattern}, retArgs)
		args = appendSQLArgs(args, scopeArgs, probeLimit)
		if err := s.scanDatasetHits(ctx, db, acc, query, args, maxDiskSearchRows); err != nil {
			return err
		}
	}

	if filter.wantsTablesOrShards() {
		if err := s.queryFuzzyTables(ctx, db, acc, filter, parsed, pattern, retClause, retArgs, publicDatasets, probeLimit, hasTableCache); err != nil {
			return err
		}
	}

	if hasObjectLists {
		return s.queryObjectLists(ctx, db, acc, parsed, cutoff, maxDiskSearchRows, now, indexTTL)
	}

	return nil
}

func (s *Store) queryFuzzyTables(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	filter searchFilter,
	parsed parsedSearchQuery,
	pattern, retClause string,
	retArgs []any,
	publicDatasets string,
	probeLimit int,
	hasTableCache bool,
) error {
	proj, ds, _ := qualifiedFilters(parsed)
	tblScope, tblScopeArgs := fuzzySQLScope(filter, proj, ds)
	tblScope = publicDatasets + tblScope
	dpClause, dpArgs := fuzzyDatePrefixSQL(filter, acc.fuzzy.matcher, pattern)
	plainOrder := " ORDER BY project_lower, dataset_lower, table_lower LIMIT ?"
	if proj == "" && ds != "" {
		plainOrder = " ORDER BY table_lower LIMIT ?"
	}

	tables := [2]string{"table_list_entry_cache", "table_cache"}
	tableCount := 1
	if hasTableCache {
		tableCount = 2
	}
	for _, tbl := range tables[:tableCount] {
		if err := s.queryFuzzyTableSource(
			ctx, db, acc, filter, tbl, pattern,
			retClause, retArgs, tblScope, tblScopeArgs, dpClause, dpArgs,
			plainOrder, probeLimit,
		); err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) queryFuzzyTableSource(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	filter searchFilter,
	table, pattern, retClause string,
	retArgs []any,
	scope string,
	scopeArgs []any,
	dpClause string,
	dpArgs []any,
	plainOrder string,
	probeLimit int,
) error {
	if filter.collapseShards {
		shardSQL := `SELECT project, dataset, shard_base_lower,
			                SUBSTR(MAX(SUBSTR(table_name, -8) || table_name), 9),
			                MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
			           FROM ` + table + `
			          WHERE shard_base_lower != ''
			            AND shard_base_lower LIKE ? ESCAPE '\'
			            AND ` + retClause + scope + `
			          GROUP BY shard_base_lower, project_lower, dataset_lower
			          ORDER BY shard_base_lower, project_lower, dataset_lower
			          LIMIT ?`
		shardArgs := appendSQLArgs([]any{pattern}, retArgs)
		shardArgs = appendSQLArgs(shardArgs, scopeArgs, probeLimit)
		if err := s.scanShardGroupHits(ctx, db, acc, filter, shardSQL, shardArgs, maxDiskSearchRows); err != nil {
			return err
		}
	}

	plainFilter := ""
	if filter.collapseShards {
		plainFilter = " AND +shard_base_lower = ''"
	}

	plainSQL := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		           FROM ` + table + `
		          WHERE table_lower LIKE ? ESCAPE '\'
		            AND ` + retClause + plainFilter + scope + dpClause + plainOrder
	plainArgs := appendSQLArgs([]any{pattern}, retArgs)
	plainArgs = appendSQLArgs(plainArgs, scopeArgs)
	plainArgs = appendSQLArgs(plainArgs, dpArgs, probeLimit)

	return s.scanPlainTableHits(ctx, db, acc, plainSQL, plainArgs, maxDiskSearchRows)
}
