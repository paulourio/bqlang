package catalog

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

const (
	publicDatasetsSQL  = ` AND dataset_lower NOT LIKE '\_%' ESCAPE '\'`
	publicDatasetsTSQL = ` AND t.dataset_lower NOT LIKE '\_%' ESCAPE '\'`
)

func predicateDiskSQLLimit(filter searchFilter, capLimit int) int {
	if len(filter.priorityProjects) == 0 && len(filter.priorityDatasets) == 0 && len(filter.allowedProjects) <= maxSQLProjectInFilter {
		return min(max(capLimit*2, 64), maxDiskSearchRows)
	}

	return min(max(capLimit*4, 256), maxDiskSearchRows)
}

func (s *Store) queryPredicateCatalog(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	filter searchFilter,
	cutoff int64,
	capLimit int,
	now time.Time,
	indexTTL time.Duration,
	hasTableCache *bool,
	hasObjectLists bool,
	hasObjectLabels bool,
) error {
	sqlLimit := predicateDiskSQLLimit(filter, capLimit)
	pred := filter.pred
	retClause, retArgs := s.policy.projectRetentionPredicate("", now, indexTTL, cutoff)
	labelsReady := !pred.hasPosLabel || hasObjectLabels

	if len(parsed.segments) <= 1 && filter.allowsKind(SearchKindProject) && !pred.hasPosLabel && !pred.window.set &&
		len(pred.leaf.must) == 0 && len(pred.dataset.must) == 0 {
		if err := s.queryDiskPredicateProjects(ctx, db, acc, parsed, filter, retClause, retArgs, sqlLimit); err != nil {
			return err
		}
	}

	if len(parsed.segments) <= 2 && filter.allowsKind(SearchKindDataset) && len(pred.leaf.must) == 0 && labelsReady {
		if err := s.queryDiskPredicateDatasets(ctx, db, acc, parsed, filter, retClause, retArgs, cutoff, now, indexTTL, sqlLimit); err != nil {
			return err
		}
	}

	if filter.wantsTablesOrShards() && labelsReady {
		if err := s.queryDiskPredicateTables(ctx, db, acc, parsed, filter, retClause, retArgs, cutoff, now, indexTTL, sqlLimit, hasTableCache); err != nil {
			return err
		}
	}

	return s.queryDiskPredicateAllObjectLists(ctx, db, acc, parsed, filter, cutoff, sqlLimit, now, indexTTL, hasObjectLists)
}

func (s *Store) queryDiskPredicateAllObjectLists(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	filter searchFilter,
	cutoff int64,
	sqlLimit int,
	now time.Time,
	indexTTL time.Duration,
	hasObjectLists bool,
) error {
	if !hasObjectLists || filter.pred.hasPosLabel {
		return nil
	}

	for _, kind := range []SearchObjectKind{SearchKindRoutine, SearchKindModel} {
		if filter.allowsKind(kind) {
			if err := s.queryDiskPredicateObjectList(ctx, db, acc, parsed, filter, kind, cutoff, sqlLimit, now, indexTTL); err != nil {
				return err
			}
		}
	}

	return nil
}

func appendPrefixRangeSQL(b *strings.Builder, args *[]any, col, term string) (upper string, hasUpper bool) {
	upper, hasUpper = prefixUpperBound(term)
	if hasUpper {
		b.WriteString(` AND `)
		b.WriteString(col)
		b.WriteString(` >= ? AND `)
		b.WriteString(col)
		b.WriteString(` < ?`)
		*args = append(*args, term, upper)
	} else {
		b.WriteString(` AND `)
		b.WriteString(col)
		b.WriteString(` >= ?`)
		*args = append(*args, term)
	}

	return upper, hasUpper
}

func appendNotPrefixRangeSQL(b *strings.Builder, args *[]any, col, term, upper string, hasUpper bool) {
	if hasUpper {
		b.WriteString(` AND NOT (`)
		b.WriteString(col)
		b.WriteString(` >= ? AND `)
		b.WriteString(col)
		b.WriteString(` < ?)`)
		*args = append(*args, term, upper)
	} else {
		b.WriteString(` AND NOT (`)
		b.WriteString(col)
		b.WriteString(` >= ?)`)
		*args = append(*args, term)
	}
}

func appendParsedTermSQL(b *strings.Builder, args *[]any, col, friendlyCol, term string) {
	if term == "" {
		return
	}
	if len(term) < minSubstringSearchLen {
		appendPrefixRangeSQL(b, args, col, term)

		return
	}
	if friendlyCol != "" {
		b.WriteString(` AND (instr(`)
		b.WriteString(col)
		b.WriteString(`, ?) > 0 OR instr(`)
		b.WriteString(friendlyCol)
		b.WriteString(`, ?) > 0)`)
		*args = append(*args, term, term)
	} else {
		b.WriteString(` AND instr(`)
		b.WriteString(col)
		b.WriteString(`, ?) > 0`)
		*args = append(*args, term)
	}
}

