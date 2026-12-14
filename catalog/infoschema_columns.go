package catalog

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// Regional INFORMATION_SCHEMA.COLUMNS loading. With IndexConfig.UseInformationSchema
// on, the store reads the partitioning and clustering columns of every table in
// a (project, location) with one query, keeps them per (project, location), and
// ranks them above the external snapshot: the regional view is current, the
// snapshot a day old. Both feed the same overlay (externalOverlayLocked).
//
// The regional view needs bigquery.tables.list and bigquery.tables.get on the
// whole project, which most callers lack, and BigQuery also refuses it to a
// project owner in some projects. When it is denied, the same columns come
// from the dataset-qualified views of the project's datasets in that location,
// several datasets per query (loadDatasetColumns).

const (
	// liveColumnsKeyPrefix starts the cache.db source keys of regional
	// COLUMNS results, keeping them apart from external snapshot keys,
	// which start with a project ID.
	liveColumnsKeyPrefix   = "\x01columns\x00"
	liveColumnsEvictTarget = "external_metadata_state#columns"
	// maxLiveColumnsTables caps the tables held across every (project,
	// location) in memory; the oldest results are dropped past it.
	maxLiveColumnsTables   = 200_000
	infoSchemaColumnsScope = "info_schema_columns"
	// infoSchemaColumnsRegionScope marks a (project, location) whose regional
	// view was denied, so later loads go to the dataset views directly;
	// infoSchemaColumnsDatasetScope marks a dataset whose view was denied.
	infoSchemaColumnsRegionScope  = "info_schema_columns_region"
	infoSchemaColumnsDatasetScope = "info_schema_columns_dataset"
	// columnsDatasetBatch is how many dataset views one fallback query reads;
	// maxColumnsDatasetQueries caps the queries one (project, location)
	// fallback runs, splits of denied batches included.
	columnsDatasetBatch      = 20
	maxColumnsDatasetQueries = 64
	maxInfoSchemaDatasetLen  = 1024
)

type liveColumnsGroup struct {
	key       string
	project   string
	location  string
	fetchedAt time.Time
	truncated bool
	layouts   map[string]ExternalTableLayout
}

type liveColumnsState struct {
	enabled   atomic.Bool
	maxTables int // fixed after NewStore
	// datasetBatch and maxDatasetQueries override columnsDatasetBatch and
	// maxColumnsDatasetQueries in tests; fixed after NewStore.
	datasetBatch      int
	maxDatasetQueries int

	// Protected by Store.mu.
	groups      map[string]*liveColumnsGroup // by liveColumnsKey
	byProject   map[string][]string          // lowercase project -> group keys
	tables      int
	warmStarted bool
}

func liveColumnsKey(project, location string) string {
	return liveColumnsKeyPrefix + strings.ToLower(strings.TrimSpace(project)) + "\x00" + strings.ToLower(strings.TrimSpace(location))
}

func parseLiveColumnsKey(key string) (project, location string, ok bool) {
	rest, found := strings.CutPrefix(key, liveColumnsKeyPrefix)
	if !found {
		return "", "", false
	}

	project, location, ok = strings.Cut(rest, "\x00")

	return project, location, ok && project != "" && location != ""
}

// infoSchemaRegionTarget validates a project and location for a regional
// INFORMATION_SCHEMA view and returns the location without a "region-"
// prefix, lowercased.
func infoSchemaRegionTarget(projectID, location string) (proj, loc string, err error) {
	proj = strings.TrimSpace(projectID)
	loc = strings.TrimSpace(location)
	if len(loc) > len("region-") && strings.EqualFold(loc[:len("region-")], "region-") {
		loc = loc[len("region-"):]
	}

	if !isValidInfoSchemaProject(proj) {
		return "", "", fmt.Errorf("%w: invalid project id %q for INFORMATION_SCHEMA", ErrInvalidTableRef, projectID)
	}

	if !isValidInfoSchemaRegion(loc) {
		return "", "", fmt.Errorf("%w: invalid location %q for INFORMATION_SCHEMA", ErrInvalidTableRef, location)
	}

	return proj, strings.ToLower(loc), nil
}

