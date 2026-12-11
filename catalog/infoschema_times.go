package catalog

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// Object times from INFORMATION_SCHEMA.
//
// RefreshObjectTimes reads dataset times from the regional SCHEMATA view and
// table modification times from the regional TABLE_STORAGE view, or, where
// BigQuery refuses TABLE_STORAGE, from each dataset's __TABLES__. It runs only
// when called (bqui calls it when Telescope opens), never from the background
// index, and at most once per (project, location) per objectTimesTTL. Each
// query reads only rows newer than a watermark: the newest row time the last
// run received, minus objectTimesWatermarkSlack. Rows come oldest first, so a
// run cut by a cap resumes where it stopped.

const (
	// objectTimesTTL is how long a (project, location) stays fresh after a
	// run. It is a constant on purpose: no setting and no RefreshAll can make
	// the billed queries run more often.
	objectTimesTTL = 24 * time.Hour
	// objectTimesWatermarkSlack re-reads rows just older than the watermark:
	// TABLE_STORAGE trails writes by minutes, and rows tied at a cap
	// boundary would otherwise be skipped.
	objectTimesWatermarkSlack = time.Hour
	// objectTimesWatermarkTTL keeps a watermark between daily runs; a
	// pruned watermark makes the next run a full (capped) read.
	objectTimesWatermarkTTL = 30 * 24 * time.Hour
	// storageRefusalTTL remembers a TABLE_STORAGE refusal: the view is
	// tried again only after RefreshInformationSchema or this long.
	storageRefusalTTL = 30 * 24 * time.Hour

	maxObjectTimesPairs      = 64
	storageDatasetBatch      = 20
	maxStorageDatasetQueries = 64

	objectTimesScope          = "info_schema_times"
	objectTimesWatermarkScope = "info_schema_watermark"
	schemataRefusalScope      = "info_schema_schemata"
	storageRegionScope        = "info_schema_storage_region"
	storageDatasetScope       = "info_schema_storage_dataset"
)

// ErrObjectTimesUnavailable is returned by RefreshObjectTimes when the store
// cannot run its queries; the wrapped text names the missing prerequisite.
var ErrObjectTimesUnavailable = errors.New("catalog: object times unavailable")

// ObjectTimesRequest selects the (project, location) pairs RefreshObjectTimes
// covers. Empty Projects means the index's active projects; empty Locations
// means IndexConfig.InfoSchemaLocations or, when that is empty, the
// locations of each project's known datasets.
type ObjectTimesRequest struct {
	Projects  []string
	Locations []string
}

// ObjectTimesRefresh reports one RefreshObjectTimes call. Calls that join a
// run already going get that run's report.
type ObjectTimesRefresh struct {
	Pairs   int  // pairs covered, after the pair cap
	Fresh   int  // pairs skipped: refreshed within the last day
	Queried int  // pairs that ran queries
	Queries int  // SCHEMATA, TABLE_STORAGE and __TABLES__ queries sent
	Rows    int  // rows received, all newer than their watermark
	Failed  int  // pairs left due by an error that is not a refusal
	Capped  bool // the pair cap or a row, page or query cap cut the run
}

// objectTimesState coalesces RefreshObjectTimes calls: one run at a time per
// Store.
type objectTimesState struct {
	mu     sync.Mutex
	run    *objectTimesRun
	status ObjectTimesStatus

	// Test overrides of maxObjectTimesPairs, storageDatasetBatch and
	// maxStorageDatasetQueries; fixed after NewStore.
	maxPairs          int
	datasetBatch      int
	maxDatasetQueries int
}

func (st *objectTimesState) snapshot() ObjectTimesStatus {
	st.mu.Lock()
	defer st.mu.Unlock()

	return st.status
}

// objectTimesRun is one run in progress. Its fields after done are guarded
// by objectTimesState.mu.
type objectTimesRun struct {
	pairs   map[string]struct{}
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	result  ObjectTimesRefresh
	err     error
}

func (r *objectTimesRun) covers(pairs []liveColumnsTarget) bool {
	for _, p := range pairs {
		if _, ok := r.pairs[liveColumnsKey(p.project, p.location)]; !ok {
			return false
		}
	}

	return true
}