func (s *Store) queryDiskPredicateProjects(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	filter searchFilter,
	retClause string,
	retArgs []any,
	sqlLimit int,
) error {
	pred := filter.pred
	projClause, projArgs := projectFilterSQL(filter, false)
	probeLimit := sqlLimit + 1

	var qTerm string
	if len(parsed.segments) == 1 {
		qTerm = parsed.segments[0]
	}

	run := func(extraWhere string, extraArgs []any) (int, error) {
		var b strings.Builder
		args := make([]any, 0, len(retArgs)+len(projArgs)+len(extraArgs)+8)
		b.WriteString(`SELECT project, friendly_name, fetched_at FROM project_cache WHERE `)
		b.WriteString(retClause)
		args = append(args, retArgs...)
		b.WriteString(projClause)
		args = append(args, projArgs...)
		b.WriteString(extraWhere)
		args = append(args, extraArgs...)
		b.WriteString(` ORDER BY project_lower ASC LIMIT ?`)
		args = append(args, probeLimit)

		return s.scanProjectHitsCount(ctx, db, acc, b.String(), args, sqlLimit)
	}

	buildRest := func(skipProjIdx, skipAnyIdx int, skipParsed bool) (string, []any) {
		var b strings.Builder
		var args []any
		appendTextFilterSQL(&b, &args, pred.project, "project_lower", "friendly_lower", skipProjIdx)
		appendAnyFilterSQL(&b, &args, pred.any, "project_lower", "", "", "friendly_lower", skipAnyIdx)
		if !skipParsed && qTerm != "" {
			appendParsedTermSQL(&b, &args, "project_lower", "friendly_lower", qTerm)
		}

		return b.String(), args
	}

	switch {
	case len(pred.project.must) > 0:
		term, idx := selectLongestTerm(pred.project.must)
		restSQL, restArgs := buildRest(idx, -1, false)

		var p1 strings.Builder
		var p1Args []any
		upper, hasUpper := appendPrefixRangeSQL(&p1, &p1Args, "project_lower", term)
		p1.WriteString(restSQL)
		p1Args = append(p1Args, restArgs...)
		n, err := run(p1.String(), p1Args)
		if err != nil || n >= sqlLimit {
			return err
		}

		var p2 strings.Builder
		var p2Args []any
		p2.WriteString(` AND (instr(project_lower, ?) > 0 OR instr(friendly_lower, ?) > 0)`)
		p2Args = append(p2Args, term, term)
		appendNotPrefixRangeSQL(&p2, &p2Args, "project_lower", term, upper, hasUpper)
		p2.WriteString(restSQL)
		p2Args = append(p2Args, restArgs...)
		_, err = run(p2.String(), p2Args)

		return err

	case len(pred.any.must) > 0:
		term, idx := selectLongestTerm(pred.any.must)
		restSQL, restArgs := buildRest(-1, idx, false)

		var p1 strings.Builder
		var p1Args []any
		upper, hasUpper := appendPrefixRangeSQL(&p1, &p1Args, "project_lower", term)
		p1.WriteString(restSQL)
		p1Args = append(p1Args, restArgs...)
		n, err := run(p1.String(), p1Args)
		if err != nil || n >= sqlLimit {
			return err
		}

		var p2 strings.Builder
		var p2Args []any
		p2.WriteString(` AND (instr(project_lower, ?) > 0 OR instr(friendly_lower, ?) > 0)`)
		p2Args = append(p2Args, term, term)
		appendNotPrefixRangeSQL(&p2, &p2Args, "project_lower", term, upper, hasUpper)
		p2.WriteString(restSQL)
		p2Args = append(p2Args, restArgs...)
		_, err = run(p2.String(), p2Args)

		return err

	case qTerm != "":
		restSQL, restArgs := buildRest(-1, -1, true)
		var p1 strings.Builder
		var p1Args []any
		appendPrefixRangeSQL(&p1, &p1Args, "project_lower", qTerm)
		p1.WriteString(restSQL)
		p1Args = append(p1Args, restArgs...)
		n, err := run(p1.String(), p1Args)
		if err != nil || n >= sqlLimit || len(qTerm) < minSubstringSearchLen {
			return err
		}

		var p2 strings.Builder
		var p2Args []any
		p2.WriteString(` AND (instr(project_lower, ?) > 1 OR instr(friendly_lower, ?) > 0)`)
		p2Args = append(p2Args, qTerm, qTerm)
		p2.WriteString(restSQL)
		p2Args = append(p2Args, restArgs...)
		_, err = run(p2.String(), p2Args)

		return err

	default:
		restSQL, restArgs := buildRest(-1, -1, false)
		_, err := run(restSQL, restArgs)

		return err
	}
}

type twoPhaseRunner func(extraWhere string, extraArgs []any) (int, error)

func runPrefixThenFallbackSQL(
	run twoPhaseRunner,
	col, term string,
	restSQL string,
	restArgs []any,
	limit int,
	allowFallback bool,
	buildFallback func(upper string, hasUpper bool) (string, []any),
) error {
	var p1 strings.Builder
	var p1Args []any
	upper, hasUpper := appendPrefixRangeSQL(&p1, &p1Args, col, term)
	p1.WriteString(restSQL)
	p1Args = append(p1Args, restArgs...)
	n, err := run(p1.String(), p1Args)
	if err != nil || n >= limit || !allowFallback {
		return err
	}

	fbSQL, fbArgs := buildFallback(upper, hasUpper)
	_, err = run(fbSQL+restSQL, append(fbArgs, restArgs...))

	return err
}

func (s *Store) queryDiskPredicateDatasets(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	filter searchFilter,
	retClause string,
	retArgs []any,
	cutoff int64,
	now time.Time,
	indexTTL time.Duration,
	sqlLimit int,
) error {
	pred := filter.pred
	qProj, qDS := parsedDatasetSegments(parsed)

	if len(pred.dataset.must) == 0 && len(pred.any.must) == 0 && len(pred.project.must) == 0 && qProj == "" && qDS == "" && pred.hasPosLabel {
		return s.queryDiskPredicateDatasetsByLabel(ctx, db, acc, filter, cutoff, now, indexTTL, sqlLimit)
	}

	preventProjIdx := len(pred.dataset.must) > 0 || len(pred.any.must) > 0 || (qProj == "" && qDS != "")
	projClause, projArgs := projectFilterSQL(filter, preventProjIdx)

	run := func(extraWhere string, extraArgs []any) (int, error) {
		var b strings.Builder
		args := make([]any, 0, len(retArgs)+len(projArgs)+len(extraArgs)+8)
		b.WriteString(`SELECT project, dataset, friendly_name, location, fetched_at FROM dataset_list_entry_cache WHERE `)
		b.WriteString(retClause)
		args = append(args, retArgs...)
		b.WriteString(publicDatasetsSQL)
		b.WriteString(projClause)
		args = append(args, projArgs...)
		if qProj != "" {
			b.WriteString(` AND project_lower = ?`)
			args = append(args, qProj)
		}
		b.WriteString(extraWhere)
		args = append(args, extraArgs...)
		b.WriteString(` ORDER BY dataset_lower ASC, project_lower ASC LIMIT ?`)
		args = append(args, sqlLimit+1)

		return s.scanDatasetHitsCount(ctx, db, acc, b.String(), args, sqlLimit)
	}

	buildRest := func(skipProjIdx, skipDSIdx, skipAnyIdx int, skipParsedDS bool) (string, []any) {
		var b strings.Builder
		var args []any
		appendTextFilterSQL(&b, &args, pred.project, "project_lower", "", skipProjIdx)
		appendTextFilterSQL(&b, &args, pred.dataset, "dataset_lower", "friendly_lower", skipDSIdx)
		appendAnyFilterSQL(&b, &args, pred.any, "project_lower", "dataset_lower", "", "friendly_lower", skipAnyIdx)
		appendLabelFiltersSQL(&b, &args, pred.labels, labelKindDataset, "dataset_list_entry_cache.project_lower", "dataset_list_entry_cache.dataset_lower", "''", -1)
		appendTimeWindowSQL(&b, &args, pred.window, "creation_ns", "modified_ns")
		if !skipParsedDS && qDS != "" {
			appendParsedTermSQL(&b, &args, "dataset_lower", "friendly_lower", qDS)
		}

		return b.String(), args
	}

	return runDatasetPredicatePlan(run, buildRest, pred, qDS, sqlLimit)
}

func parsedDatasetSegments(parsed parsedSearchQuery) (qProj, qDS string) {
	switch len(parsed.segments) {
	case 2:
		return parsed.segments[0], parsed.segments[1]
	case 1:
		return "", parsed.segments[0]
	default:
		return "", ""
	}
}