// buildInfoSchemaColumnsSQL reads the partitioning and clustering columns of
// every table in one project and location, in the column order
// runColumnsLayoutQuery expects.
func buildInfoSchemaColumnsSQL(projectID, location string, maxRows int) (string, error) {
	proj, loc, err := infoSchemaRegionTarget(projectID, location)
	if err != nil {
		return "", err
	}

	return fmt.Sprintf(
		" SELECT table_catalog, table_schema, table_name, column_name,\n"+
			"        is_partitioning_column, clustering_ordinal_position\n"+
			"   FROM `%s`.`region-%s`.INFORMATION_SCHEMA.COLUMNS\n"+
			"  WHERE NOT STARTS_WITH(table_schema, '_')\n"+
			"    AND (is_partitioning_column = 'YES' OR clustering_ordinal_position IS NOT NULL)\n"+
			"  LIMIT %d",
		proj,
		loc,
		clampInfoSchemaCap(maxRows, defaultInfoSchemaMaxTotalRows, maxAllowedInfoSchemaTotalRows),
	), nil
}

// isValidInfoSchemaDataset accepts BigQuery dataset IDs: letters, digits and
// underscores.
func isValidInfoSchemaDataset(dataset string) bool {
	if dataset == "" || len(dataset) > maxInfoSchemaDatasetLen {
		return false
	}

	for _, r := range dataset {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isAlphaNum && r != '_' {
			return false
		}
	}

	return true
}

// buildInfoSchemaDatasetColumnsSQL reads the same columns as
// buildInfoSchemaColumnsSQL from the dataset-qualified views of datasets, all
// in one project and location.
func buildInfoSchemaDatasetColumnsSQL(projectID string, datasets []string, maxRows int) (string, error) {
	proj := strings.TrimSpace(projectID)
	if !isValidInfoSchemaProject(proj) {
		return "", fmt.Errorf("%w: invalid project id %q for INFORMATION_SCHEMA", ErrInvalidTableRef, projectID)
	}

	if len(datasets) == 0 {
		return "", fmt.Errorf("%w: no datasets for INFORMATION_SCHEMA.COLUMNS", ErrInvalidTableRef)
	}

	var (
		b     strings.Builder
		added int
	)
	b.WriteString(" SELECT table_catalog, table_schema, table_name, column_name,\n" +
		"        is_partitioning_column, clustering_ordinal_position\n" +
		"   FROM (")

	for _, ds := range datasets {
		if !isValidInfoSchemaDataset(ds) {
			return "", fmt.Errorf("%w: invalid dataset id %q for INFORMATION_SCHEMA", ErrInvalidTableRef, ds)
		}
		if isTempDataset(ds) {
			continue
		}

		if added > 0 {
			b.WriteString("\n         UNION ALL")
		}
		added++

		fmt.Fprintf(&b, "\n         SELECT table_catalog, table_schema, table_name, column_name,\n"+
			"                is_partitioning_column, clustering_ordinal_position\n"+
			"           FROM `%s`.`%s`.INFORMATION_SCHEMA.COLUMNS", proj, ds)
	}

	if added == 0 {
		return "", fmt.Errorf("%w: no persistent datasets for INFORMATION_SCHEMA.COLUMNS", ErrInvalidTableRef)
	}

	fmt.Fprintf(&b, "\n        )\n"+
		"  WHERE NOT STARTS_WITH(table_schema, '_')\n"+
		"    AND (is_partitioning_column = 'YES' OR clustering_ordinal_position IS NOT NULL)\n"+
		"  LIMIT %d",
		clampInfoSchemaCap(maxRows, defaultInfoSchemaMaxTotalRows, maxAllowedInfoSchemaTotalRows))

	return b.String(), nil
}

