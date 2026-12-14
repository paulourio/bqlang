package catalog

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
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
	// TABLE_STORAGE trails writes by minutes.
	objectTimesWatermarkSlack = time.Hour
	// objectTimesWatermarkTTL keeps a watermark between daily runs; a
	// pruned watermark makes the next run a full (capped) read.
	objectTimesWatermarkTTL = 30 * 24 * time.Hour
	// storageRefusalTTL remembers a TABLE_STORAGE refusal: the view is
	// tried again only after RefreshInformationSchema or this long.
	storageRefusalTTL = 30 * 24 * time.Hour

	// Bound planning separately from the number of billable queries.
	maxObjectTimesCandidates    = 16_384
	maxObjectTimesNameBytes     = 1024
	maxObjectTimesDatasetChecks = 100_000
	maxObjectTimesPairs         = 64
	storageDatasetBatch         = 20
	maxStorageDatasetQueries    = 64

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
// locations of each project's known datasets. Planning accepts at most
// 16,384 explicit project/location combinations or distinct inferred pairs,
// 1,024 bytes per project or location and 100,000 dataset summaries for
// inference.
type ObjectTimesRequest struct {
	Projects  []string
	Locations []string
	// PartitionsCopy, when set, also reads table modification times from a
	// user's copy of INFORMATION_SCHEMA.PARTITIONS, once a day, even with
	// IndexConfig.UseInformationSchema off.
	PartitionsCopy *PartitionsCopy
}

// ObjectTimesRefresh reports one RefreshObjectTimes call. Calls that join a
// run already going get that run's report.
type ObjectTimesRefresh struct {
	Pairs   int  // pairs considered, including fresh pairs
	Fresh   int  // pairs skipped: refreshed within the last day
	Queried int  // pairs that ran queries
	Queries int  // SCHEMATA, TABLE_STORAGE and __TABLES__ queries sent
	Rows    int  // rows received, all newer than their watermark
	Failed  int  // pairs left due by an error that is not a refusal
	Capped  bool // the pair cap or a row, page or query cap cut the run

	CopyQueried bool // the PARTITIONS copy was queried
	CopyRows    int  // table times the copy query returned

	ViewQueries int // INFORMATION_SCHEMA.VIEWS queries sent
	Views       int // view definitions received
}

// objectTimesState coalesces RefreshObjectTimes calls: one run at a time per
// Store.
type objectTimesState struct {
	mu     sync.Mutex
	run    *objectTimesRun
	status ObjectTimesStatus

	// Test overrides of maxObjectTimesPairs, storageDatasetBatch,
	// maxStorageDatasetQueries, maxViewsPerRun, viewsDatasetBatch and
	// maxChangedTables; fixed after NewStore.
	maxPairs          int
	datasetBatch      int
	maxDatasetQueries int
	maxViewsPerRun    int
	viewsDatasetBatch int
	maxChangedTables  int
}

func (st *objectTimesState) viewsPerRunCap() int { return cmp.Or(st.maxViewsPerRun, maxViewsPerRun) }

func (st *objectTimesState) viewsBatchSize() int {
	return cmp.Or(st.viewsDatasetBatch, viewsDatasetBatch)
}

func (st *objectTimesState) changedTablesCap() int {
	return cmp.Or(st.maxChangedTables, maxChangedTables)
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
	// cancelled is set when the last waiter left; the run is stopping, so
	// no new caller may join it.
	cancelled bool
	result    ObjectTimesRefresh
	err       error
	changed   objectTimesChanged
}

func (r *objectTimesRun) covers(keys []string) bool {
	for _, k := range keys {
		if _, ok := r.pairs[k]; !ok {
			return false
		}
	}

	return true
}