// RefreshObjectTimes reads object times into cache.db for the pairs req
// selects, so a SearchPredicate.Window matches datasets and tables on their
// modification times. It needs the BigQuery API, a billing project,
// IndexConfig.UseInformationSchema and a cache directory, and returns
// ErrObjectTimesUnavailable at once without them.
//
// A pair refreshed within the last day is skipped, so a call whose pairs are
// all fresh returns at once without a request. At most 64 pairs are covered
// per call; a later call picks up the rest. A call whose pairs a running call
// already covers joins it; any other waits for it and then runs. The run
// stops when every caller waiting on it has gone (each returns its ctx
// error with the counts so far) or when the Store closes.
//
// Per pair, the queries are, in order: regional SCHEMATA (dataset times),
// regional TABLE_STORAGE (table modification times), and, when BigQuery
// refuses TABLE_STORAGE, each dataset's __TABLES__, 20 datasets per query.
// A refused TABLE_STORAGE is not tried again for 30 days or until
// RefreshInformationSchema. Refusals are logged; other failures show as
// CatalogIndexStatus.LastError and leave the pair due. Times are written only
// onto listings already cached. Every query is billed (at least 10 MB for
// the regional views) under IndexConfig.InfoSchemaMaxBytesBilled.
func (s *Store) RefreshObjectTimes(ctx context.Context, req ObjectTimesRequest) (ObjectTimesRefresh, error) {
	plan, err := s.planObjectTimes(req)
	if err != nil {
		return ObjectTimesRefresh{}, err
	}

	st := &s.objectTimes
	for {
		if len(plan.due) == 0 {
			return plan.report, nil
		}

		st.mu.Lock()
		r := st.run

		switch {
		case r != nil && r.covers(plan.due):
			r.waiters++
			st.mu.Unlock()

			return s.awaitObjectTimes(ctx, r)

		case r == nil:
			r = s.startObjectTimesRunLocked(plan)
			st.mu.Unlock()

			return s.awaitObjectTimes(ctx, r)
		}

		st.mu.Unlock()

		select {
		case <-r.done:
			// Pairs the finished run covered are fresh now.
			plan = s.replanObjectTimes(plan)

		case <-ctx.Done():
			return plan.report, ctx.Err()
		}
	}
}

// objectTimesPlan is the work of one call.
type objectTimesPlan struct {
	cfg     IndexConfig
	billing string
	pairs   []liveColumnsTarget // after the cap
	due     []liveColumnsTarget // pairs not fresh
	report  ObjectTimesRefresh
}

func (s *Store) planObjectTimes(req ObjectTimesRequest) (objectTimesPlan, error) {
	if s == nil || s.indexer == nil || s.rest == nil || !s.opts.BigQueryAPIEnabled {
		return objectTimesPlan{}, fmt.Errorf("%w: the BigQuery API is off", ErrObjectTimesUnavailable)
	}

	if s.disk == nil {
		return objectTimesPlan{}, fmt.Errorf("%w: no cache directory", ErrObjectTimesUnavailable)
	}

	idx := s.indexer
	cfg := s.currentIndexConfig()
	if !cfg.UseInformationSchema {
		return objectTimesPlan{}, fmt.Errorf("%w: INFORMATION_SCHEMA is off", ErrObjectTimesUnavailable)
	}

	billing := idx.infoSchemaBillingProject(cfg)
	if billing == "" {
		return objectTimesPlan{}, fmt.Errorf("%w: no billing project", ErrObjectTimesUnavailable)
	}

	projects := slices.Clone(req.Projects)
	if len(projects) == 0 {
		projects, _ = idx.selectActiveProjects(cfg)
	}

	targetCfg := cfg
	if len(req.Locations) > 0 {
		targetCfg.InfoSchemaLocations = req.Locations
	}

	plan := objectTimesPlan{cfg: cfg, billing: billing, pairs: idx.liveColumnsTargets(targetCfg, projects)}

	maxPairs := cmp.Or(s.objectTimes.maxPairs, maxObjectTimesPairs)
	if len(plan.pairs) > maxPairs {
		s.logger.Warn("object times refresh covers the first pairs only; a later call covers the rest",
			slog.Int("pairs", len(plan.pairs)), slog.Int("max_pairs", maxPairs))
		plan.pairs = plan.pairs[:maxPairs]
		plan.report.Capped = true
	}

	plan.report.Pairs = len(plan.pairs)

	return s.replanObjectTimes(plan), nil
}