type infoSchemaColumnsRequest struct {
	BillingProject string
	TargetProject  string
	Location       string
	// Datasets, when set, selects their dataset-qualified views instead of
	// the regional view.
	Datasets       []string
	MaxRows        int
	MaxTables      int
	MaxBytesBilled int64
	Labels         map[string]string
}

func (c *RestClient) queryInfoSchemaColumns(
	ctx context.Context,
	req infoSchemaColumnsRequest,
) (externalColumnsMetadataResult, error) {
	billing := strings.TrimSpace(req.BillingProject)
	if billing == "" {
		return externalColumnsMetadataResult{}, fmt.Errorf("%w: billing project is required", ErrInvalidTableRef)
	}

	maxRows := clampInfoSchemaCap(req.MaxRows, defaultInfoSchemaMaxTotalRows, maxAllowedInfoSchemaTotalRows)

	source := req.TargetProject + " region-" + strings.ToLower(strings.TrimSpace(req.Location)) + " INFORMATION_SCHEMA.COLUMNS"
	sqlText, err := buildInfoSchemaColumnsSQL(req.TargetProject, req.Location, maxRows)
	if len(req.Datasets) > 0 {
		source = fmt.Sprintf("%s INFORMATION_SCHEMA.COLUMNS of %d datasets", req.TargetProject, len(req.Datasets))
		sqlText, err = buildInfoSchemaDatasetColumnsSQL(req.TargetProject, req.Datasets, maxRows)
	}
	if err != nil {
		return externalColumnsMetadataResult{}, err
	}

	maxBytes := req.MaxBytesBilled
	if maxBytes <= 0 {
		maxBytes = defaultInfoSchemaMaxBytesBilled
	}

	maxTables := req.MaxTables
	if maxTables <= 0 {
		maxTables = maxLiveColumnsTables
	}

	return c.runColumnsLayoutQuery(ctx, columnsLayoutQuery{
		billing:        billing,
		sql:            sqlText,
		location:       strings.TrimSpace(req.Location),
		source:         source,
		maxRows:        maxRows,
		maxTables:      maxTables,
		maxBytesBilled: maxBytes,
		labels:         req.Labels,
	})
}

// layoutSourcesConfigured reports whether any INFORMATION_SCHEMA.COLUMNS
// source, the external snapshot or the regional views, may hold layouts.
func (s *Store) layoutSourcesConfigured() bool {
	return s.extMeta.configured || s.liveCols.enabled.Load()
}

func (s *Store) liveColumnsMaxTables() int {
	if s.liveCols.maxTables > 0 {
		return s.liveCols.maxTables
	}

	return maxLiveColumnsTables
}

// syncLiveColumns follows cfg.UseInformationSchema: turning it on loads
// the regional COLUMNS results cache.db still holds, once per Store.
func (s *Store) syncLiveColumns(cfg IndexConfig) {
	on := cfg.UseInformationSchema
	if s.liveCols.enabled.Swap(on) == on {
		return
	}

	s.mu.Lock()
	s.extMeta.checked = nil
	startWarm := on && !s.liveCols.warmStarted && !s.closed && s.disk != nil
	if startWarm {
		s.liveCols.warmStarted = true
	}
	hasLayouts := s.liveCols.tables > 0
	s.mu.Unlock()

	if startWarm {
		s.wg.Go(s.warmLoadLiveColumns)

		return
	}

	if on && hasLayouts {
		s.reconcileCachedViewsWithExternalMeta()
	}
}