func runDatasetPredicatePlan(
	run twoPhaseRunner,
	buildRest func(skipProjIdx, skipDSIdx, skipAnyIdx int, skipParsedDS bool) (string, []any),
	pred compiledSearchPredicate,
	qDS string,
	sqlLimit int,
) error {
	switch {
	case len(pred.dataset.must) > 0:
		term, idx := selectLongestTerm(pred.dataset.must)
		restSQL, restArgs := buildRest(-1, idx, -1, false)

		return runPrefixThenFallbackSQL(run, "dataset_lower", term, restSQL, restArgs, sqlLimit, true, func(upper string, hasUpper bool) (string, []any) {
			var b strings.Builder
			args := []any{term, term}
			b.WriteString(` AND (instr(dataset_lower, ?) > 0 OR instr(friendly_lower, ?) > 0)`)
			appendNotPrefixRangeSQL(&b, &args, "dataset_lower", term, upper, hasUpper)

			return b.String(), args
		})

	case len(pred.any.must) > 0:
		term, idx := selectLongestTerm(pred.any.must)
		restSQL, restArgs := buildRest(-1, -1, idx, false)

		return runPrefixThenFallbackSQL(run, "dataset_lower", term, restSQL, restArgs, sqlLimit, true, func(upper string, hasUpper bool) (string, []any) {
			var b strings.Builder
			args := []any{term, term, term}
			b.WriteString(` AND (instr(project_lower, ?) > 0 OR instr(dataset_lower, ?) > 0 OR instr(friendly_lower, ?) > 0)`)
			appendNotPrefixRangeSQL(&b, &args, "dataset_lower", term, upper, hasUpper)

			return b.String(), args
		})

	case len(pred.project.must) > 0:
		term, idx := selectLongestTerm(pred.project.must)
		restSQL, restArgs := buildRest(idx, -1, -1, false)

		return runPrefixThenFallbackSQL(run, "project_lower", term, restSQL, restArgs, sqlLimit, true, func(string, bool) (string, []any) {
			return ` AND instr(project_lower, ?) > 1`, []any{term}
		})

	case qDS != "":
		restSQL, restArgs := buildRest(-1, -1, -1, true)

		return runPrefixThenFallbackSQL(run, "dataset_lower", qDS, restSQL, restArgs, sqlLimit, len(qDS) >= minSubstringSearchLen, func(string, bool) (string, []any) {
			return ` AND (instr(dataset_lower, ?) > 1 OR instr(friendly_lower, ?) > 0)`, []any{qDS, qDS}
		})

	default:
		restSQL, restArgs := buildRest(-1, -1, -1, false)
		_, err := run(restSQL, restArgs)

		return err
	}
}

func (s *Store) queryDiskPredicateDatasetsByLabel(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	filter searchFilter,
	cutoff int64,
	now time.Time,
	indexTTL time.Duration,
	sqlLimit int,
) error {
	pred := filter.pred
	driving, driveIdx, ok := selectDrivingLabel(pred.labels)
	if !ok {
		return nil
	}

	retClauseT, retArgsT := s.policy.projectRetentionPredicate("t.", now, indexTTL, cutoff)

	projClause, projArgs := projectFilterSQLCol(filter, "t.project_lower", true)

	var b strings.Builder
	var args []any
	b.WriteString(`SELECT t.project, t.dataset, t.friendly_name, t.location, t.fetched_at FROM (`)
	appendDrivingLabelSubquerySQL(&b, &args, labelKindDataset, driving)
	b.WriteString(`) lbl JOIN dataset_list_entry_cache t ON t.project_lower = lbl.project_lower AND t.dataset_lower = lbl.dataset_lower WHERE `)
	b.WriteString(retClauseT)
	args = append(args, retArgsT...)
	b.WriteString(publicDatasetsTSQL)
	b.WriteString(projClause)
	args = append(args, projArgs...)
	appendTextFilterSQL(&b, &args, pred.project, "t.project_lower", "", -1)
	appendTextFilterSQL(&b, &args, pred.dataset, "t.dataset_lower", "t.friendly_lower", -1)
	appendAnyFilterSQL(&b, &args, pred.any, "t.project_lower", "t.dataset_lower", "", "t.friendly_lower", -1)
	appendLabelFiltersSQL(&b, &args, pred.labels, labelKindDataset, "t.project_lower", "t.dataset_lower", "''", driveIdx)
	appendTimeWindowSQL(&b, &args, pred.window, "t.creation_ns", "t.modified_ns")
	b.WriteString(` ORDER BY t.dataset_lower ASC, t.project_lower ASC LIMIT ?`)
	args = append(args, sqlLimit+1)

	_, err := s.scanDatasetHitsCount(ctx, db, acc, b.String(), args, sqlLimit)

	return err
}

func (s *Store) queryDiskPredicateTables(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	filter searchFilter,
	retClause string,
	retArgs []any,
	cutoff int64,
	now time.Time,
	indexTTL time.Duration,
	sqlLimit int,
	hasTableCache *bool,
) error {
	qProj, qDS, qTerm := qualifiedFilters(parsed)
	if qDS != "" && isTempDataset(qDS) {
		return nil
	}

	for _, table := range [2]string{"table_list_entry_cache", "table_cache"} {
		if table == "table_cache" {
			var exists bool
			if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM table_cache)").Scan(&exists); err != nil {
				return err
			}
			if hasTableCache != nil {
				*hasTableCache = exists
			}
			if !exists {
				continue
			}
		}

		if err := s.queryDiskPredicateTableSource(ctx, db, acc, table, qProj, qDS, qTerm, filter, retClause, retArgs, cutoff, now, indexTTL, sqlLimit); err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) queryDiskPredicateTableSource(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, qProj, qDS, qTerm string,
	filter searchFilter,
	retClause string,
	retArgs []any,
	cutoff int64,
	now time.Time,
	indexTTL time.Duration,
	sqlLimit int,
) error {
	pred := filter.pred

	switch {
	case len(pred.leaf.must) > 0:
		term, idx := selectLongestTerm(pred.leaf.must)

		return s.queryDiskPredicateTableByName(ctx, db, acc, table, qProj, qDS, qTerm, filter, retClause, retArgs, sqlLimit, term, idx, -1, false)

	case len(pred.any.must) > 0:
		term, idx := selectLongestTerm(pred.any.must)

		return s.queryDiskPredicateTableByName(ctx, db, acc, table, qProj, qDS, qTerm, filter, retClause, retArgs, sqlLimit, term, -1, idx, false)

	case len(pred.dataset.must) > 0 || qDS != "":
		return s.queryDiskPredicateTableByContainer(ctx, db, acc, table, qProj, qDS, qTerm, filter, retClause, retArgs, sqlLimit, true)

	case len(pred.project.must) > 0 || qProj != "":
		return s.queryDiskPredicateTableByContainer(ctx, db, acc, table, qProj, qDS, qTerm, filter, retClause, retArgs, sqlLimit, false)

	case pred.hasPosLabel:
		return s.queryDiskPredicateTableByLabel(ctx, db, acc, table, qProj, qDS, qTerm, filter, cutoff, now, indexTTL, sqlLimit)

	case qTerm != "":
		return s.queryDiskPredicateTableByName(ctx, db, acc, table, qProj, qDS, qTerm, filter, retClause, retArgs, sqlLimit, qTerm, -1, -1, true)

	default:
		return s.queryDiskPredicateTableNegationOnly(ctx, db, acc, table, filter, retClause, retArgs, sqlLimit)
	}
}