// RefreshObjectTimes reads object times into cache.db for the pairs req
// selects, so a SearchPredicate.Window matches datasets and tables on their
// modification times. It needs the BigQuery API, a billing project and a
// cache directory, and the INFORMATION_SCHEMA queries also need
// IndexConfig.UseInformationSchema; when neither those queries nor a valid
// req.PartitionsCopy can run, it returns ErrObjectTimesUnavailable at once.
//
// With req.PartitionsCopy, it also reads each table's latest time from the
// user's copy of INFORMATION_SCHEMA.PARTITIONS: one aggregated query a day
// past its own watermark (minus a day), under the copy's byte limit. Copy
// times are kept for tables the cache has not listed too, such as those
// behind authorized views. A copy failure, refusals included, shows in
// CatalogIndexStatus.ObjectTimes.CopyError.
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
		if plan.idle() {
			return plan.report, nil
		}

		st.mu.Lock()
		r := st.run

		switch {
		case r != nil && !r.cancelled && r.covers(plan.keys()):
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
	cfg      IndexConfig
	billing  string
	pairs    []liveColumnsTarget // before filtering for freshness
	nextPair string              // first omitted pair when capped
	resuming bool                // clear the persisted cursor on completion
	due      []liveColumnsTarget // pairs not fresh
	copy     *copyPlan           // nil: no copy, or an invalid one
	report   ObjectTimesRefresh
}

// idle reports a plan with nothing due.
func (p objectTimesPlan) idle() bool {
	return len(p.due) == 0 && (p.copy == nil || !p.copy.due)
}

// keys names the plan's due work, as objectTimesRun.pairs does.
func (p objectTimesPlan) keys() []string {
	out := make([]string, 0, len(p.due)+1)
	for _, t := range p.due {
		out = append(out, liveColumnsKey(t.project, t.location))
	}
	if p.copy != nil && p.copy.due {
		out = append(out, p.copy.key)
	}

	return out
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
	billing := idx.infoSchemaBillingProject(cfg)
	plan := objectTimesPlan{cfg: cfg, billing: billing}

	if req.PartitionsCopy == nil {
		s.clearCopyError()
	} else {
		spec, err := validatePartitionsCopy(*req.PartitionsCopy)
		if err == nil && billing == "" {
			err = errors.New("no billing project")
		}

		if err != nil {
			s.setCopyError("PARTITIONS copy "+spec.Table.FullName(), err)
		} else {
			plan.copy = &copyPlan{spec: spec, key: copyKey(spec)}
		}
	}

	switch {
	case billing == "" && plan.copy == nil:
		return objectTimesPlan{}, fmt.Errorf("%w: no billing project", ErrObjectTimesUnavailable)
	case !cfg.UseInformationSchema && plan.copy == nil:
		return objectTimesPlan{}, fmt.Errorf("%w: INFORMATION_SCHEMA is off", ErrObjectTimesUnavailable)
	case !cfg.UseInformationSchema || billing == "":
		// Only the copy runs.
		return s.replanObjectTimes(plan), nil
	}

	projects := req.Projects
	if len(projects) == 0 {
		projects, _ = idx.selectActiveProjects(cfg)
	}

	locations := req.Locations
	if len(locations) == 0 {
		locations = cfg.InfoSchemaLocations
	}
	pairs, err := s.objectTimesTargets(projects, locations)
	if err != nil {
		return objectTimesPlan{}, err
	}
	plan.pairs = pairs
	return s.replanObjectTimes(plan), nil
}

// objectTimesTargets checks the product before expanding it. Duplicates
// still consume the planning budget even though they share a query.
func (s *Store) objectTimesTargets(projects, locations []string) ([]liveColumnsTarget, error) {
	if len(projects) > maxObjectTimesCandidates/max(len(locations), 1) || len(locations) > maxObjectTimesCandidates {
		return nil, fmt.Errorf("%w: project/location combinations exceed limit %d", ErrObjectTimesUnavailable, maxObjectTimesCandidates)
	}
	for _, names := range [][]string{projects, locations} {
		for _, name := range names {
			if len(name) > maxObjectTimesNameBytes {
				return nil, objectTimesNameError()
			}
		}
	}
	if len(locations) > 0 {
		return s.indexer.liveColumnsTargets(IndexConfig{InfoSchemaLocations: locations}, projects), nil
	}
	return s.inferredTimesTargets(projects)
}

func objectTimesNameError() error {
	return fmt.Errorf("%w: project or location exceeds limit of %d bytes", ErrObjectTimesUnavailable, maxObjectTimesNameBytes)
}