func (s *Store) warmLoadLiveColumns() {
	now := s.now()
	ttl := s.externalMetaTTL()
	maxTables := s.liveColumnsMaxTables()
	loaded := 0

	for _, key := range s.disk.listLiveColumnsKeys(now, ttl) {
		if s.ctx.Err() != nil {
			return
		}

		project, location, ok := parseLiveColumnsKey(key)
		if !ok {
			continue
		}

		effTTL := ttl
		if s.policy.baseTTL <= 0 {
			projTTL := s.policy.ttlForProject(project)
			if projTTL <= 0 {
				continue
			}
			effTTL = max(ttl, projTTL)
		}

		layouts, fetchedAt, truncated, found := s.disk.getExternalMetadata(key, now, effTTL, maxTables)
		if !found || s.isStaleFetch(fetchedAt) {
			continue
		}

		s.mu.Lock()
		// A fresher result from the indexer wins over the disk copy.
		if cur, exists := s.liveCols.groups[key]; !exists || cur.fetchedAt.Before(fetchedAt) {
			s.commitLiveColumnsGroupLocked(project, location, layouts, fetchedAt, truncated)
			loaded++
		}
		s.mu.Unlock()
	}

	if loaded > 0 {
		s.reconcileCachedViewsWithExternalMeta()
	}
}

// storeLiveColumnsGroup records one (project, location) result, persists it,
// and applies it to the tables and views in memory.
func (s *Store) storeLiveColumnsGroup(
	project, location string,
	res externalColumnsMetadataResult,
	fetchedAt time.Time,
) {
	layouts := filterPersistentLayouts(res.Layouts)
	if s.disk != nil && s.policy.ttlForProject(project) > 0 {
		s.disk.putExternalMetadata(liveColumnsKey(project, location), layouts, fetchedAt, res.Truncated, s.liveColumnsMaxTables())
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return
	}
	s.commitLiveColumnsGroupLocked(project, location, layouts, fetchedAt, res.Truncated)
	s.mu.Unlock()

	s.reconcileCachedViewsWithExternalMeta()
}

func filterPersistentLayouts(layouts map[string]ExternalTableLayout) map[string]ExternalTableLayout {
	if len(layouts) == 0 {
		return layouts
	}

	var hasTemp bool
	for _, layout := range layouts {
		if isTempDataset(layout.Ref.Dataset) {
			hasTemp = true

			break
		}
	}
	if !hasTemp {
		return layouts
	}

	filtered := make(map[string]ExternalTableLayout, len(layouts))
	for k, layout := range layouts {
		if !isTempDataset(layout.Ref.Dataset) {
			filtered[k] = layout
		}
	}

	return filtered
}

func (s *Store) commitLiveColumnsGroupLocked(
	project, location string,
	layouts map[string]ExternalTableLayout,
	fetchedAt time.Time,
	truncated bool,
) {
	st := &s.liveCols
	if st.groups == nil {
		st.groups = make(map[string]*liveColumnsGroup)
		st.byProject = make(map[string][]string)
	}

	key := liveColumnsKey(project, location)
	projLower := strings.ToLower(strings.TrimSpace(project))

	if old, exists := st.groups[key]; exists {
		st.tables -= len(old.layouts)
	} else {
		st.byProject[projLower] = append(st.byProject[projLower], key)
	}

	st.groups[key] = &liveColumnsGroup{
		key:       key,
		project:   project,
		location:  location,
		fetchedAt: fetchedAt,
		truncated: truncated,
		layouts:   layouts,
	}
	st.tables += len(layouts)
	s.evictLiveColumnsLocked(key)

	// New layouts may resolve views checked against the previous ones.
	s.extMeta.checked = nil
}

// evictLiveColumnsLocked drops the oldest (project, location) results, other
// than keep, until the tables held fit under the cap.
func (s *Store) evictLiveColumnsLocked(keep string) {
	st := &s.liveCols
	limit := s.liveColumnsMaxTables()

	for st.tables > limit && len(st.groups) > 1 {
		var oldest *liveColumnsGroup
		for _, g := range st.groups {
			if g.key != keep && (oldest == nil || g.fetchedAt.Before(oldest.fetchedAt)) {
				oldest = g
			}
		}

		if oldest == nil {
			return
		}

		s.logger.Warn("INFORMATION_SCHEMA.COLUMNS table cap reached; dropping the oldest region's partition columns",
			slog.String("project", oldest.project),
			slog.String("location", oldest.location),
			slog.Int("max_tables", limit))
		s.removeLiveColumnsGroupLocked(oldest)
	}
}