func appendTableCommonFiltersSQL(
	b *strings.Builder,
	args *[]any,
	pred compiledSearchPredicate,
	outerTable, nameExpr, qProj, qDS, qTerm string,
	skipProjIdx, skipDSIdx, skipLeafIdx, skipAnyIdx, skipLabelIdx int,
	skipParsedTerm bool,
) {
	prefix := ""
	if outerTable != "" {
		prefix = outerTable + "."
	}
	projCol := prefix + "project_lower"
	dsCol := prefix + "dataset_lower"
	tblCol := prefix + "table_lower"
	friendlyCol := prefix + "friendly_lower"

	if qProj != "" {
		b.WriteString(` AND `)
		b.WriteString(projCol)
		b.WriteString(` = ?`)
		*args = append(*args, qProj)
	}
	if qDS != "" {
		b.WriteString(` AND `)
		b.WriteString(dsCol)
		b.WriteString(` = ?`)
		*args = append(*args, qDS)
	}
	if !skipParsedTerm && qTerm != "" {
		appendParsedTermSQL(b, args, nameExpr, friendlyCol, qTerm)
	}

	appendTextFilterSQL(b, args, pred.project, projCol, "", skipProjIdx)
	appendTextFilterSQL(b, args, pred.dataset, dsCol, "", skipDSIdx)
	appendTextFilterSQL(b, args, pred.leaf, nameExpr, "", skipLeafIdx)
	appendAnyFilterSQL(b, args, pred.any, projCol, dsCol, nameExpr, friendlyCol, skipAnyIdx)
	appendLabelFiltersSQL(b, args, pred.labels, labelKindTable, projCol, dsCol, tblCol, skipLabelIdx)
	appendTimeWindowSQL(b, args, pred.window, prefix+"creation_ns", "max("+prefix+"modified_ns, "+prefix+"base_modified_ns)")
}

func tableNameFallbackBuilder(nameCol, driveTerm string, isAnyDrive bool) func(upper string, hasUpper bool) (string, []any) {
	return func(upper string, hasUpper bool) (string, []any) {
		if isAnyDrive {
			var b strings.Builder
			args := []any{driveTerm, driveTerm, driveTerm, driveTerm}
			b.WriteString(` AND (instr(project_lower, ?) > 0 OR instr(dataset_lower, ?) > 0 OR instr(`)
			b.WriteString(nameCol)
			b.WriteString(`, ?) > 0 OR instr(friendly_lower, ?) > 0)`)
			appendNotPrefixRangeSQL(&b, &args, nameCol, driveTerm, upper, hasUpper)

			return b.String(), args
		}

		return ` AND instr(` + nameCol + `, ?) > 1`, []any{driveTerm}
	}
}

func (s *Store) queryDiskPredicateTableByName(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, qProj, qDS, qTerm string,
	filter searchFilter,
	retClause string,
	retArgs []any,
	sqlLimit int,
	driveTerm string,
	skipLeafIdx, skipAnyIdx int,
	skipParsedTerm bool,
) error {
	projClause, projArgs := projectFilterSQL(filter, true)
	isAnyDrive := skipAnyIdx >= 0
	allowFallback := !skipParsedTerm || len(driveTerm) >= minSubstringSearchLen

	if filter.collapseShards {
		if err := s.queryDiskPredicateTableShardsByName(
			ctx, db, acc, table, qProj, qDS, qTerm, filter,
			retClause, retArgs, projClause, projArgs,
			sqlLimit, driveTerm, skipLeafIdx, skipAnyIdx, skipParsedTerm, isAnyDrive, allowFallback,
		); err != nil {
			return err
		}
		if !filter.allowsKind(SearchKindTable) {
			return nil
		}
	}

	return s.queryDiskPredicateTablePlainByName(
		ctx, db, acc, table, qProj, qDS, qTerm, filter,
		retClause, retArgs, projClause, projArgs,
		sqlLimit, driveTerm, skipLeafIdx, skipAnyIdx, skipParsedTerm, isAnyDrive, allowFallback,
	)
}

func (s *Store) queryDiskPredicateTableShardsByName(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, qProj, qDS, qTerm string,
	filter searchFilter,
	retClause string,
	retArgs []any,
	projClause string,
	projArgs []any,
	sqlLimit int,
	driveTerm string,
	skipLeafIdx, skipAnyIdx int,
	skipParsedTerm, isAnyDrive, allowFallback bool,
) error {
	runShardWithMode := func(phaseWhere string, phaseArgs []any, useShardIdx bool) (int, error) {
		var b strings.Builder
		args := make([]any, 0, len(retArgs)+len(projArgs)+len(phaseArgs)+12)
		b.WriteString(`SELECT project, dataset, shard_base_lower, SUBSTR(MAX(SUBSTR(table_name, -8) || table_name), 9), MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at) FROM `)
		b.WriteString(table)
		if useShardIdx {
			b.WriteString(` WHERE shard_base_lower != ''`)
		} else {
			b.WriteString(` WHERE +shard_base_lower != ''`)
		}
		b.WriteString(phaseWhere)
		args = append(args, phaseArgs...)
		b.WriteString(` AND `)
		b.WriteString(retClause)
		args = append(args, retArgs...)
		b.WriteString(publicDatasetsSQL)
		b.WriteString(projClause)
		args = append(args, projArgs...)
		appendTableCommonFiltersSQL(&b, &args, filter.pred, table, "shard_base_lower", qProj, qDS, qTerm, -1, -1, skipLeafIdx, skipAnyIdx, -1, skipParsedTerm)
		b.WriteString(` GROUP BY shard_base_lower, project_lower, dataset_lower ORDER BY shard_base_lower ASC, project_lower ASC, dataset_lower ASC LIMIT ?`)
		args = append(args, sqlLimit+1)

		return s.scanShardGroupHitsCount(ctx, db, acc, filter, b.String(), args, sqlLimit)
	}
	runShard := func(phaseWhere string, phaseArgs []any) (int, error) {
		return runShardWithMode(phaseWhere, phaseArgs, true)
	}

	if err := runPrefixThenFallbackSQL(runShard, "shard_base_lower", driveTerm, "", nil, sqlLimit, allowFallback, tableNameFallbackBuilder("shard_base_lower", driveTerm, isAnyDrive)); err != nil {
		return err
	}
	if skipParsedTerm && allowFallback {
		_, err := runShardWithMode(` AND rowid IN (SELECT rowid FROM `+table+` WHERE friendly_lower != '' AND instr(friendly_lower, ?) > 0) AND instr(shard_base_lower, ?) = 0`, []any{driveTerm, driveTerm}, false)

		return err
	}

	return nil
}