// inferredTimesTargets needs summaries only: bare dataset names have no
// location. A summary present in both caches costs one slot. Each cache
// still has a hard scan bound even when all rows map to the same region.
func (s *Store) inferredTimesTargets(projects []string) ([]liveColumnsTarget, error) {
	var pairs []liveColumnsTarget
	seen := make(map[string]struct{})
	left := maxObjectTimesDatasetChecks
	for _, project := range projects {
		disk := s.disk.listCachedDatasetSummariesForProject(project, min(left+1, maxIndexedDatasetsPerProject))
		s.mu.RLock()
		mem := s.datasetLists[strings.ToLower(project)].summaries
		s.mu.RUnlock()
		if len(mem) > left || len(disk) > left {
			return nil, datasetSummaryLimitError()
		}
		// SQLite has one row per dataset. Remove each matched row once so
		// duplicate inputs within the same list still consume the budget.
		left -= len(mem)
		if len(disk) > 0 {
			unmatched := make(map[string]struct{}, len(disk))
			for _, ds := range disk {
				unmatched[ds.Ref.Dataset] = struct{}{}
			}
			for _, ds := range mem {
				delete(unmatched, ds.Ref.Dataset)
			}
			left -= len(unmatched)
			if left < 0 {
				return nil, datasetSummaryLimitError()
			}
		}
		for _, summaries := range [][]DatasetSummary{disk, mem} {
			var err error
			pairs, err = appendTimesLocations(pairs, seen, project, summaries)
			if err != nil {
				return nil, err
			}
		}
	}
	return pairs, nil
}

func datasetSummaryLimitError() error {
	return fmt.Errorf("%w: dataset summaries exceed limit %d while inferring locations", ErrObjectTimesUnavailable, maxObjectTimesDatasetChecks)
}

func appendTimesLocations(pairs []liveColumnsTarget, seen map[string]struct{}, project string, summaries []DatasetSummary) ([]liveColumnsTarget, error) {
	for _, ds := range summaries {
		if len(ds.Location) > maxObjectTimesNameBytes {
			return nil, objectTimesNameError()
		}
		loc := strings.TrimSpace(ds.Location)
		if loc == "" || project == "" || !datasetMatchesIndexScope(ds, "") {
			continue
		}
		key := liveColumnsKey(project, loc)
		if _, ok := seen[key]; ok {
			continue
		}
		if len(pairs) == maxObjectTimesCandidates {
			return nil, fmt.Errorf("%w: inferred project/location combinations exceed limit %d", ErrObjectTimesUnavailable, maxObjectTimesCandidates)
		}
		seen[key] = struct{}{}
		pairs = append(pairs, liveColumnsTarget{project: project, location: loc})
	}
	return pairs, nil
}

// The billing project's cache policy can differ from the target project's.
// Remember which pair is next without retaining its name in another cache.
func pairCursor(p liveColumnsTarget) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(liveColumnsKey(p.project, p.location))))
}