// replanObjectTimes recomputes which of plan's pairs are due.
func (s *Store) replanObjectTimes(plan objectTimesPlan) objectTimesPlan {
	now := s.now()
	plan.due = plan.due[:0:0]

	for _, p := range plan.pairs {
		if !s.indexer.objectTimesFresh(plan.billing, p, now) {
			plan.due = append(plan.due, p)
		}
	}

	plan.report.Fresh = len(plan.pairs) - len(plan.due)

	return plan
}

func (idx *catalogIndexer) objectTimesFresh(billing string, p liveColumnsTarget, now time.Time) bool {
	return idx.hasIndexMetaScope(objectTimesScope, billing, p.project, p.location, now)
}

func (s *Store) startObjectTimesRunLocked(plan objectTimesPlan) *objectTimesRun {
	runCtx, cancel := context.WithCancel(s.ctx)
	r := &objectTimesRun{
		pairs:   make(map[string]struct{}, len(plan.due)),
		done:    make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
		result:  plan.report,
	}
	for _, p := range plan.due {
		r.pairs[liveColumnsKey(p.project, p.location)] = struct{}{}
	}

	st := &s.objectTimes
	st.run = r
	st.status = ObjectTimesStatus{Running: true, PairsTotal: len(plan.due), LastRunAt: st.status.LastRunAt}

	s.wg.Go(func() {
		defer cancel()

		err := s.runObjectTimes(runCtx, plan, r)

		st.mu.Lock()
		r.err = err
		if st.run == r {
			st.run = nil
		}
		st.status.Running = false
		st.status.LastRunAt = s.now()
		st.mu.Unlock()

		close(r.done)
		s.notifyIndexStatusSubscribers()
	})

	go s.notifyIndexStatusSubscribers()

	return r
}

// awaitObjectTimes waits for r or for ctx. The last waiter to leave stops
// the run.
func (s *Store) awaitObjectTimes(ctx context.Context, r *objectTimesRun) (ObjectTimesRefresh, error) {
	st := &s.objectTimes

	select {
	case <-r.done:
		st.mu.Lock()
		defer st.mu.Unlock()

		return r.result, r.err

	case <-ctx.Done():
		st.mu.Lock()
		defer st.mu.Unlock()

		r.waiters--
		if r.waiters == 0 {
			r.cancel()
		}

		return r.result, ctx.Err()
	}
}

// update applies fn to the run's report under the state lock.
func (st *objectTimesState) update(r *objectTimesRun, fn func(*ObjectTimesRefresh)) {
	st.mu.Lock()
	fn(&r.result)
	st.mu.Unlock()
}

// runObjectTimes refreshes the plan's due pairs one after the other. It
// returns an error only when it stopped early: cancelled or rate limited.
func (s *Store) runObjectTimes(ctx context.Context, plan objectTimesPlan, r *objectTimesRun) error {
	idx := s.indexer
	st := &s.objectTimes

	for _, p := range plan.due {
		// Another process sharing cache.db may have refreshed the pair.
		if idx.objectTimesFresh(plan.billing, p, s.now()) {
			st.update(r, func(o *ObjectTimesRefresh) { o.Fresh++ })
		} else {
			pr := pairTimesRun{
				idx:     idx,
				cfg:     plan.cfg,
				billing: plan.billing,
				t:       p,
				report: func(fn func(*ObjectTimesRefresh)) {
					st.update(r, fn)
				},
			}

			outcome := pr.run(ctx)
			if outcome.stop != nil {
				return outcome.stop
			}

			if outcome.failed {
				st.update(r, func(o *ObjectTimesRefresh) { o.Failed++ })
			} else {
				now := s.now()
				s.disk.putIndexMeta(indexMetaRow{
					ScopeKind:    objectTimesScope,
					BillingLower: plan.billing,
					ProjectLower: p.project,
					DatasetLower: p.location,
					Status:       "ok",
					FetchedAt:    now.UnixNano(),
					ExpiresAt:    now.Add(objectTimesTTL).UnixNano(),
				}, now)
			}
		}

		st.mu.Lock()
		st.status.PairsDone++
		st.mu.Unlock()
		s.notifyIndexStatusSubscribers()
	}

	return nil
}

