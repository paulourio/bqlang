package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

// View SQL from INFORMATION_SCHEMA.VIEWS, read during RefreshObjectTimes for
// the views whose lineage may be stale.

const (
	// maxViewsPerRun caps the views one (project, location) reads per run,
	// oldest first; the rest come on the next run.
	maxViewsPerRun = 500
	// viewsPageSize keeps a page under defaultMaxResponseSize even when
	// every definition is at maxViewDefinitionBytes.
	viewsPageSize          = 50
	maxViewDefinitionBytes = 262_144
	viewsDatasetBatch      = 20
	// viewSQLMaxAge re-reads a view's SQL this long after it was last
	// read, even when the view's own time never moved: TABLE_STORAGE may
	// not report views at all.
	viewSQLMaxAge = 7 * 24 * time.Hour

	viewsRegionScope  = "info_schema_views_region"
	viewsDatasetScope = "info_schema_views_dataset"
)

// pendingView is a listed view whose lineage may be stale.
type pendingView struct {
	ref      TableRef
	modified int64
}

// viewsNeedingLineage returns the views of project's datasets whose own
// modification time is past the watermark (or at it and past the last view
// read, after a capped run), that have no lineage yet, or
// whose SQL was read before staleBefore; at most limit, oldest first. VIEWS
// has no modification column, so a view's own time, learned by the other
// times queries, says when its SQL may have
// changed.
func (c *diskCache) viewsNeedingLineage(
	project string, datasets []string, wm timesWatermark, staleBefore time.Time, limit int,
) ([]pendingView, error) {
	lowered := make([]string, len(datasets))
	for i, ds := range datasets {
		lowered[i] = strings.ToLower(ds)
	}

	dsJSON, err := json.Marshal(lowered)
	if err != nil {
		return nil, err
	}

	var (
		out     []pendingView
		readErr error
	)

	c.withExistingDB(func(ctx context.Context, db *sql.DB) {
		out, readErr = queryPendingViews(ctx, db, strings.ToLower(project), string(dsJSON), wm, staleBefore.UnixNano(), limit)
	})

	return out, readErr
}