// replanObjectTimes spends the pair budget on due targets only. Rotate even
// when all pairs become due between calls, as happens on a daily restart.
func (s *Store) replanObjectTimes(plan objectTimesPlan) objectTimesPlan {
	now := s.now()
	plan.due = nil
	plan.nextPair = ""
	plan.resuming = false
	plan.report = ObjectTimesRefresh{}
	maxPairs := cmp.Or(s.objectTimes.maxPairs, maxObjectTimesPairs)
	start := 0
	if len(plan.pairs) > 0 {
		next := s.readWatermark(plan.billing, "#pairs#").lastKey
		plan.resuming = next != ""
		if plan.resuming {
			for i, p := range plan.pairs {
				if pairCursor(p) == next {
					start = i
					break
				}
			}
		}
	}
	for i := range plan.pairs {
		p := plan.pairs[(i+start)%len(plan.pairs)]
		if s.indexer.objectTimesFresh(plan.billing, p, now) {
			plan.report.Fresh++
			continue
		}
		if len(plan.due) == maxPairs {
			plan.report.Capped = true
			plan.nextPair = pairCursor(p)
			s.logger.Warn("object times refresh reached the pair cap; a later call covers the rest",
				slog.Int("pairs", len(plan.pairs)), slog.Int("max_pairs", maxPairs))
			break
		}
		plan.due = append(plan.due, p)
	}
	plan.report.Pairs = plan.report.Fresh + len(plan.due)

	if plan.copy != nil {
		plan.copy.due = !s.copyFresh(plan.billing, plan.copy, now)
	}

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
	for _, k := range plan.keys() {
		r.pairs[k] = struct{}{}
	}

	st := &s.objectTimes
	st.run = r
	st.status.Running = true
	st.status.PairsDone = 0
	st.status.PairsTotal = len(plan.due)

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

	// st.mu is held here and subscribers may read the status, so notify
	// from a goroutine the Store waits for on Close.
	s.wg.Go(s.notifyIndexStatusSubscribers)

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
			r.cancelled = true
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

	// Times applied before a cancel or a rate limit still reach the views
	// that read those tables. The recompute uses its own bounded disk
	// context, not the run's.
	defer func() {
		st.mu.Lock()
		changed := r.changed
		st.mu.Unlock()
		changed.recompute(s.disk, s.now())
	}()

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
				changed: func(refs []TableRef) {
					st.mu.Lock()
					r.changed.add(refs, st.changedTablesCap())
					st.mu.Unlock()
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

	if plan.report.Capped || plan.resuming {
		s.writeWatermarkAfter(plan.billing, "#pairs#", 0, plan.report.Capped, plan.nextPair)
	}
	if plan.copy != nil && plan.copy.due && !s.copyFresh(plan.billing, plan.copy, s.now()) {
		return s.refreshCopyTimes(ctx, plan, r)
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
	changed func(refs []TableRef) // tables whose times changed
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
	return p.idx.classifyTimesErr(ctx, scope, err)
}

// classifyTimesErr sorts the error of a times query by the error table of
// the plan: cancellation and rate limits stop the run (a rate limit backs
// the index off), refusals are logged at Info, and anything else becomes
// LastError.
func (idx *catalogIndexer) classifyTimesErr(ctx context.Context, scope string, err error) timesErrClass {
	switch {
	case err == nil:
		return timesErrNone
	case ctx.Err() != nil || errors.Is(err, context.Canceled):
		return timesErrStop
	case errors.Is(err, ErrRateLimited):
		idx.recordRateLimit(scope, err)

		return timesErrStop
	case isObjectTimesRefusal(err):
		idx.store.logger.InfoContext(ctx, "object times: view refused; skipping it",
			slog.String("scope", scope), slog.Any("error", err))

		return timesErrRefusal
	default:
		idx.recordError(scope, err)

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

	switch p.views(ctx) {
	case timesErrStop:
		return pairOutcome{stop: p.stopErr(ctx)}
	case timesErrFailure:
		out.failed = true
	default:
	}

	return out
}

func (p *pairTimesRun) watermarkKey(view string) string {
	return strings.ToLower(p.t.location) + "#" + view
}

// timesWatermark is the newest row time a view's last run received (0:
// none). capped records that a cap cut that run.
type timesWatermark struct {
	ns     int64
	capped bool
	// lastKey breaks ties at the last timestamp of a capped run.
	lastKey string
}

// since turns w into the @w lower bound in Unix microseconds: the watermark
// minus slack, so rows that landed late are read again. After a capped run
// the slack is left out: re-reading it could return the same capped rows
// forever when more rows than the cap fall inside it.
func (w timesWatermark) since(slack time.Duration) int64 {
	if w.ns <= 0 {
		return 0
	}

	if w.capped {
		// Older caches recorded only the timestamp. Include the entire
		// boundary bucket once to recover ties missed by those runs.
		if w.lastKey == "" {
			return max(w.ns/int64(time.Microsecond)-1, 0)
		}
		return w.ns / int64(time.Microsecond)
	}

	return max(w.ns-int64(slack), 0) / int64(time.Microsecond)
}

// readWatermark returns the stored watermark of (project, key).
func (s *Store) readWatermark(project, key string) timesWatermark {
	row, ok := s.disk.getIndexMeta(objectTimesWatermarkScope, "", project, key)
	if !ok || row.ExpiresAt <= s.now().UnixNano() {
		return timesWatermark{}
	}

	// index_meta keeps the maximum observed time. A capped page inside
	// the slack window can end earlier, so keep its exact time alongside its key.
	ns := row.NewestTableNS
	if row.Status == "capped" && row.ETag != "" {
		if at, err := strconv.ParseInt(row.ETag, 10, 64); err == nil {
			ns = at
		}
	}
	return timesWatermark{ns: ns, capped: row.Status == "capped", lastKey: row.ContentHash}
}

// writeWatermarkAfter records the last row of a capped page. An empty
// final page must clear the cursor too, so later runs use slack again.
func (s *Store) writeWatermarkAfter(project, key string, newest int64, capped bool, lastKey string) {
	status, at := "ok", ""
	if capped {
		at = strconv.FormatInt(newest, 10)
		status = "capped"
	}

	now := s.now()
	s.disk.putIndexMeta(indexMetaRow{
		ScopeKind:     objectTimesWatermarkScope,
		ProjectLower:  project,
		DatasetLower:  key,
		NewestTableNS: newest,
		ContentHash:   lastKey,
		ETag:          at,
		Status:        status,
		FetchedAt:     now.UnixNano(),
		ExpiresAt:     now.Add(objectTimesWatermarkTTL).UnixNano(),
	}, now)
}

func (w timesWatermark) params() []bqQueryParam {
	params := []bqQueryParam{int64QueryParam("w", w.since(objectTimesWatermarkSlack))}
	if w.lastKey != "" {
		params = append(params, stringQueryParam("key", w.lastKey))
	}
	return params
}

func (p *pairTimesRun) advance(key string, previous timesWatermark, newest int64, capped bool, last string) {
	if newest == 0 {
		if !previous.capped || capped {
			return
		}
		newest = previous.ns
	}
	if !capped {
		last = ""
	}
	p.idx.store.writeWatermarkAfter(p.t.project, key, newest, capped, last)
}

func (p *pairTimesRun) maxRows() int {
	return clampInfoSchemaCap(p.cfg.InfoSchemaMaxTotalRows, defaultInfoSchemaMaxTotalRows, maxAllowedInfoSchemaTotalRows)
}

// query runs one times query of the pair (timesQuery), counting the query,
// its rows and a cap in the report.
func (p *pairTimesRun) query(
	ctx context.Context,
	source, sqlText string,
	params []bqQueryParam,
	maxRows int,
) ([]bqInfoSchemaRow, bool, error) {
	p.report(func(o *ObjectTimesRefresh) { o.Queries++ })

	rows, capped, err := p.idx.timesQuery(ctx, infoSchemaRowsQuery{
		billing:        p.billing,
		location:       strings.TrimSpace(p.t.location),
		source:         source,
		sql:            sqlText,
		maxBytesBilled: p.cfg.InfoSchemaMaxBytesBilled,
		labels:         p.cfg.InfoSchemaLabels,
		params:         params,
	}, maxRows)
	if err != nil {
		return nil, false, err
	}

	p.report(func(o *ObjectTimesRefresh) {
		o.Rows += len(rows)
		o.Capped = o.Capped || capped
	})

	return rows, capped, nil
}

// queryRejectedError reports an HTTP 400 on jobs.query. The POST path maps
// such replies with the dry-run wording; a times query is no dry run, and
// its error reaches users (CopyError). It still matches every sentinel of
// the original error.
type queryRejectedError struct {
	msg   string
	cause error
}

func (e *queryRejectedError) Error() string { return "bigquery query rejected: " + e.msg }

func (e *queryRejectedError) Unwrap() []error { return []error{ErrAPIError, e.cause} }

func queryRejection(err error) error {
	if !errors.Is(err, ErrDryRunRejected) {
		return err
	}

	return &queryRejectedError{msg: strings.TrimPrefix(err.Error(), ErrDryRunRejected.Error()+": "), cause: err}
}

// timesQuery runs one bounded times query through the index limiter and
// returns at most maxRows rows. The SQL asks for one row past the cap, so a
// reply of exactly maxRows rows is complete and one more, like a page cap,
// means the cap cut it (capped, with a warning).
func (idx *catalogIndexer) timesQuery(ctx context.Context, q infoSchemaRowsQuery, maxRows int) ([]bqInfoSchemaRow, bool, error) {
	if err := idx.limiter.wait(ctx); err != nil {
		return nil, false, err
	}

	var rows []bqInfoSchemaRow

	_, capped, err := idx.store.rest.runInfoSchemaRowsQuery(ctx, q, func(page []bqInfoSchemaRow, _ bool) {
		rows = append(rows, page...)
	})
	if err != nil {
		return nil, false, queryRejection(err)
	}

	if len(rows) > maxRows {
		capped = true
		rows = rows[:maxRows]
	}

	if capped {
		idx.store.logger.WarnContext(ctx, "object times query stopped at its cap; the next run resumes from the last row",
			slog.String("source", q.source), slog.Int("max_rows", maxRows))
	}

	idx.recordSuccess()

	return rows, capped, nil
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

	wm := idx.store.readWatermark(p.t.project, key)
	sqlText, err := buildSchemataTimesSQL(p.t.project, p.t.location, maxRows, wm.lastKey != "")
	if err == nil {
		var (
			rows   []bqInfoSchemaRow
			capped bool
		)

		rows, capped, err = p.query(ctx, scope, sqlText, wm.params(), maxRows)
		if err == nil {
			parsed, newest := parseDatasetTimeRows(rows)
			if !idx.store.disk.applyDatasetTimes(p.t.project, parsed, idx.store.now()) {
				return p.classify(ctx, scope, fmt.Errorf("%w: could not write dataset times to cache.db", ErrAPIError))
			}
			var cursor string
			if capped && len(parsed) > 0 {
				last := parsed[len(parsed)-1]
				cursor = last.dataset
			}
			p.advance(key, wm, newest, capped, cursor)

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

	wm := idx.store.readWatermark(p.t.project, key)
	sqlText, err := buildTableStorageTimesSQL(p.t.project, p.t.location, maxRows, wm.lastKey != "")
	if err == nil {
		var (
			rows   []bqInfoSchemaRow
			capped bool
		)

		rows, capped, err = p.query(ctx, scope, sqlText, wm.params(), maxRows)
		if err == nil {
			parsed, newest := parseTableTimeRows(rows)
			if !idx.store.disk.applyTableTimes(p.t.project, parsed, idx.store.now()) {
				return p.classify(ctx, scope, fmt.Errorf("%w: could not write table times to cache.db", ErrAPIError))
			}
			p.changed(tableRowRefs(p.t.project, parsed))
			var cursor string
			if capped && len(parsed) > 0 {
				last := parsed[len(parsed)-1]
				cursor = last.dataset + "." + last.table
			}
			p.advance(key, wm, newest, capped, cursor)

			return timesErrNone
		}
	}

	class := p.classify(ctx, scope, err)
	if class == timesErrRefusal {
		idx.putIndexMetaScopeFor(storageRegionScope, p.billing, p.t.project, p.t.location, err, idx.store.now(), storageRefusalTTL)
	}

	return class
}

// datasetsAfter starts at the first sorted name past the saved cursor,
// even when a deletion or tombstone has removed the cursor itself.
func datasetsAfter(datasets []string, last string) []string {
	pos, found := slices.BinarySearch(datasets, last)
	if found {
		pos++
	}
	if pos == 0 || pos == len(datasets) {
		return datasets
	}
	return slices.Concat(datasets[pos:], datasets[:pos])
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

	// Even if every batch needs splitting, leave enough queries to
	// reach at least one singleton before the next restart.
	const maxSplitDepth = 5 // 2^5 covers the 20 datasets in a full batch.
	batchSize = min(batchSize, 1<<min(maxQueries-1, maxSplitDepth))
	datasets := idx.liveColumnsDatasets(p.billing, p.t, idx.store.now(), storageDatasetScope)
	key := p.watermarkKey("tables_batch")
	last := idx.store.readWatermark(p.t.project, key).lastKey
	datasets = datasetsAfter(datasets, last)
	var batches [][]string
	for batch := range slices.Chunk(datasets, batchSize) {
		batches = append(batches, batch)
	}

	var failScope, finished string

	_, capped, err := idx.runDatasetBatches(ctx, datasetBatchRun{
		batches:    batches,
		maxQueries: maxQueries,
		rowsLeft:   &rowsLeft,
		run: func(batch []string, rowsLeft int) (int, bool, error) {
			failScope = fmt.Sprintf("__TABLES__ of %d datasets of %s in %s", len(batch), p.t.project, p.t.location)

			rows, partial, err := p.datasetTablesBatch(ctx, failScope, batch, rowsLeft)
			// Rows interleave by timestamp. Only a complete page proves
			// that every dataset in the batch has been covered.
			if err == nil && !partial {
				finished = batch[len(batch)-1]
			}
			return rows, partial, err
		},
		splittable: isObjectTimesRefusal,
		onAlone: func(ds string, err error) {
			finished = ds
			idx.store.logger.InfoContext(ctx, "object times: __TABLES__ refused for dataset; skipping it",
				slog.String("project", p.t.project), slog.String("dataset", ds), slog.Any("error", err))
			idx.putIndexMetaScope(storageDatasetScope, p.billing, p.t.project, ds, err, idx.store.now())
		},
	})
	if capped && finished != "" {
		idx.store.writeWatermarkAfter(p.t.project, key, 0, true, finished)
	} else if !capped && err == nil && last != "" {
		idx.store.writeWatermarkAfter(p.t.project, key, 0, false, "")
	}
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

func (p *pairTimesRun) datasetTablesBatch(ctx context.Context, scope string, batch []string, rowsLeft int) (int, bool, error) {
	idx := p.idx

	marks := make([]timesWatermark, len(batch))
	for i, ds := range batch {
		marks[i] = idx.store.readWatermark(p.t.project, datasetTablesWatermarkKey(ds))
	}

	sqlText, params, err := buildDatasetTablesTimesSQL(p.t.project, batch, marks, rowsLeft)
	if err != nil {
		return 0, false, err
	}

	rows, capped, err := p.query(ctx, scope, sqlText, params, rowsLeft)
	if err != nil {
		return 0, false, err
	}

	parsed, _ := parseTableTimeRows(rows)
	if !idx.store.disk.applyTableTimes(p.t.project, parsed, idx.store.now()) {
		return 0, false, fmt.Errorf("%w: could not write table times to cache.db", ErrAPIError)
	}
	p.changed(tableRowRefs(p.t.project, parsed))

	last := make(map[string]tableTimeRow, len(batch))
	for _, r := range parsed {
		last[r.dataset] = r
	}
	for i, ds := range batch {
		r := last[ds]
		p.advance(datasetTablesWatermarkKey(ds), marks[i], max(r.times.created, r.times.modified), capped, r.table)
	}

	return len(rows), capped, nil
}

func datasetTablesWatermarkKey(dataset string) string {
	return "#tables#" + exactDatasetKey(dataset)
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

// resetObjectTimes makes the next object times run of projects a full one:
// it forgets the regional TABLE_STORAGE and VIEWS refusals, so those views
// are tried again, and the watermarks, so every time is read again. That
// restores times an older bqlang erased when it rewrote a listing.
func (idx *catalogIndexer) resetObjectTimes(projects []string) {
	if idx.store.disk == nil {
		return
	}

	for _, p := range projects {
		for _, scope := range []string{storageRegionScope, viewsRegionScope, objectTimesWatermarkScope} {
			idx.store.disk.deleteIndexMetaScope(scope, p)
		}
	}
}

// regionalTimesPage uses the same expressions for ordering and resuming.
// Only the timestamp and key values come from the cache, as parameters.
func regionalTimesPage(at, identity string, maxRows int, resume bool) string {
	more := ""
	if resume {
		more = "\n         OR (" + at + " = TIMESTAMP_MICROS(@w) AND " + identity + " > @key)"
	}
	return fmt.Sprintf("    AND (%s > TIMESTAMP_MICROS(@w)%s)\n  ORDER BY %s ASC, %s ASC\n  LIMIT %d", at, more, at, identity, max(maxRows, 1)+1)
}

// buildSchemataTimesSQL reads dataset times from the regional SCHEMATA view,
// rows newer than @w (Unix microseconds), oldest first, and at most one row
// past maxRows so the caller can tell a cut result from a complete one.
func buildSchemataTimesSQL(projectID, location string, maxRows int, resume bool) (string, error) {
	proj, loc, err := infoSchemaRegionTarget(projectID, location)
	if err != nil {
		return "", err
	}

	const at = "GREATEST(creation_time, IFNULL(last_modified_time, creation_time))"
	const identity = "schema_name"
	return fmt.Sprintf(
		" SELECT schema_name, UNIX_MICROS(creation_time) AS created_us,\n"+
			"        UNIX_MICROS(last_modified_time) AS modified_us\n"+
			"   FROM `%s`.`region-%s`.INFORMATION_SCHEMA.SCHEMATA\n"+
			"  WHERE NOT STARTS_WITH(schema_name, '_')\n"+
			"%s",
		proj, loc, regionalTimesPage(at, identity, maxRows, resume),
	), nil
}

// buildTableStorageTimesSQL reads table times from the regional
// TABLE_STORAGE view, rows newer than @w (Unix microseconds), oldest first.
// A new empty table has no storage time yet, hence the creation_time term.
func buildTableStorageTimesSQL(projectID, location string, maxRows int, resume bool) (string, error) {
	proj, loc, err := infoSchemaRegionTarget(projectID, location)
	if err != nil {
		return "", err
	}

	const at = "GREATEST(creation_time, IFNULL(storage_last_modified_time, creation_time))"
	const identity = "CONCAT(table_schema, '.', table_name)"
	return fmt.Sprintf(
		" SELECT table_schema, table_name, UNIX_MICROS(creation_time) AS created_us,\n"+
			"        UNIX_MICROS(storage_last_modified_time) AS modified_us\n"+
			"   FROM `%s`.`region-%s`.INFORMATION_SCHEMA.TABLE_STORAGE\n"+
			"  WHERE NOT STARTS_WITH(table_schema, '_')\n"+
			"%s",
		proj, loc, regionalTimesPage(at, identity, maxRows, resume),
	), nil
}

// buildDatasetTablesTimesSQL reads table times from the __TABLES__ of
// datasets, each above its own watermark marks[i] (@w<i>, Unix
// milliseconds), oldest first. Temporary datasets are skipped.
func buildDatasetTablesTimesSQL(projectID string, datasets []string, marks []timesWatermark, maxRows int) (string, []bqQueryParam, error) {
	proj := strings.TrimSpace(projectID)
	if !isValidInfoSchemaProject(proj) {
		return "", nil, fmt.Errorf("%w: invalid project id %q for __TABLES__", ErrInvalidTableRef, projectID)
	}

	if len(datasets) == 0 || len(datasets) != len(marks) {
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
		params = append(params, int64QueryParam(name, marks[i].since(objectTimesWatermarkSlack)/1000))
		fmt.Fprintf(&b, "\n         SELECT dataset_id, table_id, creation_time * 1000 AS created_us,\n"+
			"                last_modified_time * 1000 AS modified_us,\n"+
			"                GREATEST(creation_time, IFNULL(last_modified_time, creation_time)) AS t_ms\n"+
			"           FROM `%s`.`%s`.__TABLES__\n"+
			"          WHERE last_modified_time > @%s OR creation_time > @%s", proj, ds, name, name)
		if marks[i].lastKey != "" {
			key := fmt.Sprintf("key%d", i)
			params = append(params, stringQueryParam(key, marks[i].lastKey))
			fmt.Fprintf(&b, "\n             OR (GREATEST(creation_time, IFNULL(last_modified_time, creation_time)) = @%s AND table_id > @%s)", name, key)
		}
	}

	if len(params) == 0 {
		return "", nil, fmt.Errorf("%w: no persistent datasets for __TABLES__", ErrInvalidTableRef)
	}

	fmt.Fprintf(&b, "\n        )\n  ORDER BY t_ms ASC, dataset_id ASC, table_id ASC\n  LIMIT %d", max(maxRows, 1)+1)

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