// pairTimesRun refreshes the times of one (project, location).
type pairTimesRun struct {
	idx     *catalogIndexer
	cfg     IndexConfig
	billing string
	t       liveColumnsTarget
	report  func(fn func(*ObjectTimesRefresh))
}

// pairOutcome is how one pair ended: stop is set when the whole run must
// stop (cancelled or rate limited); failed leaves the pair due.
type pairOutcome struct {
	stop   error
	failed bool
}

// timesErrClass sorts a times query error by the error table of the plan.
type timesErrClass int

const (
	timesErrNone timesErrClass = iota
	timesErrStop
	timesErrRefusal
	timesErrFailure
)

// isObjectTimesRefusal reports an error that concerns one view or dataset
// only: no access, a byte or resource limit, a view not enabled or not
// found, or a dataset gone since it was listed.
func isObjectTimesRefusal(err error) bool {
	return isScopeRefusal(err) || errors.Is(err, errInvalidQuery) || isDatasetColumnsDenial(err)
}

func (p *pairTimesRun) classify(ctx context.Context, scope string, err error) timesErrClass {
	switch {
	case err == nil:
		return timesErrNone
	case ctx.Err() != nil || errors.Is(err, context.Canceled):
		return timesErrStop
	case errors.Is(err, ErrRateLimited):
		p.idx.recordRateLimit(scope, err)

		return timesErrStop
	case isObjectTimesRefusal(err):
		p.idx.store.logger.InfoContext(ctx, "object times: view refused; skipping it",
			slog.String("scope", scope), slog.Any("error", err))

		return timesErrRefusal
	default:
		p.idx.recordError(scope, err)

		return timesErrFailure
	}
}

func (p *pairTimesRun) stopErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	return fmt.Errorf("%w: object times refresh stopped", ErrRateLimited)
}

func (p *pairTimesRun) run(ctx context.Context) pairOutcome {
	p.report(func(o *ObjectTimesRefresh) { o.Queried++ })

	var out pairOutcome

	switch p.schemata(ctx) {
	case timesErrStop:
		return pairOutcome{stop: p.stopErr(ctx)}
	case timesErrFailure:
		out.failed = true
	default:
	}

	fallback := p.idx.hasIndexMetaScope(storageRegionScope, p.billing, p.t.project, p.t.location, p.idx.store.now())
	if !fallback {
		switch p.tableStorage(ctx) {
		case timesErrStop:
			return pairOutcome{stop: p.stopErr(ctx)}
		case timesErrFailure:
			return pairOutcome{failed: true}
		case timesErrRefusal:
			fallback = true
		default:
		}
	}

	if fallback {
		switch p.datasetTables(ctx) {
		case timesErrStop:
			return pairOutcome{stop: p.stopErr(ctx)}
		case timesErrFailure:
			out.failed = true
		default:
		}
	}

	return out
}

func (p *pairTimesRun) watermarkKey(view string) string {
	return strings.ToLower(p.t.location) + "#" + view
}

// watermark returns the stored watermark of key (0: none).
func (p *pairTimesRun) watermark(key string) int64 {
	row, ok := p.idx.store.disk.getIndexMeta(objectTimesWatermarkScope, "", p.t.project, key)
	if !ok || row.ExpiresAt <= p.idx.store.now().UnixNano() {
		return 0
	}

	return row.NewestTableNS
}

// advanceWatermark stores newest as key's watermark; it never moves back.
func (p *pairTimesRun) advanceWatermark(key string, newest int64) {
	now := p.idx.store.now()
	p.idx.store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:     objectTimesWatermarkScope,
		ProjectLower:  p.t.project,
		DatasetLower:  key,
		NewestTableNS: newest,
		Status:        "ok",
		FetchedAt:     now.UnixNano(),
		ExpiresAt:     now.Add(objectTimesWatermarkTTL).UnixNano(),
	}, now)
}