func (s *Store) removeLiveColumnsGroupLocked(g *liveColumnsGroup) {
	st := &s.liveCols
	st.tables -= len(g.layouts)
	delete(st.groups, g.key)

	projLower := strings.ToLower(strings.TrimSpace(g.project))
	keys := slices.DeleteFunc(st.byProject[projLower], func(k string) bool { return k == g.key })
	if len(keys) == 0 {
		delete(st.byProject, projLower)
	} else {
		st.byProject[projLower] = keys
	}
}

func (s *Store) lookupLiveLayoutLocked(ref TableRef) (ExternalTableLayout, bool) {
	if !s.liveCols.enabled.Load() || s.liveCols.tables == 0 {
		return ExternalTableLayout{}, false
	}

	tableKey := ref.NormalizedKey()
	for _, key := range s.liveCols.byProject[strings.ToLower(ref.Project)] {
		if layout, ok := s.liveCols.groups[key].layouts[tableKey]; ok {
			return layout, true
		}
	}

	return ExternalTableLayout{}, false
}

// liveColumnsFreshLocked reports whether the (project, location) result in
// memory is younger than the TTL and the last RefreshAll.
func (s *Store) liveColumnsFreshLocked(key string, now time.Time, ttl time.Duration) bool {
	g, ok := s.liveCols.groups[key]

	return ok && !isCacheExpired(now, g.fetchedAt.UnixNano(), ttl) && !s.isStaleFetch(g.fetchedAt)
}

// liveColumnsTarget is one (project, location) for a regional COLUMNS query.
type liveColumnsTarget struct {
	project  string
	location string
}

// liveColumnsTargets lists the (project, location) pairs the regional COLUMNS
// queries cover: each project with cfg.InfoSchemaLocations, or, when that is
// empty, with the locations of its known datasets.
func (idx *catalogIndexer) liveColumnsTargets(cfg IndexConfig, projects []string) []liveColumnsTarget {
	var out []liveColumnsTarget

	seen := make(map[string]struct{})
	add := func(project, location string) {
		location = strings.TrimSpace(location)
		if project == "" || location == "" {
			return
		}

		key := liveColumnsKey(project, location)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, liveColumnsTarget{project: project, location: location})
	}

	for _, proj := range projects {
		if len(cfg.InfoSchemaLocations) > 0 {
			for _, loc := range cfg.InfoSchemaLocations {
				add(proj, loc)
			}

			continue
		}

		idx.collectProjectDatasetsForStage3(proj, func(ds DatasetSummary) {
			if datasetMatchesIndexScope(ds, "") {
				add(proj, ds.Location)
			}
		})
	}

	return out
}

func (idx *catalogIndexer) isLiveColumnsTombstoned(billingProject string, t liveColumnsTarget, now time.Time) bool {
	return idx.hasIndexMetaScope(infoSchemaColumnsScope, billingProject, t.project, t.location, now)
}

// runStageColumnsInfoSchema loads the regional COLUMNS result of every target
// whose result is missing, older than the cache TTL, or older than the last
// RefreshAll. It returns whether it queried BigQuery and false when the cycle
// must stop.
func (idx *catalogIndexer) runStageColumnsInfoSchema(
	ctx context.Context,
	cfg IndexConfig,
	activeProjects []string,
) (didWork, ok bool) {
	if !cfg.UseInformationSchema {
		return false, true
	}

	billing := idx.infoSchemaBillingProject(cfg)
	if billing == "" {
		return false, true
	}

	s := idx.store
	ttl := s.externalMetaTTL()

	for _, t := range idx.liveColumnsTargets(cfg, activeProjects) {
		now := s.now()

		s.mu.RLock()
		fresh := s.liveColumnsFreshLocked(liveColumnsKey(t.project, t.location), now, ttl)
		s.mu.RUnlock()

		if fresh || idx.isLiveColumnsTombstoned(billing, t, now) {
			continue
		}

		if !idx.canContinue(ctx) {
			return didWork, false
		}

		if !didWork {
			idx.setState(true, true, "columns")
		}

		queried, stageOK := idx.loadLiveColumns(ctx, cfg, billing, t)
		didWork = didWork || queried
		if !stageOK {
			return didWork, false
		}
	}

	return didWork, true
}