func (s *Store) queryDiskPredicateTablePlainByName(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, qProj, qDS, qTerm string,
	filter searchFilter,
	retClause string,
	retArgs []any,
	projClause string,
	projArgs []any,
	sqlLimit int,
	driveTerm string,
	skipLeafIdx, skipAnyIdx int,
	skipParsedTerm, isAnyDrive, allowFallback bool,
) error {
	plainOnly := ""
	if filter.collapseShards {
		plainOnly = ` AND +shard_base_lower = ''`
	}

	runPlain := func(phaseWhere string, phaseArgs []any) (int, error) {
		var b strings.Builder
		args := make([]any, 0, len(retArgs)+len(projArgs)+len(phaseArgs)+12)
		b.WriteString(`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at FROM `)
		b.WriteString(table)
		b.WriteString(` WHERE `)
		b.WriteString(retClause)
		args = append(args, retArgs...)
		b.WriteString(plainOnly)
		b.WriteString(publicDatasetsSQL)
		b.WriteString(projClause)
		args = append(args, projArgs...)
		b.WriteString(phaseWhere)
		args = append(args, phaseArgs...)
		appendTableCommonFiltersSQL(&b, &args, filter.pred, table, "table_lower", qProj, qDS, qTerm, -1, -1, skipLeafIdx, skipAnyIdx, -1, skipParsedTerm)
		b.WriteString(` ORDER BY table_lower ASC, project_lower ASC, dataset_lower ASC LIMIT ?`)
		args = append(args, sqlLimit+1)

		return s.scanPlainTableHitsCount(ctx, db, acc, b.String(), args, sqlLimit)
	}

	if err := runPrefixThenFallbackSQL(runPlain, "table_lower", driveTerm, "", nil, sqlLimit, allowFallback, tableNameFallbackBuilder("table_lower", driveTerm, isAnyDrive)); err != nil {
		return err
	}
	if skipParsedTerm && allowFallback {
		_, err := runPlain(` AND rowid IN (SELECT rowid FROM `+table+` WHERE friendly_lower != '' AND instr(friendly_lower, ?) > 0)`, []any{driveTerm})

		return err
	}

	return nil
}

type tableContainerDrive struct {
	col         string
	exactVal    string
	driveTerm   string
	effQProj    string
	effQDS      string
	skipProjIdx int
	skipDSIdx   int
}

func resolveTableContainerDrive(pred compiledSearchPredicate, qProj, qDS string, byDataset bool) tableContainerDrive {
	d := tableContainerDrive{effQProj: qProj, effQDS: qDS, skipProjIdx: -1, skipDSIdx: -1}
	if byDataset {
		d.col = "dataset_lower"
		if qDS != "" {
			d.exactVal = qDS
			d.effQDS = ""
		} else {
			d.driveTerm, d.skipDSIdx = selectLongestTerm(pred.dataset.must)
		}

		return d
	}

	d.col = "project_lower"
	if qProj != "" {
		d.exactVal = qProj
		d.effQProj = ""
	} else {
		d.driveTerm, d.skipProjIdx = selectLongestTerm(pred.project.must)
	}

	return d
}

func (s *Store) queryDiskPredicateTableByContainer(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, qProj, qDS, qTerm string,
	filter searchFilter,
	retClause string,
	retArgs []any,
	sqlLimit int,
	byDataset bool,
) error {
	projClause, projArgs := projectFilterSQL(filter, byDataset)
	drive := resolveTableContainerDrive(filter.pred, qProj, qDS, byDataset)

	run := func(phaseWhere string, phaseArgs []any) (int, error) {
		var b strings.Builder
		args := make([]any, 0, len(retArgs)+len(projArgs)+len(phaseArgs)+12)
		nameExpr := "table_lower"
		if filter.collapseShards {
			nameExpr = `CASE WHEN shard_base_lower != '' THEN shard_base_lower ELSE table_lower END`
			b.WriteString(`SELECT ` + collapsedMixedSelectCols + ` FROM `)
		} else {
			b.WriteString(`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at FROM `)
		}
		b.WriteString(table)
		b.WriteString(` WHERE `)
		b.WriteString(retClause)
		args = append(args, retArgs...)
		b.WriteString(publicDatasetsSQL)
		if filter.collapseShards && !filter.allowsKind(SearchKindTable) {
			b.WriteString(` AND shard_base_lower != ''`)
		}
		b.WriteString(projClause)
		args = append(args, projArgs...)
		b.WriteString(phaseWhere)
		args = append(args, phaseArgs...)
		appendTableCommonFiltersSQL(&b, &args, filter.pred, table, nameExpr, drive.effQProj, drive.effQDS, qTerm, drive.skipProjIdx, drive.skipDSIdx, -1, -1, -1, false)
		if filter.collapseShards {
			b.WriteString(` GROUP BY project_lower, dataset_lower, shard_base_lower, CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END LIMIT ?`)
			args = append(args, sqlLimit+1)

			return s.scanShardGroupHitsCount(ctx, db, acc, filter, b.String(), args, sqlLimit)
		}
		b.WriteString(` ORDER BY table_lower ASC, project_lower ASC, dataset_lower ASC LIMIT ?`)
		args = append(args, sqlLimit+1)

		return s.scanPlainTableHitsCount(ctx, db, acc, b.String(), args, sqlLimit)
	}

	if drive.exactVal != "" {
		_, err := run(` AND `+drive.col+` = ?`, []any{drive.exactVal})

		return err
	}

	return runPrefixThenFallbackSQL(run, drive.col, drive.driveTerm, "", nil, sqlLimit, true, func(string, bool) (string, []any) {
		return ` AND instr(` + drive.col + `, ?) > 1`, []any{drive.driveTerm}
	})
}