// sinceMicros turns a watermark into the @w lower bound: the watermark minus
// the slack, in Unix microseconds (0 without a watermark).
func sinceMicros(watermark int64) int64 {
	if watermark <= 0 {
		return 0
	}

	return max(watermark-int64(objectTimesWatermarkSlack), 0) / int64(time.Microsecond)
}

func (p *pairTimesRun) maxRows() int {
	return clampInfoSchemaCap(p.cfg.InfoSchemaMaxTotalRows, defaultInfoSchemaMaxTotalRows, maxAllowedInfoSchemaTotalRows)
}

// query runs one times query and returns its rows, counting the query and
// the rows in the report and marking it capped when a page or row cap cut
// the result.
func (p *pairTimesRun) query(
	ctx context.Context,
	source, sqlText string,
	params []bqQueryParam,
	maxRows int,
) ([]bqInfoSchemaRow, error) {
	if err := p.idx.limiter.wait(ctx); err != nil {
		return nil, err
	}

	var rows []bqInfoSchemaRow

	p.report(func(o *ObjectTimesRefresh) { o.Queries++ })

	_, truncated, err := p.idx.store.rest.runInfoSchemaRowsQuery(ctx, infoSchemaRowsQuery{
		billing:        p.billing,
		location:       strings.TrimSpace(p.t.location),
		source:         source,
		sql:            sqlText,
		maxBytesBilled: p.cfg.InfoSchemaMaxBytesBilled,
		labels:         p.cfg.InfoSchemaLabels,
		params:         params,
	}, func(page []bqInfoSchemaRow, _ bool) {
		rows = append(rows, page...)
	})
	if err != nil {
		return nil, err
	}

	// The SQL asks for one row past the cap, so a reply of exactly
	// maxRows rows is complete and one more means the cap cut it.
	if len(rows) > maxRows {
		truncated = true
		rows = rows[:maxRows]
	}

	p.report(func(o *ObjectTimesRefresh) {
		o.Rows += len(rows)
		o.Capped = o.Capped || truncated
	})

	if truncated {
		p.idx.store.logger.WarnContext(ctx, "object times query stopped at its cap; the next run resumes from the last row",
			slog.String("source", source), slog.Int("max_rows", maxRows))
	}

	p.idx.recordSuccess()

	return rows, nil
}

// schemata reads dataset times from the regional SCHEMATA view.
func (p *pairTimesRun) schemata(ctx context.Context) timesErrClass {
	idx := p.idx
	if idx.hasIndexMetaScope(schemataRefusalScope, p.billing, p.t.project, p.t.location, idx.store.now()) {
		return timesErrNone
	}

	scope := "INFORMATION_SCHEMA.SCHEMATA of " + p.t.project + " in " + p.t.location
	maxRows := min(maxIndexedDatasetsPerProject, p.maxRows())
	key := p.watermarkKey("schemata")

	sqlText, err := buildSchemataTimesSQL(p.t.project, p.t.location, maxRows)
	if err == nil {
		var rows []bqInfoSchemaRow

		rows, err = p.query(ctx, scope, sqlText, []bqQueryParam{int64QueryParam("w", sinceMicros(p.watermark(key)))}, maxRows)
		if err == nil {
			parsed, newest := parseDatasetTimeRows(rows)
			if !idx.store.disk.applyDatasetTimes(p.t.project, parsed, idx.store.now()) {
				return p.classify(ctx, scope, fmt.Errorf("%w: could not write dataset times to cache.db", ErrAPIError))
			}
			if newest > 0 {
				p.advanceWatermark(key, newest)
			}

			return timesErrNone
		}
	}

	class := p.classify(ctx, scope, err)
	if class == timesErrRefusal {
		idx.putIndexMetaScope(schemataRefusalScope, p.billing, p.t.project, p.t.location, err, idx.store.now())
	}

	return class
}