// loadLiveColumns loads the COLUMNS result of one (project, location) and
// stores it: from the regional view, or, when BigQuery denies that view, from
// the dataset views (loadDatasetColumns). A VPC Service Controls or
// billing-limit failure tombstones the target for infoSchemaTombstoneTTL. It
// returns false when the caller must stop (cancellation or rate limiting).
func (idx *catalogIndexer) loadLiveColumns(
	ctx context.Context,
	cfg IndexConfig,
	billing string,
	t liveColumnsTarget,
) (queried, ok bool) {
	s := idx.store
	fetchStarted := s.fetchStartTime()
	req := infoSchemaColumnsRequest{
		BillingProject: billing,
		TargetProject:  t.project,
		Location:       t.location,
		MaxRows:        cfg.InfoSchemaMaxTotalRows,
		MaxTables:      s.liveColumnsMaxTables(),
		MaxBytesBilled: cfg.InfoSchemaMaxBytesBilled,
		Labels:         cfg.InfoSchemaLabels,
	}

	var (
		res externalColumnsMetadataResult
		err error
	)

	regionDenied := idx.hasIndexMetaScope(infoSchemaColumnsRegionScope, billing, t.project, t.location, s.now())
	if !regionDenied {
		if waitErr := idx.limiter.wait(ctx); waitErr != nil {
			return false, false
		}

		queried = true
		res, err = s.rest.queryInfoSchemaColumns(ctx, req)
		if isAccessDenied(err) {
			s.logger.InfoContext(ctx, "regional INFORMATION_SCHEMA.COLUMNS denied; reading each dataset's view",
				slog.String("project", t.project),
				slog.String("location", t.location),
				slog.Any("error", err))
			idx.putIndexMetaScope(infoSchemaColumnsRegionScope, billing, t.project, t.location, err, s.now())

			regionDenied = true
		}
	}

	if regionDenied {
		var more bool

		res, more, err = idx.loadDatasetColumns(ctx, req, t)
		queried = queried || more
	}

	if err != nil {
		if ctx.Err() != nil {
			return queried, false
		}

		return queried, idx.handleLiveColumnsError(billing, t, err, s.now())
	}

	idx.recordSuccess()
	s.storeLiveColumnsGroup(t.project, t.location, res, fetchStarted)

	return queried, true
}

// liveColumnsDatasets lists the datasets of t's project in t's location,
// sorted, without hidden datasets or ones tombstoned under tombstoneScope.
func (idx *catalogIndexer) liveColumnsDatasets(billing string, t liveColumnsTarget, now time.Time, tombstoneScope string) []string {
	_, loc, err := infoSchemaRegionTarget(t.project, t.location)
	if err != nil {
		return nil
	}

	seen := make(map[string]struct{})
	var out []string

	idx.collectProjectDatasetsForStage3(t.project, func(ds DatasetSummary) {
		_, dsLoc, locErr := infoSchemaRegionTarget(t.project, ds.Location)
		if locErr != nil || dsLoc != loc || !datasetMatchesIndexScope(ds, "") || !isValidInfoSchemaDataset(ds.Ref.Dataset) {
			return
		}

		if _, dup := seen[ds.Ref.Dataset]; dup {
			return
		}
		seen[ds.Ref.Dataset] = struct{}{}

		if !idx.hasIndexMetaScope(tombstoneScope, billing, t.project, ds.Ref.Dataset, now) {
			out = append(out, ds.Ref.Dataset)
		}
	})

	slices.Sort(out)

	return out
}