func (s *Store) queryDiskPredicateTableByLabel(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, qProj, qDS, qTerm string,
	filter searchFilter,
	cutoff int64,
	now time.Time,
	indexTTL time.Duration,
	sqlLimit int,
) error {
	pred := filter.pred
	driving, driveIdx, ok := selectDrivingLabel(pred.labels)
	if !ok {
		return nil
	}

	retClauseT, retArgsT := s.policy.projectRetentionPredicate("t.", now, indexTTL, cutoff)
	projClause, projArgs := projectFilterSQLCol(filter, "t.project_lower", true)

	var b strings.Builder
	var args []any
	nameExpr := "t.table_lower"
	if filter.collapseShards {
		nameExpr = `CASE WHEN t.shard_base_lower != '' THEN t.shard_base_lower ELSE t.table_lower END`
		b.WriteString(`SELECT t.project, t.dataset, t.shard_base_lower,
			CASE WHEN t.shard_base_lower != '' THEN SUBSTR(MAX(SUBSTR(t.table_name, -8) || t.table_name), 9) ELSE MAX(t.table_name) END,
			MAX(t.table_type), MAX(t.friendly_name), COUNT(*), MAX(t.fetched_at) FROM (`)
	} else {
		b.WriteString(`SELECT t.project, t.dataset, t.table_name, t.table_type, t.friendly_name, t.fetched_at FROM (`)
	}
	appendDrivingLabelSubquerySQL(&b, &args, labelKindTable, driving)
	b.WriteString(`) lbl JOIN `)
	b.WriteString(table)
	b.WriteString(` t ON t.project_lower = lbl.project_lower AND t.dataset_lower = lbl.dataset_lower AND t.table_lower = lbl.name_lower WHERE `)
	b.WriteString(retClauseT)
	args = append(args, retArgsT...)
	b.WriteString(publicDatasetsTSQL)
	if filter.collapseShards && !filter.allowsKind(SearchKindTable) {
		b.WriteString(` AND t.shard_base_lower != ''`)
	}
	b.WriteString(projClause)
	args = append(args, projArgs...)
	appendTableCommonFiltersSQL(&b, &args, pred, "t", nameExpr, qProj, qDS, qTerm, -1, -1, -1, -1, driveIdx, false)

	if filter.collapseShards {
		b.WriteString(` GROUP BY t.project_lower, t.dataset_lower, t.shard_base_lower, CASE WHEN t.shard_base_lower != '' THEN '' ELSE t.table_lower END LIMIT ?`)
		args = append(args, sqlLimit+1)
		_, err := s.scanShardGroupHitsCount(ctx, db, acc, filter, b.String(), args, sqlLimit)

		return err
	}

	b.WriteString(` ORDER BY t.table_lower ASC, t.project_lower ASC, t.dataset_lower ASC LIMIT ?`)
	args = append(args, sqlLimit+1)
	_, err := s.scanPlainTableHitsCount(ctx, db, acc, b.String(), args, sqlLimit)

	return err
}

func (s *Store) queryDiskPredicateTableNegationOnly(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table string,
	filter searchFilter,
	retClause string,
	retArgs []any,
	sqlLimit int,
) error {
	pred := filter.pred
	projClause, projArgs := projectFilterSQL(filter, false)

	var b strings.Builder
	args := make([]any, 0, len(retArgs)+len(projArgs)+8)
	nameExpr := "table_lower"
	if filter.collapseShards {
		nameExpr = `CASE WHEN shard_base_lower != '' THEN shard_base_lower ELSE table_lower END`
		b.WriteString(`SELECT ` + collapsedMixedSelectCols + ` FROM `)
	} else {
		b.WriteString(`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at FROM `)
	}
	b.WriteString(table)
	b.WriteString(` WHERE `)
	b.WriteString(retClause)
	args = append(args, retArgs...)
	b.WriteString(publicDatasetsSQL)
	if filter.collapseShards && !filter.allowsKind(SearchKindTable) {
		b.WriteString(` AND shard_base_lower != ''`)
	}
	b.WriteString(projClause)
	args = append(args, projArgs...)
	appendTableCommonFiltersSQL(&b, &args, pred, table, nameExpr, "", "", "", -1, -1, -1, -1, -1, false)

	if filter.collapseShards {
		b.WriteString(` GROUP BY project_lower, dataset_lower, shard_base_lower, CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END LIMIT ?`)
		args = append(args, sqlLimit+1)
		_, err := s.scanShardGroupHitsCount(ctx, db, acc, filter, b.String(), args, sqlLimit)

		return err
	}

	b.WriteString(` ORDER BY table_lower ASC, project_lower ASC, dataset_lower ASC LIMIT ?`)
	args = append(args, sqlLimit+1)
	_, err := s.scanPlainTableHitsCount(ctx, db, acc, b.String(), args, sqlLimit)

	return err
}

func (s *Store) queryDiskPredicateObjectList(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	filter searchFilter,
	kind SearchObjectKind,
	cutoff int64,
	limit int,
	now time.Time,
	indexTTL time.Duration,
) error {
	qProj, qDS, qTerm := qualifiedFilters(parsed)
	if qDS != "" && isTempDataset(qDS) {
		return nil
	}

	if len(filter.priorityProjects) > 0 || len(filter.priorityDatasets) > 0 {
		limit = max(limit, maxDiskSearchRows)
	}
	probeLimit := limit + 1
	pred := filter.pred
	retention, cutoffs := s.policy.projectRetentionPredicate("p.", now, indexTTL, cutoff)
	projClause, projArgs := projectFilterSQLCol(filter, "p.project_lower", false)

	base := `SELECT p.project, p.dataset, e.name, e.object_type, p.fetched_at FROM ` + objectListEntryTable(kind) +
		` e JOIN object_list_cache p ON p.id = e.list_id WHERE p.kind = ? AND p.dataset_lower NOT LIKE '\_%' ESCAPE '\' AND ` + retention
	baseArgs := appendSQLArgs([]any{kind}, cutoffs)
	if qProj != "" {
		base += ` AND p.project_lower = ?`
		baseArgs = append(baseArgs, qProj)
	}
	if qDS != "" {
		base += ` AND p.dataset_lower = ?`
		baseArgs = append(baseArgs, qDS)
	}
	base += projClause
	baseArgs = append(baseArgs, projArgs...)

	run := func(extraWhere string, extraArgs []any) (int, error) {
		q := base + extraWhere + ` ORDER BY e.name_lower, p.project_lower, p.dataset_lower LIMIT ?`
		args := appendSQLArgs(baseArgs, extraArgs, probeLimit)

		return s.scanObjectListHitsCount(ctx, db, acc, kind, q, args, limit)
	}

	buildRest := func(skipProjIdx, skipDSIdx, skipLeafIdx, skipAnyIdx int, skipParsed bool) (string, []any) {
		var b strings.Builder
		var args []any
		appendTextFilterSQL(&b, &args, pred.project, "p.project_lower", "", skipProjIdx)
		appendTextFilterSQL(&b, &args, pred.dataset, "p.dataset_lower", "", skipDSIdx)
		appendTextFilterSQL(&b, &args, pred.leaf, "e.name_lower", "", skipLeafIdx)
		appendAnyFilterSQL(&b, &args, pred.any, "p.project_lower", "p.dataset_lower", "e.name_lower", "", skipAnyIdx)
		appendTimeWindowSQL(&b, &args, pred.window, "e.creation_ns", "e.modified_ns")
		if !skipParsed && qTerm != "" {
			appendParsedTermSQL(&b, &args, "e.name_lower", "", qTerm)
		}

		return b.String(), args
	}

	return runObjectListPredicatePlan(run, buildRest, pred, qTerm, limit)
}