// tableStorage reads table times from the regional TABLE_STORAGE view. A
// refusal is remembered for storageRefusalTTL and returned, so the caller
// falls back to __TABLES__.
func (p *pairTimesRun) tableStorage(ctx context.Context) timesErrClass {
	idx := p.idx
	scope := "INFORMATION_SCHEMA.TABLE_STORAGE of " + p.t.project + " in " + p.t.location
	maxRows := p.maxRows()
	key := p.watermarkKey("table_storage")

	sqlText, err := buildTableStorageTimesSQL(p.t.project, p.t.location, maxRows)
	if err == nil {
		var rows []bqInfoSchemaRow

		rows, err = p.query(ctx, scope, sqlText, []bqQueryParam{int64QueryParam("w", sinceMicros(p.watermark(key)))}, maxRows)
		if err == nil {
			parsed, newest := parseTableTimeRows(rows)
			if !idx.store.disk.applyTableTimes(p.t.project, parsed, idx.store.now()) {
				return p.classify(ctx, scope, fmt.Errorf("%w: could not write table times to cache.db", ErrAPIError))
			}
			if newest > 0 {
				p.advanceWatermark(key, newest)
			}

			return timesErrNone
		}
	}

	class := p.classify(ctx, scope, err)
	if class == timesErrRefusal {
		idx.putIndexMetaScopeFor(storageRegionScope, p.billing, p.t.project, p.t.location, err, idx.store.now(), storageRefusalTTL)
	}

	return class
}

// datasetTables reads table times from the __TABLES__ of the pair's
// datasets, a batch per query, splitting a refused batch until the
// refused dataset is alone and skipping that dataset for a day.
func (p *pairTimesRun) datasetTables(ctx context.Context) timesErrClass {
	idx := p.idx
	st := &idx.store.objectTimes
	batchSize := cmp.Or(st.datasetBatch, storageDatasetBatch)
	maxQueries := cmp.Or(st.maxDatasetQueries, maxStorageDatasetQueries)
	rowsLeft := p.maxRows()

	var batches [][]string
	for batch := range slices.Chunk(idx.liveColumnsDatasets(p.billing, p.t, idx.store.now(), storageDatasetScope), batchSize) {
		batches = append(batches, batch)
	}

	if len(batches) == 0 {
		return timesErrNone
	}

	var failScope string

	_, capped, err := idx.runDatasetBatches(ctx, datasetBatchRun{
		batches:    batches,
		maxQueries: maxQueries,
		rowsLeft:   &rowsLeft,
		run: func(batch []string, rowsLeft int) (int, error) {
			failScope = fmt.Sprintf("__TABLES__ of %d datasets of %s in %s", len(batch), p.t.project, p.t.location)

			return p.datasetTablesBatch(ctx, failScope, batch, rowsLeft)
		},
		splittable: isObjectTimesRefusal,
		onAlone: func(ds string, err error) {
			idx.store.logger.InfoContext(ctx, "object times: __TABLES__ refused for dataset; skipping it",
				slog.String("project", p.t.project), slog.String("dataset", ds), slog.Any("error", err))
			idx.putIndexMetaScope(storageDatasetScope, p.billing, p.t.project, ds, err, idx.store.now())
		},
	})
	if capped {
		p.report(func(o *ObjectTimesRefresh) { o.Capped = true })
		idx.store.logger.WarnContext(ctx, "object times: __TABLES__ reads stopped at their cap; the next run resumes",
			slog.String("project", p.t.project), slog.String("location", p.t.location),
			slog.Int("max_queries", maxQueries))
	}

	if err != nil {
		return p.classify(ctx, failScope, err)
	}

	return timesErrNone
}