// loadDatasetColumns reads the COLUMNS views of t's datasets, a batch of
// datasets per query. A batch BigQuery denies, or reports a dataset of as
// missing, is split in half until that dataset is alone; it is then
// tombstoned and skipped. At most maxColumnsDatasetQueries queries and
// req.MaxRows rows are read; past either the result is marked truncated.
func (idx *catalogIndexer) loadDatasetColumns(
	ctx context.Context,
	req infoSchemaColumnsRequest,
	t liveColumnsTarget,
) (out externalColumnsMetadataResult, queried bool, err error) {
	s := idx.store
	batchSize := cmp.Or(s.liveCols.datasetBatch, columnsDatasetBatch)
	maxQueries := cmp.Or(s.liveCols.maxDatasetQueries, maxColumnsDatasetQueries)
	rowsLeft := clampInfoSchemaCap(req.MaxRows, defaultInfoSchemaMaxTotalRows, maxAllowedInfoSchemaTotalRows)

	var batches [][]string
	for batch := range slices.Chunk(idx.liveColumnsDatasets(req.BillingProject, t, s.now(), infoSchemaColumnsDatasetScope), batchSize) {
		batches = append(batches, batch)
	}

	out.Layouts = make(map[string]ExternalTableLayout)

	queried, capped, err := idx.runDatasetBatches(ctx, datasetBatchRun{
		batches:    batches,
		maxQueries: maxQueries,
		rowsLeft:   &rowsLeft,
		run: func(batch []string, rowsLeft int) (int, bool, error) {
			batchReq := req
			batchReq.Datasets = batch
			batchReq.MaxRows = rowsLeft

			res, qErr := s.rest.queryInfoSchemaColumns(ctx, batchReq)
			if qErr != nil {
				return 0, false, qErr
			}

			out.RowsRead += res.RowsRead
			out.PagesRead += res.PagesRead
			out.Truncated = out.Truncated || res.Truncated
			for key, layout := range res.Layouts {
				if len(out.Layouts) >= req.MaxTables {
					out.Truncated = true

					break
				}
				out.Layouts[key] = layout
			}

			return res.RowsRead, false, nil
		},
		splittable: isDatasetColumnsDenial,
		onAlone: func(ds string, err error) {
			s.logger.InfoContext(ctx, "INFORMATION_SCHEMA.COLUMNS denied for dataset; skipping it",
				slog.String("project", t.project),
				slog.String("dataset", ds),
				slog.Any("error", err))
			idx.putIndexMetaScope(infoSchemaColumnsDatasetScope, req.BillingProject, t.project, ds, err, s.now())
		},
	})
	if capped {
		out.Truncated = true
		s.logger.WarnContext(ctx, "INFORMATION_SCHEMA.COLUMNS dataset fallback stopped at its cap",
			slog.String("project", t.project),
			slog.String("location", t.location),
			slog.Int("max_queries", maxQueries))
	}

	return out, queried, err
}

// datasetBatchRun is one run of runDatasetBatches.
type datasetBatchRun struct {
	batches    [][]string
	maxQueries int
	// rowsLeft is the row budget; run's row count is taken from it.
	rowsLeft *int
	// A query with a continuation cursor can stop mid-batch even when
	// its page limit leaves rows in the overall budget.
	run func(batch []string, rowsLeft int) (rows int, capped bool, err error)
	// splittable reports an error caused by one dataset of the batch.
	splittable func(error) bool
	// onAlone handles a single dataset whose query failed with a
	// splittable error.
	onAlone func(dataset string, err error)
}