func queryPendingViews(
	ctx context.Context, db *sql.DB, projLower, datasetsJSON string, wm timesWatermark, staleBefore int64, limit int,
) ([]pendingView, error) {
	// After a capped run, views tied at the watermark continue after the
	// last one read, in (modified_ns, dataset.view) order, so more views
	// than the cap sharing one time all come back over runs. Otherwise the
	// tie key sorts after every name and the tie branch never matches.
	tieKey := "\xff"
	if wm.capped && wm.lastKey != "" {
		tieKey = wm.lastKey
	}

	rows, err := db.QueryContext(ctx, `SELECT e.project, e.dataset, e.table_name, e.modified_ns
		   FROM table_list_entry_cache e
		   LEFT JOIN view_lineage_state s
		     ON s.view_project_lower = e.project_lower
		    AND s.view_dataset_lower = e.dataset_lower
		    AND s.view_table_lower = e.table_lower
		  WHERE e.project_lower = ?1 AND e.table_type = 'VIEW'
		    AND (e.modified_ns > ?2
		         OR (e.modified_ns = ?2 AND e.dataset_lower || '.' || e.table_lower > ?3)
		         OR s.view_table_lower IS NULL OR s.read_at < ?4)
		    AND e.dataset_lower IN (SELECT value FROM json_each(?5))
		  ORDER BY e.modified_ns ASC, e.dataset_lower || '.' || e.table_lower ASC
		  LIMIT ?6`, projLower, wm.ns, tieKey, staleBefore, datasetsJSON, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []pendingView
	for rows.Next() {
		var v pendingView
		if err := rows.Scan(&v.ref.Project, &v.ref.Dataset, &v.ref.Table, &v.modified); err != nil {
			return nil, err
		}
		out = append(out, v)
	}

	return out, rows.Err()
}

func viewKeys(views []pendingView) []string {
	out := make([]string, len(views))
	for i, v := range views {
		out[i] = v.ref.Dataset + "." + v.ref.Table
	}

	return out
}

const viewsSelect = " SELECT table_schema, table_name,\n" +
	"        IF(LENGTH(view_definition) <= %d, view_definition, NULL) AS view_definition,\n" +
	"        use_standard_sql\n"

// buildViewsSQL reads the definitions of the views named in @keys
// ("dataset.view") from the regional VIEWS view. Definitions past
// maxViewDefinitionBytes come back NULL.
func buildViewsSQL(projectID, location string) (string, error) {
	proj, loc, err := infoSchemaRegionTarget(projectID, location)
	if err != nil {
		return "", err
	}

	return fmt.Sprintf(viewsSelect+
		"   FROM `%s`.`region-%s`.INFORMATION_SCHEMA.VIEWS\n"+
		"  WHERE CONCAT(table_schema, '.', table_name) IN UNNEST(@keys)",
		maxViewDefinitionBytes, proj, loc), nil
}

// buildDatasetViewsSQL reads the same rows from the dataset-qualified VIEWS
// views of datasets.
func buildDatasetViewsSQL(projectID string, datasets []string) (string, error) {
	proj := strings.TrimSpace(projectID)
	if !isValidInfoSchemaProject(proj) {
		return "", fmt.Errorf("%w: invalid project id %q for INFORMATION_SCHEMA.VIEWS", ErrInvalidTableRef, projectID)
	}

	parts := make([]string, 0, len(datasets))
	for _, ds := range datasets {
		if !isValidInfoSchemaDataset(ds) {
			return "", fmt.Errorf("%w: invalid dataset id %q for INFORMATION_SCHEMA.VIEWS", ErrInvalidTableRef, ds)
		}
		if isTempDataset(ds) {
			continue
		}

		parts = append(parts, fmt.Sprintf(
			"\n         SELECT table_schema, table_name, view_definition, use_standard_sql\n"+
				"           FROM `%s`.`%s`.INFORMATION_SCHEMA.VIEWS", proj, ds))
	}

	if len(parts) == 0 {
		return "", fmt.Errorf("%w: no datasets for INFORMATION_SCHEMA.VIEWS", ErrInvalidTableRef)
	}

	return fmt.Sprintf(viewsSelect+
		"   FROM (%s\n        )\n"+
		"  WHERE CONCAT(table_schema, '.', table_name) IN UNNEST(@keys)",
		maxViewDefinitionBytes, strings.Join(parts, "\n         UNION ALL")), nil
}

// parseViewRows reads (dataset, view, definition, use_standard_sql) rows.
// A NULL definition (past the size cap) yields a view without lineage.
func parseViewRows(project string, rows []bqInfoSchemaRow) []viewDefinition {
	out := make([]viewDefinition, 0, len(rows))

	for i := range rows {
		f := &rows[i].F
		ref := TableRef{
			Project: project,
			Dataset: strings.TrimSpace(queryCellString(f[0].V)),
			Table:   strings.TrimSpace(queryCellString(f[1].V)),
		}
		if !ref.IsComplete() {
			continue
		}

		std := strings.EqualFold(strings.TrimSpace(queryCellString(f[3].V)), "YES")
		out = append(out, viewDefinition{ref: ref, query: queryCellString(f[2].V), standardSQL: std})
	}

	return out
}

// views refreshes the lineage of the pair's views whose SQL may have
// changed: from the regional VIEWS view, or, when BigQuery refuses it, from
// each dataset's VIEWS view in batches.
func (p *pairTimesRun) views(ctx context.Context) timesErrClass {
	idx := p.idx
	s := idx.store
	now := s.now()
	key := p.watermarkKey("views")
	scope := "INFORMATION_SCHEMA.VIEWS of " + p.t.project + " in " + p.t.location

	datasets := idx.liveColumnsDatasets(p.billing, p.t, now, viewsDatasetScope)
	if len(datasets) == 0 {
		return timesErrNone
	}

	// The view times come from this cache, not from a lagging view, so
	// the watermark needs no slack.
	pending, err := s.disk.viewsNeedingLineage(p.t.project, datasets, s.readWatermark(p.t.project, key),
		now.Add(-viewSQLMaxAge), s.objectTimes.viewsPerRunCap())
	if err != nil {
		return p.classify(ctx, scope, fmt.Errorf("%w: read views from cache.db: %w", ErrAPIError, err))
	}
	if len(pending) == 0 {
		return timesErrNone
	}

	class := timesErrRefusal
	if !idx.hasIndexMetaScope(viewsRegionScope, p.billing, p.t.project, p.t.location, now) {
		class = p.regionViews(ctx, scope, pending)
	}

	if class == timesErrRefusal {
		class = p.datasetViews(ctx, pending)
	}

	if class == timesErrNone {
		// pending is in (modified_ns, dataset.view) order: its last view
		// is where a capped run resumes.
		last := pending[len(pending)-1]
		capped := len(pending) >= s.objectTimes.viewsPerRunCap()
		lastKey := ""
		if capped {
			lastKey = strings.ToLower(last.ref.Dataset) + "." + strings.ToLower(last.ref.Table)
		}
		if last.modified > 0 || capped {
			s.writeWatermarkAfter(p.t.project, key, last.modified, capped, lastKey)
		}
	}

	return class
}

func (p *pairTimesRun) regionViews(ctx context.Context, scope string, pending []pendingView) timesErrClass {
	sqlText, err := buildViewsSQL(p.t.project, p.t.location)
	if err == nil {
		err = p.viewsQuery(ctx, scope, sqlText, viewKeys(pending))
	}

	if err == nil {
		return timesErrNone
	}

	class := p.classify(ctx, scope, err)
	if class == timesErrRefusal {
		p.idx.putIndexMetaScopeFor(viewsRegionScope, p.billing, p.t.project, p.t.location, err, p.idx.store.now(), storageRefusalTTL)
	}

	return class
}

func (p *pairTimesRun) datasetViews(ctx context.Context, pending []pendingView) timesErrClass {
	idx := p.idx
	byDataset := map[string][]pendingView{}

	var datasets []string
	for _, v := range pending {
		if _, ok := byDataset[v.ref.Dataset]; !ok {
			datasets = append(datasets, v.ref.Dataset)
		}
		byDataset[v.ref.Dataset] = append(byDataset[v.ref.Dataset], v)
	}

	var batches [][]string
	for batch := range slices.Chunk(datasets, p.idx.store.objectTimes.viewsBatchSize()) {
		batches = append(batches, batch)
	}

	rowsLeft := len(pending)

	var failScope string

	_, _, err := idx.runDatasetBatches(ctx, datasetBatchRun{
		batches:    batches,
		maxQueries: maxStorageDatasetQueries,
		rowsLeft:   &rowsLeft,
		run: func(batch []string, _ int) (int, bool, error) {
			failScope = fmt.Sprintf("INFORMATION_SCHEMA.VIEWS of %d datasets of %s in %s", len(batch), p.t.project, p.t.location)

			var views []pendingView
			for _, ds := range batch {
				views = append(views, byDataset[ds]...)
			}

			sqlText, err := buildDatasetViewsSQL(p.t.project, batch)
			if err != nil {
				return 0, false, err
			}

			// The views are bounded by maxViewsPerRun, so the row
			// budget is never what stops this loop.
			return 0, false, p.viewsQuery(ctx, failScope, sqlText, viewKeys(views))
		},
		splittable: isObjectTimesRefusal,
		onAlone: func(ds string, err error) {
			idx.store.logger.InfoContext(ctx, "object times: INFORMATION_SCHEMA.VIEWS refused for dataset; skipping it",
				slog.String("project", p.t.project), slog.String("dataset", ds), slog.Any("error", err))
			idx.putIndexMetaScope(viewsDatasetScope, p.billing, p.t.project, ds, err, idx.store.now())
		},
	})
	if err != nil {
		return p.classify(ctx, failScope, err)
	}

	return timesErrNone
}

// viewsQuery runs one VIEWS query for keys and stores the lineage of the
// views it returns.
func (p *pairTimesRun) viewsQuery(ctx context.Context, source, sqlText string, keys []string) error {
	idx := p.idx
	p.report(func(o *ObjectTimesRefresh) { o.ViewQueries++ })

	rows, _, err := idx.timesQuery(ctx, infoSchemaRowsQuery{
		billing:        p.billing,
		location:       strings.TrimSpace(p.t.location),
		source:         source,
		sql:            sqlText,
		maxBytesBilled: p.cfg.InfoSchemaMaxBytesBilled,
		labels:         p.cfg.InfoSchemaLabels,
		params:         []bqQueryParam{stringArrayQueryParam("keys", keys)},
		pageSize:       viewsPageSize,
	}, len(keys))
	if err != nil {
		return err
	}

	defs := parseViewRows(p.t.project, rows)
	changed := idx.store.disk.putViewLineage(defs, idx.store.now())
	p.report(func(o *ObjectTimesRefresh) { o.Views += len(defs) })
	p.changed(changed)

	return nil
}

// objectTimesChanged collects the tables whose times a run changed, so the
// views reading them are recomputed at its end. Past the cap it stops
// collecting and every view with lineage is recomputed instead.
type objectTimesChanged struct {
	refs     []TableRef
	overflow bool
}

const maxChangedTables = 4 * maxViewRecomputes

func (c *objectTimesChanged) add(refs []TableRef, limit int) {
	if c.overflow {
		return
	}

	if len(c.refs)+len(refs) > limit {
		c.overflow, c.refs = true, nil

		return
	}

	c.refs = append(c.refs, refs...)
}

// recompute recomputes the views that read changed tables, plus the views
// with lineage that have no derived time yet.
func (c *objectTimesChanged) recompute(disk *diskCache, now time.Time) {
	limit := disk.viewLimits.recomputesCap()
	if c.overflow {
		disk.recomputeViewTimes(nil, extraViewsAll, limit, now)

		return
	}

	disk.recomputeViewTimes(c.refs, extraViewsStale, limit, now)
}

func tableRowRefs(project string, rows []tableTimeRow) []TableRef {
	out := make([]TableRef, len(rows))
	for i, r := range rows {
		out[i] = TableRef{Project: project, Dataset: r.dataset, Table: r.table}
	}

	return out
}

func copyRowRefs(rows []copyTimeRow) []TableRef {
	out := make([]TableRef, len(rows))
	for i, r := range rows {
		out[i] = r.ref
	}

	return out
}