func (p *pairTimesRun) datasetTablesBatch(ctx context.Context, scope string, batch []string, rowsLeft int) (int, error) {
	idx := p.idx

	marks := make([]int64, len(batch))
	for i, ds := range batch {
		marks[i] = sinceMicros(p.watermark(datasetTablesWatermarkKey(ds))) / 1000
	}

	sqlText, params, err := buildDatasetTablesTimesSQL(p.t.project, batch, marks, rowsLeft)
	if err != nil {
		return 0, err
	}

	rows, err := p.query(ctx, scope, sqlText, params, rowsLeft)
	if err != nil {
		return 0, err
	}

	parsed, _ := parseTableTimeRows(rows)
	if !idx.store.disk.applyTableTimes(p.t.project, parsed, idx.store.now()) {
		return 0, fmt.Errorf("%w: could not write table times to cache.db", ErrAPIError)
	}

	newest := make(map[string]int64)
	for _, r := range parsed {
		low := strings.ToLower(r.dataset)
		newest[low] = max(newest[low], r.times.created, r.times.modified)
	}
	for ds, ns := range newest {
		if ns > 0 {
			p.advanceWatermark(datasetTablesWatermarkKey(ds), ns)
		}
	}

	return len(rows), nil
}

func datasetTablesWatermarkKey(dataset string) string {
	return "#tables#" + strings.ToLower(dataset)
}

// putIndexMetaScopeFor tombstones (scope, billing, project, key) for ttl.
func (idx *catalogIndexer) putIndexMetaScopeFor(scope, billing, project, key string, err error, now time.Time, ttl time.Duration) {
	if idx.store.disk == nil {
		return
	}

	idx.store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:    scope,
		BillingLower: strings.ToLower(billing),
		ProjectLower: strings.ToLower(project),
		DatasetLower: strings.ToLower(key),
		Status:       "forbidden",
		Reason:       err.Error(),
		FetchedAt:    now.UnixNano(),
		ExpiresAt:    now.Add(ttl).UnixNano(),
	}, now)
}

// clearStorageRefusals forgets the TABLE_STORAGE refusals of projects, so
// the next object times run tries the view again.
func (idx *catalogIndexer) clearStorageRefusals(projects []string) {
	if idx.store.disk == nil {
		return
	}

	for _, p := range projects {
		idx.store.disk.deleteIndexMetaScope(storageRegionScope, p)
	}
}

// buildSchemataTimesSQL reads dataset times from the regional SCHEMATA view,
// rows newer than @w (Unix microseconds), oldest first, and at most one row
// past maxRows so the caller can tell a cut result from a complete one.
func buildSchemataTimesSQL(projectID, location string, maxRows int) (string, error) {
	proj, loc, err := infoSchemaRegionTarget(projectID, location)
	if err != nil {
		return "", err
	}

	return fmt.Sprintf(
		" SELECT schema_name, UNIX_MICROS(creation_time) AS created_us,\n"+
			"        UNIX_MICROS(last_modified_time) AS modified_us\n"+
			"   FROM `%s`.`region-%s`.INFORMATION_SCHEMA.SCHEMATA\n"+
			"  WHERE NOT STARTS_WITH(schema_name, '_')\n"+
			"    AND (creation_time > TIMESTAMP_MICROS(@w) OR last_modified_time > TIMESTAMP_MICROS(@w))\n"+
			"  ORDER BY GREATEST(creation_time, IFNULL(last_modified_time, creation_time)) ASC\n"+
			"  LIMIT %d",
		proj, loc, max(maxRows, 1)+1,
	), nil
}

// buildTableStorageTimesSQL reads table times from the regional
// TABLE_STORAGE view, rows newer than @w (Unix microseconds), oldest first.
// A new empty table has no storage time yet, hence the creation_time term.
func buildTableStorageTimesSQL(projectID, location string, maxRows int) (string, error) {
	proj, loc, err := infoSchemaRegionTarget(projectID, location)
	if err != nil {
		return "", err
	}

	return fmt.Sprintf(
		" SELECT table_schema, table_name, UNIX_MICROS(creation_time) AS created_us,\n"+
			"        UNIX_MICROS(storage_last_modified_time) AS modified_us\n"+
			"   FROM `%s`.`region-%s`.INFORMATION_SCHEMA.TABLE_STORAGE\n"+
			"  WHERE NOT STARTS_WITH(table_schema, '_')\n"+
			"    AND (storage_last_modified_time > TIMESTAMP_MICROS(@w) OR creation_time > TIMESTAMP_MICROS(@w))\n"+
			"  ORDER BY GREATEST(creation_time, IFNULL(storage_last_modified_time, creation_time)) ASC\n"+
			"  LIMIT %d",
		proj, loc, max(maxRows, 1)+1,
	), nil
}