func runObjectListPredicatePlan(
	run twoPhaseRunner,
	buildRest func(skipProjIdx, skipDSIdx, skipLeafIdx, skipAnyIdx int, skipParsed bool) (string, []any),
	pred compiledSearchPredicate,
	qTerm string,
	limit int,
) error {
	switch {
	case len(pred.leaf.must) > 0:
		term, idx := selectLongestTerm(pred.leaf.must)
		restSQL, restArgs := buildRest(-1, -1, idx, -1, false)

		return runPrefixThenFallbackSQL(run, "e.name_lower", term, restSQL, restArgs, limit, true, func(string, bool) (string, []any) {
			return ` AND instr(e.name_lower, ?) > 1`, []any{term}
		})

	case len(pred.any.must) > 0:
		term, idx := selectLongestTerm(pred.any.must)
		restSQL, restArgs := buildRest(-1, -1, -1, idx, false)

		return runPrefixThenFallbackSQL(run, "e.name_lower", term, restSQL, restArgs, limit, true, func(upper string, hasUpper bool) (string, []any) {
			var b strings.Builder
			args := []any{term, term, term}
			b.WriteString(` AND (instr(p.project_lower, ?) > 0 OR instr(p.dataset_lower, ?) > 0 OR instr(e.name_lower, ?) > 0)`)
			appendNotPrefixRangeSQL(&b, &args, "e.name_lower", term, upper, hasUpper)

			return b.String(), args
		})

	case len(pred.dataset.must) > 0:
		term, idx := selectLongestTerm(pred.dataset.must)
		restSQL, restArgs := buildRest(-1, idx, -1, -1, false)

		return runPrefixThenFallbackSQL(run, "p.dataset_lower", term, restSQL, restArgs, limit, true, func(string, bool) (string, []any) {
			return ` AND instr(p.dataset_lower, ?) > 1`, []any{term}
		})

	case len(pred.project.must) > 0:
		term, idx := selectLongestTerm(pred.project.must)
		restSQL, restArgs := buildRest(idx, -1, -1, -1, false)

		return runPrefixThenFallbackSQL(run, "p.project_lower", term, restSQL, restArgs, limit, true, func(string, bool) (string, []any) {
			return ` AND instr(p.project_lower, ?) > 1`, []any{term}
		})

	case qTerm != "":
		restSQL, restArgs := buildRest(-1, -1, -1, -1, true)

		return runPrefixThenFallbackSQL(run, "e.name_lower", qTerm, restSQL, restArgs, limit, len(qTerm) >= minSubstringSearchLen, func(string, bool) (string, []any) {
			return ` AND instr(e.name_lower, ?) > 1`, []any{qTerm}
		})

	default:
		restSQL, restArgs := buildRest(-1, -1, -1, -1, false)
		_, err := run(restSQL, restArgs)

		return err
	}
}

func (s *Store) scanObjectListHitsCount(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	kind SearchObjectKind,
	query string,
	args []any,
	maxRows int,
) (int, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()

	var (
		proj, ds string
		entry    ObjectSummary
		ts       int64
		seen     int
	)
	for rows.Next() {
		if maxRows > 0 && seen >= maxRows {
			acc.truncated = true

			break
		}
		seen++
		if scanErr := rows.Scan(&proj, &ds, &entry.Name, &entry.Type, &ts); scanErr != nil {
			return seen, scanErr
		}
		if isTempDataset(ds) {
			continue
		}
		addObjectListHit(acc, kind, proj, ds, entry, SearchSourceDiskCache, time.Unix(0, ts))
	}

	return seen, rows.Err()
}

type fuzzyPredicateCtx struct {
	pattern         string
	retClause       string
	retArgs         []any
	projClause      string
	projArgs        []any
	skipLeafMustIdx int
	skipAnyMustIdx  int
	probeLimit      int
}

func (s *Store) queryFuzzyPredicateCatalog(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	cutoff int64,
	now time.Time,
	indexTTL time.Duration,
	hasTableCache, hasObjectLists, hasObjectLabels bool,
) error {
	filter := acc.filter
	pred := filter.pred
	retClause, retArgs := s.policy.projectRetentionPredicate("", now, indexTTL, cutoff)
	projClause, projArgs := projectFilterSQLCol(filter, "project_lower", true)

	fctx := fuzzyPredicateCtx{
		pattern:         acc.fuzzy.matcher.likePattern(),
		retClause:       retClause,
		retArgs:         retArgs,
		projClause:      projClause,
		projArgs:        projArgs,
		skipLeafMustIdx: -1,
		skipAnyMustIdx:  -1,
		probeLimit:      maxDiskSearchRows + 1,
	}
	if len(pred.leaf.must) == 1 && len(pred.any.must) == 0 {
		fctx.skipLeafMustIdx = 0
	} else if len(pred.any.must) == 1 && len(pred.leaf.must) == 0 {
		fctx.skipAnyMustIdx = 0
	}

	labelsReady := !pred.hasPosLabel || hasObjectLabels
	if err := s.queryFuzzyPredicateProjects(ctx, db, acc, fctx); err != nil {
		return err
	}
	if labelsReady {
		if err := s.queryFuzzyPredicateDatasets(ctx, db, acc, fctx); err != nil {
			return err
		}
		if err := s.queryFuzzyPredicateTables(ctx, db, acc, fctx, hasTableCache); err != nil {
			return err
		}
	}

	return s.queryFuzzyPredicateObjectLists(ctx, db, acc, fctx, cutoff, now, indexTTL, hasObjectLists)
}

func (s *Store) queryFuzzyPredicateProjects(ctx context.Context, db *sql.Conn, acc *searchAccumulator, fctx fuzzyPredicateCtx) error {
	filter := acc.filter
	pred := filter.pred
	if !filter.allowsKind(SearchKindProject) || pred.hasPosLabel || pred.window.set || len(pred.leaf.must) > 0 || len(pred.dataset.must) > 0 {
		return nil
	}

	var b strings.Builder
	args := make([]any, 0, len(fctx.retArgs)+len(fctx.projArgs)+8)
	b.WriteString(`SELECT project, friendly_name, fetched_at FROM project_cache WHERE project_lower LIKE ? ESCAPE '\' AND `)
	args = append(args, fctx.pattern)
	b.WriteString(fctx.retClause)
	args = append(args, fctx.retArgs...)
	b.WriteString(fctx.projClause)
	args = append(args, fctx.projArgs...)
	appendTextFilterSQL(&b, &args, pred.project, "project_lower", "friendly_lower", -1)
	appendAnyFilterSQL(&b, &args, pred.any, "project_lower", "", "", "friendly_lower", fctx.skipAnyMustIdx)
	b.WriteString(` ORDER BY project_lower LIMIT ?`)
	args = append(args, fctx.probeLimit)

	return s.scanProjectHits(ctx, db, acc, b.String(), args, maxDiskSearchRows)
}