// runDatasetBatches queries batches of datasets in order, one query at a
// time through the index limiter. A batch that fails with a splittable error
// is split in half until the failing dataset is alone, which onAlone then
// handles. It stops at r.maxQueries queries or when the row budget runs
// out (capped), and at the first other error, which it returns.
func (idx *catalogIndexer) runDatasetBatches(ctx context.Context, r datasetBatchRun) (queried, capped bool, err error) {
	queue := r.batches
	queries := 0

	for len(queue) > 0 {
		if queries >= r.maxQueries || *r.rowsLeft <= 0 {
			return queries > 0, true, nil
		}

		batch := queue[0]
		queue = queue[1:]

		if err := idx.limiter.wait(ctx); err != nil {
			return queries > 0, false, err
		}

		queries++
		rows, partial, err := r.run(batch, *r.rowsLeft)

		switch {
		case err == nil:
			*r.rowsLeft -= rows
			if partial {
				return true, true, nil
			}

		case !r.splittable(err):
			return true, false, err

		case len(batch) > 1:
			mid := len(batch) / 2
			queue = append([][]string{batch[:mid], batch[mid:]}, queue...)

		default:
			r.onAlone(batch[0], err)
		}
	}

	return queries > 0, false, nil
}

// isDatasetColumnsDenial reports whether err fails a dataset-view batch because
// of one dataset in it: access denied, or a dataset deleted since it was
// listed.
func isDatasetColumnsDenial(err error) bool {
	if isAccessDenied(err) || errors.Is(err, ErrTableNotFound) {
		return true
	}

	return errors.Is(err, ErrAPIError) && strings.Contains(strings.ToLower(err.Error()), "notfound")
}

// isAccessDenied reports a permission denial (HTTP 403, an accessDenied
// job error, or VPC Service Controls). Credentials that failed (HTTP 401,
// or no token) say nothing about one view and are not denials.
func isAccessDenied(err error) bool {
	return errors.Is(err, errAccessDenied) || errors.Is(err, ErrVPCServiceControls)
}

// index_meta folds keys to lowercase. Encode dataset names reversibly and
// use a prefix outside the dataset alphabet to avoid old folded entries.
func exactDatasetKey(dataset string) string {
	return "#" + hex.EncodeToString([]byte(dataset))
}

func indexScopeKey(scope, key string) string {
	switch scope {
	case infoSchemaColumnsDatasetScope, storageDatasetScope, viewsDatasetScope:
		return exactDatasetKey(key)
	default:
		return key
	}
}

// hasIndexMetaScope reports whether index_meta holds an unexpired row for
// (scope, billing, project, key), such as a tombstone.
func (idx *catalogIndexer) hasIndexMetaScope(scope, billing, project, key string, now time.Time) bool {
	if idx.store.disk == nil {
		return false
	}

	row, ok := idx.store.disk.getIndexMeta(scope, billing, project, indexScopeKey(scope, key))

	return ok && row.ExpiresAt > now.UnixNano()
}

// putIndexMetaScope tombstones (scope, billing, project, key) for a day,
// recording err as the reason.
func (idx *catalogIndexer) putIndexMetaScope(scope, billing, project, key string, err error, now time.Time) {
	if idx.store.disk == nil {
		return
	}

	idx.store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:    scope,
		BillingLower: strings.ToLower(billing),
		ProjectLower: strings.ToLower(project),
		DatasetLower: indexScopeKey(scope, key),
		Status:       "forbidden",
		Reason:       err.Error(),
		FetchedAt:    now.UnixNano(),
		ExpiresAt:    now.Add(infoSchemaTombstoneTTL).UnixNano(),
	}, now)
}

func (idx *catalogIndexer) handleLiveColumnsError(billing string, t liveColumnsTarget, err error, now time.Time) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}

	scope := "INFORMATION_SCHEMA.COLUMNS of " + t.project + " in " + t.location

	if errors.Is(err, ErrRateLimited) {
		idx.recordRateLimit(scope, err)

		return false
	}

	idx.recordError(scope, err)

	tombstone := isAccessDenied(err) ||
		errors.Is(err, errQueryLimitExceeded) ||
		errors.Is(err, ErrInvalidTableRef)

	if tombstone {
		idx.putIndexMetaScope(infoSchemaColumnsScope, billing, t.project, t.location, err, now)
	}

	return true
}