// buildDatasetTablesTimesSQL reads table times from the __TABLES__ of
// datasets, each above its own watermark sinceMs[i] (@w<i>, Unix
// milliseconds), oldest first. Temporary datasets are skipped.
func buildDatasetTablesTimesSQL(projectID string, datasets []string, sinceMs []int64, maxRows int) (string, []bqQueryParam, error) {
	proj := strings.TrimSpace(projectID)
	if !isValidInfoSchemaProject(proj) {
		return "", nil, fmt.Errorf("%w: invalid project id %q for __TABLES__", ErrInvalidTableRef, projectID)
	}

	if len(datasets) == 0 || len(datasets) != len(sinceMs) {
		return "", nil, fmt.Errorf("%w: no datasets for __TABLES__", ErrInvalidTableRef)
	}

	var (
		b      strings.Builder
		params []bqQueryParam
	)
	b.WriteString(" SELECT dataset_id, table_id, created_us, modified_us FROM (")

	for i, ds := range datasets {
		if !isValidInfoSchemaDataset(ds) {
			return "", nil, fmt.Errorf("%w: invalid dataset id %q for __TABLES__", ErrInvalidTableRef, ds)
		}
		if isTempDataset(ds) {
			continue
		}

		if len(params) > 0 {
			b.WriteString("\n         UNION ALL")
		}

		name := fmt.Sprintf("w%d", i)
		params = append(params, int64QueryParam(name, sinceMs[i]))
		fmt.Fprintf(&b, "\n         SELECT dataset_id, table_id, creation_time * 1000 AS created_us,\n"+
			"                last_modified_time * 1000 AS modified_us,\n"+
			"                GREATEST(creation_time, last_modified_time) AS t_ms\n"+
			"           FROM `%s`.`%s`.__TABLES__\n"+
			"          WHERE last_modified_time > @%s OR creation_time > @%s", proj, ds, name, name)
	}

	if len(params) == 0 {
		return "", nil, fmt.Errorf("%w: no persistent datasets for __TABLES__", ErrInvalidTableRef)
	}

	fmt.Fprintf(&b, "\n        )\n  ORDER BY t_ms ASC\n  LIMIT %d", max(maxRows, 1)+1)

	return b.String(), params, nil
}

func cellMicrosToNS(v bqCellValue) int64 {
	us, ok := queryCellInt64(v)
	if !ok {
		return 0
	}

	return microsToNS(us)
}

// parseDatasetTimeRows reads (dataset, created_us, modified_us) rows and
// returns them with the newest row time received.
func parseDatasetTimeRows(rows []bqInfoSchemaRow) (out []datasetTimeRow, newest int64) {
	out = make([]datasetTimeRow, 0, len(rows))

	for i := range rows {
		f := &rows[i].F
		ds := strings.TrimSpace(queryCellString(f[0].V))
		t := objectTimes{created: cellMicrosToNS(f[1].V), modified: cellMicrosToNS(f[2].V)}
		newest = max(newest, t.created, t.modified)

		if ds == "" || isTempDataset(ds) || !t.known() {
			continue
		}

		out = append(out, datasetTimeRow{dataset: ds, times: t})
	}

	return out, newest
}

// parseTableTimeRows reads (dataset, table, created_us, modified_us) rows
// and returns them with the newest row time received.
func parseTableTimeRows(rows []bqInfoSchemaRow) (out []tableTimeRow, newest int64) {
	out = make([]tableTimeRow, 0, len(rows))

	for i := range rows {
		f := &rows[i].F
		ds := strings.TrimSpace(queryCellString(f[0].V))
		tbl := strings.TrimSpace(queryCellString(f[1].V))
		t := objectTimes{created: cellMicrosToNS(f[2].V), modified: cellMicrosToNS(f[3].V)}
		newest = max(newest, t.created, t.modified)

		if ds == "" || tbl == "" || isTempDataset(ds) || !t.known() {
			continue
		}

		out = append(out, tableTimeRow{dataset: ds, table: tbl, times: t})
	}

	return out, newest
}