func (s *Store) queryFuzzyPredicateDatasets(ctx context.Context, db *sql.Conn, acc *searchAccumulator, fctx fuzzyPredicateCtx) error {
	filter := acc.filter
	pred := filter.pred
	if !filter.allowsKind(SearchKindDataset) || len(pred.leaf.must) > 0 {
		return nil
	}

	var b strings.Builder
	args := make([]any, 0, len(fctx.retArgs)+len(fctx.projArgs)+8)
	b.WriteString(`SELECT project, dataset, friendly_name, location, fetched_at FROM dataset_list_entry_cache WHERE dataset_lower LIKE ? ESCAPE '\'`)
	args = append(args, fctx.pattern)
	b.WriteString(publicDatasetsSQL)
	b.WriteString(` AND `)
	b.WriteString(fctx.retClause)
	args = append(args, fctx.retArgs...)
	b.WriteString(fctx.projClause)
	args = append(args, fctx.projArgs...)
	appendTextFilterSQL(&b, &args, pred.project, "project_lower", "", -1)
	appendTextFilterSQL(&b, &args, pred.dataset, "dataset_lower", "friendly_lower", -1)
	appendAnyFilterSQL(&b, &args, pred.any, "project_lower", "dataset_lower", "", "friendly_lower", fctx.skipAnyMustIdx)
	appendLabelFiltersSQL(&b, &args, pred.labels, labelKindDataset, "dataset_list_entry_cache.project_lower", "dataset_list_entry_cache.dataset_lower", "''", -1)
	appendTimeWindowSQL(&b, &args, pred.window, "creation_ns", "modified_ns")
	b.WriteString(` ORDER BY dataset_lower LIMIT ?`)
	args = append(args, fctx.probeLimit)

	return s.scanDatasetHits(ctx, db, acc, b.String(), args, maxDiskSearchRows)
}

func (s *Store) queryFuzzyPredicateTables(ctx context.Context, db *sql.Conn, acc *searchAccumulator, fctx fuzzyPredicateCtx, hasTableCache bool) error {
	filter := acc.filter
	if !filter.wantsTablesOrShards() {
		return nil
	}

	dpClause, dpArgs := fuzzyDatePrefixSQL(filter, acc.fuzzy.matcher, fctx.pattern)
	tables := [2]string{"table_list_entry_cache", "table_cache"}
	count := 1
	if hasTableCache {
		count = 2
	}
	for _, tbl := range tables[:count] {
		if err := s.queryFuzzyPredicateTableSource(ctx, db, acc, tbl, fctx, dpClause, dpArgs); err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) queryFuzzyPredicateTableSource(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	tbl string,
	fctx fuzzyPredicateCtx,
	dpClause string,
	dpArgs []any,
) error {
	filter := acc.filter
	pred := filter.pred
	if filter.collapseShards {
		var b strings.Builder
		args := make([]any, 0, len(fctx.retArgs)+len(fctx.projArgs)+12)
		b.WriteString(`SELECT project, dataset, shard_base_lower, SUBSTR(MAX(SUBSTR(table_name, -8) || table_name), 9), MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at) FROM `)
		b.WriteString(tbl)
		b.WriteString(` WHERE shard_base_lower != '' AND shard_base_lower LIKE ? ESCAPE '\' AND `)
		args = append(args, fctx.pattern)
		b.WriteString(fctx.retClause)
		args = append(args, fctx.retArgs...)
		b.WriteString(publicDatasetsSQL)
		b.WriteString(fctx.projClause)
		args = append(args, fctx.projArgs...)
		appendTableCommonFiltersSQL(&b, &args, pred, tbl, "shard_base_lower", "", "", "", -1, -1, fctx.skipLeafMustIdx, fctx.skipAnyMustIdx, -1, true)
		b.WriteString(` GROUP BY shard_base_lower, project_lower, dataset_lower ORDER BY shard_base_lower, project_lower, dataset_lower LIMIT ?`)
		args = append(args, fctx.probeLimit)
		if err := s.scanShardGroupHits(ctx, db, acc, filter, b.String(), args, maxDiskSearchRows); err != nil {
			return err
		}
		if !filter.allowsKind(SearchKindTable) {
			return nil
		}
	}

	var b strings.Builder
	args := make([]any, 0, len(fctx.retArgs)+len(fctx.projArgs)+len(dpArgs)+12)
	b.WriteString(`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at FROM `)
	b.WriteString(tbl)
	b.WriteString(` WHERE table_lower LIKE ? ESCAPE '\' AND `)
	args = append(args, fctx.pattern)
	b.WriteString(fctx.retClause)
	args = append(args, fctx.retArgs...)
	if filter.collapseShards {
		b.WriteString(` AND +shard_base_lower = ''`)
	}
	b.WriteString(publicDatasetsSQL)
	b.WriteString(fctx.projClause)
	args = append(args, fctx.projArgs...)
	appendTableCommonFiltersSQL(&b, &args, pred, tbl, "table_lower", "", "", "", -1, -1, fctx.skipLeafMustIdx, fctx.skipAnyMustIdx, -1, true)
	b.WriteString(dpClause)
	args = append(args, dpArgs...)
	b.WriteString(` ORDER BY project_lower, dataset_lower, table_lower LIMIT ?`)
	args = append(args, fctx.probeLimit)

	return s.scanPlainTableHits(ctx, db, acc, b.String(), args, maxDiskSearchRows)
}

func (s *Store) queryFuzzyPredicateObjectLists(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	fctx fuzzyPredicateCtx,
	cutoff int64,
	now time.Time,
	indexTTL time.Duration,
	hasObjectLists bool,
) error {
	filter := acc.filter
	pred := filter.pred
	if !hasObjectLists || pred.hasPosLabel {
		return nil
	}

	retP, cutoffsP := s.policy.projectRetentionPredicate("p.", now, indexTTL, cutoff)
	projP, projPArgs := projectFilterSQLCol(filter, "p.project_lower", false)
	for _, kind := range []SearchObjectKind{SearchKindRoutine, SearchKindModel} {
		if !filter.allowsKind(kind) {
			continue
		}
		var b strings.Builder
		args := make([]any, 0, len(cutoffsP)+len(projPArgs)+8)
		b.WriteString(`SELECT p.project, p.dataset, e.name, e.object_type, p.fetched_at FROM `)
		b.WriteString(objectListEntryTable(kind))
		b.WriteString(` e JOIN object_list_cache p ON p.id = e.list_id WHERE p.kind = ? AND p.dataset_lower NOT LIKE '\_%' ESCAPE '\' AND `)
		args = append(args, kind)
		b.WriteString(retP)
		args = append(args, cutoffsP...)
		b.WriteString(projP)
		args = append(args, projPArgs...)
		b.WriteString(` AND e.name_lower LIKE ? ESCAPE '\'`)
		args = append(args, fctx.pattern)
		appendTextFilterSQL(&b, &args, pred.project, "p.project_lower", "", -1)
		appendTextFilterSQL(&b, &args, pred.dataset, "p.dataset_lower", "", -1)
		appendTextFilterSQL(&b, &args, pred.leaf, "e.name_lower", "", fctx.skipLeafMustIdx)
		appendAnyFilterSQL(&b, &args, pred.any, "p.project_lower", "p.dataset_lower", "e.name_lower", "", fctx.skipAnyMustIdx)
		appendTimeWindowSQL(&b, &args, pred.window, "e.creation_ns", "e.modified_ns")
		b.WriteString(` ORDER BY e.name_lower, p.project_lower, p.dataset_lower LIMIT ?`)
		args = append(args, fctx.probeLimit)
		if _, err := s.scanObjectListHitsCount(ctx, db, acc, kind, b.String(), args, maxDiskSearchRows); err != nil {
			return err
		}
	}

	return nil
}
