package catalog

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/fsbound"
)

const (
	fetchQueueSize       = 128
	fetchWorkers         = 2
	baseNegBackoff       = 30 * time.Second
	maxNegBackoff        = 5 * time.Minute
	dirPerm              = 0o750
	cacheFilePerm        = 0o600
	maxSuggestDist       = 4
	maxMemTables         = 16384
	maxNegCacheEntries   = 4096
	maxListCacheEntries  = 4096
	defaultPruneInterval = 5 * time.Minute
)

type cacheEntry struct {
	key         string
	staticBytes int64
	meta        *TableMeta
	fetchedAt   time.Time
	static      bool
	seq         uint64
}

type memOrderEntry struct {
	key string
	seq uint64
}

type negCacheEntry struct {
	retryAt  time.Time
	failures int32
	notFound bool
}

// StoreOption configures a Store.
type StoreOption func(*Store)

// WithOnUpdate registers a callback invoked after an async table fetch completes
// (both on success and on failure).
//
// The callback runs synchronously on a Store background worker goroutine with
// Store's internal mutex released, so calling GetTable or IsPending from within
// fn is safe, but callers must NOT invoke Store.Close synchronously inside fn.
//
// For multiple independent listeners (such as an embedded LSP server and a UI
// dataset browser sharing one Store), prefer Store.Subscribe.
func WithOnUpdate(fn func(TableRef)) StoreOption {
	return func(s *Store) {
		s.OnUpdate(fn)
	}
}

// WithRestClient injects a custom RestClient into Store.
func WithRestClient(client *RestClient) StoreOption {
	return func(s *Store) {
		if client != nil {
			s.rest = client
		}
	}
}

// WithRestOptions appends RestClientOption values applied when Store constructs
// its default RestClient (ignored when WithRestClient is also provided).
func WithRestOptions(opts ...RestClientOption) StoreOption {
	return func(s *Store) {
		for _, opt := range opts {
			if opt != nil {
				s.restOpts = append(s.restOpts, opt)
			}
		}
	}
}

// WithClock overrides the clock function used for TTL and backoff checks.
func WithClock(now func() time.Time) StoreOption {
	return func(s *Store) {
		if now != nil {
			s.now = now
		}
	}
}

// WithLogger sets the structured logger used by Store for non-fatal warnings.
func WithLogger(logger *slog.Logger) StoreOption {
	return func(s *Store) {
		if logger != nil {
			s.logger = logger
		}
	}
}

// WithIndexConfig configures cross-project catalog index retention, bounds, and
// optional background indexing settings.
func WithIndexConfig(cfg IndexConfig) StoreOption {
	return func(s *Store) {
		s.indexCfg = normalizeIndexConfig(cfg)
	}
}

func withPruneInterval(d time.Duration) StoreOption {
	return func(s *Store) {
		if d > 0 {
			s.pruneInterval = d
		}
	}
}

// Store provides non-blocking access to BigQuery table metadata backed by
// workspace schema_dirs, an in-memory map, a persistent disk TTL cache, and
// asynchronous BigQuery REST v2 fetches.
//
// Store is safe for concurrent use by multiple goroutines, including sharing a
// single *Store between an embedded lsp.Server and external callers invoking
// GetTable, WaitForTable, DiscoverDatasets, DiscoverTables, PutTable, and
// Subscribe concurrently.
type Store struct {
	opts     bqconfig.LSPOptions
	policy   cacheTTLPolicy
	rest     *RestClient
	restOpts []RestClientOption
	disk     *diskCache
	now      func() time.Time
	// afterDiskRead, when set by a test, runs between a disk read and
	// cacheDiskRead's memory put, so the test can interleave a removal.
	afterDiskRead           func(TableRef)
	logger                  *slog.Logger
	viewProbeThresholdBytes int64
	getTableCalls           atomic.Uint64
	// refreshAt is the UnixNano time of the last RefreshAll with the API
	// enabled (0 if none); metadata fetched before it is refetched on lookup.
	refreshAt             atomic.Int64
	fetchQueueFullWarned  atomic.Bool
	diskMissesNotMemoized atomic.Uint64
	costGen               atomic.Uint64
	dryRunEntries         atomic.Int64
	dryRunNegEntries      atomic.Int64
	dryRunPendingEntries  atomic.Int64
	pruneInterval         time.Duration
	maxMemTables          int
	maxStaticBytes        int64

	mu                       sync.RWMutex
	updateSubs               subRegistry[func(TableRef)]
	dryRunSubs               subRegistry[func()]
	indexStatusSubs          subRegistry[func()]
	mem                      map[string]cacheEntry // exact FullName -> entry
	memLower                 map[string][]string   // folded name -> live spellings for legacy lookups
	staticBytes              int64                 // estimated size of pinned schemas across all roots
	staticLimitErr           error
	memOrder                 []memOrderEntry
	memDynamic               int
	memSeq                   uint64
	pending                  map[string]struct{}
	negCache                 map[string]negCacheEntry
	projects                 map[string]projectCacheEntry
	datasetLists             map[string]datasetListCacheEntry
	objectLists              map[objectListKey]*objectList // for warm memory search & disk-failure fallback
	objectListEntries        int
	objectListSeq            uint64
	tableLists               map[string]tableListCacheEntry
	liveRecheckAt            map[string]time.Time
	liveSearchRateLimitUntil time.Time
	indexCfg                 IndexConfig
	indexer                  *catalogIndexer
	infoRefreshMu            sync.Mutex // one RefreshInformationSchema at a time
	usageMu                  sync.Mutex
	usage                    *usageTracker
	semanticRecheckAt        map[string]time.Time
	maxSemanticRecheckWindow time.Duration
	dryRuns                  map[dryRunKey]dryRunCacheEntry
	dryRunOrder              []dryRunKey
	dryRunPending            map[dryRunKey]struct{}
	dryRunNeg                map[dryRunKey]dryRunNegEntry
	dryRunGen                uint64 // changes to dryRuns, dryRunPending, dryRunNeg; see DryRunVersion
	pendingPartitionHints    map[dryRunKey]pendingPartitionHint
	viewProbePending         map[string]struct{}
	viewProbeNeg             map[string]negCacheEntry
	extMeta                  externalMetaState
	liveCols                 liveColumnsState
	objectTimes              objectTimesState // RefreshObjectTimes runs; see infoschema_times.go
	latestParts              map[string]*latestPartitionCacheEntry
	latestPartSeq            uint64
	latestPartFlights        flightGroup
	latestPartMaxEntries     int
	// models caches models.get metadata for ML.PREDICT; see GetModel.
	models boundedEntityCache[*ModelMeta]
	// routines caches routines.get metadata for stored procedure CALL
	// validation; see GetRoutine.
	routines        boundedEntityCache[*RoutineMeta]
	diskMisses      diskMissMemo
	diskGen         uint64
	fetchDoneCh     chan struct{}
	viewProbeDoneCh chan struct{}
	closed          bool

	ctx         context.Context //nolint:containedctx // lifecycle context canceled by Close()
	cancel      context.CancelFunc
	fetchCh     chan TableRef
	dryRunCh    chan dryRunRequestItem
	viewProbeCh chan TableRef
	wg          sync.WaitGroup
}

// NewStore creates a Store initialized with opts, loading static schemas from
// opts.SchemaDirs and starting background fetch workers when BigQueryAPIEnabled is true.
func NewStore(opts *bqconfig.LSPOptions, storeOpts ...StoreOption) (*Store, error) {
	cfg := *bqconfig.CloneOrDefaultLSPOptions(opts)
	policy := buildCacheTTLPolicy(&cfg)

	ctx, cancel := context.WithCancel(context.Background())
	s := &Store{
		opts:                    cfg,
		policy:                  policy,
		now:                     time.Now,
		logger:                  slog.New(slog.DiscardHandler),
		viewProbeThresholdBytes: defaultViewPartitionProbeThresholdBytes,
		pruneInterval:           defaultPruneInterval,
		maxMemTables:            maxMemTables,
		maxStaticBytes:          defaultMaxStaticBytes,
		mem:                     make(map[string]cacheEntry),
		memLower:                make(map[string][]string),
		pending:                 make(map[string]struct{}),
		negCache:                make(map[string]negCacheEntry),
		projects:                make(map[string]projectCacheEntry),
		datasetLists:            make(map[string]datasetListCacheEntry),
		objectLists:             make(map[objectListKey]*objectList),
		tableLists:              make(map[string]tableListCacheEntry),
		liveRecheckAt:           make(map[string]time.Time),
		indexCfg:                DefaultIndexConfig(),
		semanticRecheckAt:       make(map[string]time.Time),
		dryRuns:                 make(map[dryRunKey]dryRunCacheEntry),
		dryRunPending:           make(map[dryRunKey]struct{}),
		dryRunNeg:               make(map[dryRunKey]dryRunNegEntry),
		pendingPartitionHints:   make(map[dryRunKey]pendingPartitionHint),
		viewProbePending:        make(map[string]struct{}),
		viewProbeNeg:            make(map[string]negCacheEntry),
		latestParts:             make(map[string]*latestPartitionCacheEntry),
		latestPartMaxEntries:    maxLatestPartitionEntries,
		fetchDoneCh:             make(chan struct{}),
		viewProbeDoneCh:         make(chan struct{}),
		ctx:                     ctx,
		cancel:                  cancel,
		fetchCh:                 make(chan TableRef, fetchQueueSize),
		dryRunCh:                make(chan dryRunRequestItem, dryRunQueueSize),
		viewProbeCh:             make(chan TableRef, viewProbeQueueSize),
	}
	s.models.init("model", maxCachedModels, modelQueueSize)
	s.routines.init("routine", maxCachedRoutines, routineQueueSize)

	for _, opt := range storeOpts {
		if opt != nil {
			opt(s)
		}
	}

	if s.rest == nil {
		restOpts := make([]RestClientOption, 0, len(s.restOpts)+2)
		restOpts = append(restOpts, WithGcloudPath(s.opts.GcloudPath), withRestLogger(s.logger))
		restOpts = append(restOpts, s.restOpts...)
		s.rest = NewRestClient(restOpts...)
	}

	if s.opts.CacheDir != "" {
		s.disk = newDiskCache(s.opts.CacheDir, s.policy, s.logger, s.now)
		s.disk.setRetentionTTL(s.indexCfg.RetentionTTL)
	}

	s.indexer = newCatalogIndexer(s)
	s.usage = newUsageTracker(s)
	s.initExternalMetadata()

	s.loadSchemaDirs()
	s.startExternalMetadataLoader()
	s.syncLiveColumns(s.indexCfg)

	s.wg.Add(1)
	go s.runPeriodicPruner()

	if s.opts.BigQueryAPIEnabled {
		s.wg.Go(func() {
			s.rest.WarmAuth(s.ctx)
		})

		for range fetchWorkers {
			s.wg.Add(1)
			go s.runWorker()
		}

		for range dryRunWorkers {
			s.wg.Add(1)
			go s.runDryRunWorker()
		}

		s.wg.Add(1)
		go s.runViewProbeWorker()

		s.wg.Add(1)
		go s.runModelWorker()

		s.wg.Add(1)
		go s.runRoutineWorker()
	}

	return s, nil
}

// Subscribe registers fn to run after each async table fetch completes
// (success or failure). It returns a function that removes the subscription.
// fn runs on a background goroutine with the store mutex released; it must
// not call Close synchronously.
func (s *Store) Subscribe(fn func(TableRef)) (unsubscribe func()) {
	if s == nil || fn == nil {
		return func() {}
	}

	return s.updateSubs.subscribe(&s.mu, fn)
}

// OnUpdate sets or replaces the legacy single asynchronous fetch completion
// callback. Prefer Subscribe when multiple listeners share one Store.
// Callers must NOT invoke Store.Close synchronously from within fn, as fn runs
// on a background worker goroutine tracked by Close.
func (s *Store) OnUpdate(fn func(TableRef)) {
	if s == nil {
		return
	}

	s.mu.Lock()
	s.updateSubs.setLegacyLocked(fn, fn != nil)
	s.mu.Unlock()
}

func (s *Store) snapshotUpdateSubscribersLocked() []func(TableRef) {
	return s.updateSubs.snapshotLocked()
}

func (s *Store) isClosed() bool {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()

	return closed
}

func notifyUpdateSubscribers(subs []func(TableRef), ref TableRef) {
	for _, fn := range subs {
		fn(ref)
	}
}

// Close cancels background workers and waits for in-flight fetches to exit.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return nil
	}

	s.closed = true
	s.broadcastFetchDoneLocked()
	s.broadcastViewProbeDoneLocked()
	s.broadcastExternalMetaDoneLocked()
	s.cancel()
	s.mu.Unlock()

	s.wg.Wait()

	if s.usage != nil {
		s.usage.flush()
	}

	if s.indexer != nil {
		s.indexer.releaseLease()
	}

	if s.disk != nil {
		return s.disk.Close()
	}

	return nil
}

// SetIndexConfig updates the store's cross-project catalog index configuration
// at runtime. It is safe for concurrent use; when the background indexer is
// running, it wakes immediately to apply the new settings (or releases its
// cross-process lease if cfg.Enabled becomes false).
func (s *Store) SetIndexConfig(cfg IndexConfig) {
	if s == nil {
		return
	}

	norm := normalizeIndexConfig(cfg)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return
	}
	s.indexCfg = norm
	idx := s.indexer
	s.mu.Unlock()

	s.syncLiveColumns(norm)

	if s.disk != nil {
		s.disk.setRetentionTTL(norm.RetentionTTL)
	}

	if idx != nil {
		idx.limiter.setRate(norm.MaxRequestsPerSecond)
		canRun := norm.Enabled && s.opts.BigQueryAPIEnabled && s.policy.maxTTL() > 0
		if !canRun {
			idx.activeAtomic.Store(false)
			idx.releaseLease()
		} else if idx.isStartRequested() {
			s.ensureIndexerLoopStarted()
		}
		idx.wake()
	}

	s.notifyIndexStatusSubscribers()
}

func (s *Store) currentIndexConfig() IndexConfig {
	s.mu.RLock()
	cfg := s.indexCfg
	s.mu.RUnlock()

	return cfg
}

// IndexConfig returns a copy of the Store's active catalog index configuration,
// including PriorityProjects and PriorityDatasets.
func (s *Store) IndexConfig() IndexConfig {
	if s == nil {
		return IndexConfig{}
	}

	return normalizeIndexConfig(s.currentIndexConfig())
}

// StartBackgroundIndex starts the leased background catalog .list indexer
// bound to the Store's lifecycle context. It is idempotent; when called while
// IndexConfig.Enabled is false, the request is remembered so a subsequent
// SetIndexConfig(IndexConfig{Enabled: true}) starts the indexer automatically.
func (s *Store) StartBackgroundIndex() {
	if s == nil || s.indexer == nil {
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return
	}
	canRun := s.opts.BigQueryAPIEnabled && s.policy.maxTTL() > 0 && s.indexCfg.Enabled
	s.mu.Unlock()

	s.indexer.mu.Lock()
	s.indexer.startRequested = true
	s.indexer.mu.Unlock()

	if !canRun {
		return
	}

	s.ensureIndexerLoopStarted()
}

func (s *Store) ensureIndexerLoopStarted() {
	s.mu.Lock()
	if s.closed || !s.opts.BigQueryAPIEnabled || s.policy.maxTTL() <= 0 || !s.indexCfg.Enabled {
		s.mu.Unlock()

		return
	}
	s.indexer.mu.Lock()
	if s.indexer.started {
		s.indexer.activeAtomic.Store(true)
		s.indexer.mu.Unlock()
		s.mu.Unlock()
		s.indexer.wake()

		return
	}
	s.indexer.started = true
	s.indexer.activeAtomic.Store(true)
	s.indexer.mu.Unlock()
	s.wg.Add(1)
	s.mu.Unlock()

	go s.indexer.runLoop()
}

// Prefetch enqueues a Priority-0 background indexing hint for one project, one
// dataset, or the full catalog (when both Project and Dataset are empty). It
// deduplicates hints in a bounded queue and never blocks the caller.
func (s *Store) Prefetch(scope IndexScope) {
	if s == nil || s.indexer == nil {
		return
	}

	if s.isClosed() {
		return
	}

	s.indexer.enqueuePrefetch(scope)
}

// ResetIndexState clears both transient negative lookup backoffs and persistent
// index_meta tombstones (such as vpc_blocked, forbidden, and info_schema
// entries) for project, or across the entire catalog when project is empty.
func (s *Store) ResetIndexState(project string) {
	if s == nil {
		return
	}

	projLower := strings.ToLower(strings.TrimSpace(project))
	if projLower == "" {
		s.ClearNegativeCache()
	} else {
		s.clearNegativeCacheForProject(projLower)
	}

	if s.disk != nil {
		s.disk.deleteIndexMeta(projLower)
	}

	if s.indexer != nil {
		s.indexer.clearSiblingPrefetchCooldown(projLower)
		s.indexer.clearLocationRefreshed(projLower)
		s.indexer.resetHealth()
		s.indexer.wake()
	}
}

func (s *Store) clearNegativeCacheForProject(projLower string) {
	dsKey := "list:datasets:" + projLower
	tblPref := "list:tables:" + projLower + "."
	objPref := projLower + "."

	s.mu.Lock()
	delete(s.negCache, dsKey)
	for k := range s.negCache {
		if strings.HasPrefix(k, tblPref) || strings.HasPrefix(k, objPref) {
			delete(s.negCache, k)
		}
	}
	for k := range s.liveRecheckAt {
		if k == "ds:"+projLower || strings.HasPrefix(k, "tbl:"+projLower+".") {
			delete(s.liveRecheckAt, k)
		}
	}
	s.liveSearchRateLimitUntil = time.Time{}
	s.invalidateDiskMissesLocked()
	s.mu.Unlock()
}

// CatalogIndexStatus returns a snapshot of the background catalog indexer state
// and current index coverage.
func (s *Store) CatalogIndexStatus() CatalogIndexStatus {
	if s == nil {
		return CatalogIndexStatus{}
	}

	cfg := s.currentIndexConfig()
	cov := s.coverageSnapshot(s.now())
	if s.indexer == nil {
		return CatalogIndexStatus{
			Enabled:  cfg.Enabled && s.policy.maxTTL() > 0,
			Coverage: cov,
		}
	}

	st := s.indexer.status(cfg, cov)
	st.ObjectTimes = s.objectTimes.snapshot()

	return st
}

// SubscribeIndexStatus registers fn to run whenever the background catalog
// indexer transitions status (running, lease ownership, stage, rate limit, or
// error). Callers must not invoke Store.Close synchronously inside fn.
func (s *Store) SubscribeIndexStatus(fn func()) (unsubscribe func()) {
	if s == nil || fn == nil {
		return func() {}
	}

	return s.indexStatusSubs.subscribe(&s.mu, fn)
}

func (s *Store) notifyIndexStatusSubscribers() {
	s.mu.RLock()
	closed := s.closed
	subs := s.indexStatusSubs.snapshotLocked()
	s.mu.RUnlock()

	if closed || s.ctx.Err() != nil {
		return
	}

	for _, fn := range subs {
		fn()
	}
}

// DefaultProject returns the configured default GCP project ID.
func (s *Store) DefaultProject() string {
	return s.opts.DefaultProject
}

// DefaultDataset returns the configured default BigQuery dataset ID.
func (s *Store) DefaultDataset() string {
	return s.opts.DefaultDataset
}

// BigQueryAPIEnabled reports whether live BigQuery REST metadata fetching is
// enabled on this store.
func (s *Store) BigQueryAPIEnabled() bool {
	return s.opts.BigQueryAPIEnabled
}

// EffectiveCacheTTL returns the effective metadata cache TTL for project,
// applying any configured per-project TTL extension over CacheTTLSeconds.
func (s *Store) EffectiveCacheTTL(project string) time.Duration {
	return s.policy.ttlForProject(project)
}

func (s *Store) ttlForProject(project string) time.Duration {
	return s.policy.ttlForProject(project)
}

// CostGeneration returns a monotonically increasing counter bumped whenever
// table metadata, table sizes/partitioning, or dry-run caches/pending/error
// entries mutate in this Store.
func (s *Store) CostGeneration() uint64 {
	if s == nil {
		return 0
	}

	return s.costGen.Load()
}

// ClearNegativeCache clears transient in-memory negative lookup backoffs so
// newly created external BigQuery datasets and tables can be rechecked immediately.
func (s *Store) ClearNegativeCache() {
	s.mu.Lock()
	clear(s.negCache)
	clear(s.liveRecheckAt)
	s.liveSearchRateLimitUntil = time.Time{}
	clear(s.dryRunNeg)
	s.bumpDryRunGenLocked()
	clear(s.pendingPartitionHints)
	clear(s.viewProbeNeg)
	s.extMeta.retryAt = time.Time{}
	s.extMeta.failures = 0
	s.extMeta.checked = nil
	s.extMeta.retryAfterLoad = s.extMeta.loading
	clear(s.models.neg)
	clear(s.routines.neg)
	s.invalidateDiskMissesLocked()
	s.mu.Unlock()

	s.maybeRetryExternalMetadataLoad()
}

func (s *Store) runPeriodicPruner() {
	defer s.wg.Done()

	interval := s.pruneInterval
	if interval <= 0 {
		interval = defaultPruneInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.PruneExpired()
		}
	}
}

// PruneExpired evicts expired metadata entries from both in-memory maps and the
// persistent SQLite disk cache, and removes any temporary (_-prefixed) datasets
// from disk storage.
func (s *Store) PruneExpired() {
	now := s.now()

	s.mu.Lock()
	s.pruneMemoryLocked(now)
	s.mu.Unlock()

	if s.disk != nil {
		s.disk.pruneNow(now)
	}
}

func (s *Store) pruneMemoryLocked(now time.Time) {
	prunedMem := false
	for key, entry := range s.mem {
		if s.isMemEntryExpiredLocked(entry, now) {
			s.deleteMemEntryLocked(key)
			prunedMem = true
		}
	}
	if prunedMem && len(s.memOrder) > 2*s.memLimit() {
		s.compactMemOrderLocked()
	}

	s.pruneProjectCacheLocked(now)
	for k, list := range s.objectLists {
		if s.objectListExpiredLocked(list, now) {
			s.deleteMemoryObjectListLocked(k, list)
		}
	}

	for projLower, entry := range s.datasetLists {
		ttl := s.policy.ttlForProject(projLower)
		if ttl > 0 && now.Sub(entry.loadedAt) > ttl {
			delete(s.datasetLists, projLower)
		}
	}

	for key, entry := range s.tableLists {
		projLower := tableListProjectLower(key)
		ttl := s.policy.ttlForProject(projLower)
		if ttl > 0 && now.Sub(entry.loadedAt) > ttl {
			delete(s.tableLists, key)
		}
	}

	pruneExpiredNegMap(s.negCache, now)

	for key, checkedAt := range s.liveRecheckAt {
		if now.Sub(checkedAt) >= liveListRecheckCooldown {
			delete(s.liveRecheckAt, key)
		}
	}

	s.pruneSemanticRecheckLocked(now)
	s.pruneModelMemoryLocked(now)
	s.pruneDryRunMemoryLocked(now)
	s.pruneDiskMissesLocked(now)
}

func (s *Store) pruneProjectCacheLocked(now time.Time) {
	for projLower, entry := range s.projects {
		ttl := s.policy.ttlForProject(projLower)
		if ttl <= 0 {
			continue
		}

		projRetention := max(ttl, s.indexCfg.RetentionTTL)
		if projRetention <= 0 {
			continue
		}

		if now.Sub(entry.loadedAt) > projRetention {
			delete(s.projects, projLower)
		}
	}
}

func (s *Store) pruneModelMemoryLocked(now time.Time) {
	s.models.pruneLocked(s, now)
	s.routines.pruneLocked(s, now)
}

func (s *Store) pruneSemanticRecheckLocked(now time.Time) {
	if s.maxSemanticRecheckWindow <= 0 {
		return
	}

	for key, checkedAt := range s.semanticRecheckAt {
		if now.Sub(checkedAt) >= s.maxSemanticRecheckWindow {
			delete(s.semanticRecheckAt, key)
		}
	}
}

func (s *Store) pruneDryRunMemoryLocked(now time.Time) {
	changed := s.evictExpiredDryRunsLocked(now)

	for key, neg := range s.dryRunNeg {
		if !now.Before(neg.retryAt) {
			delete(s.dryRunNeg, key)
			changed = true
		}
	}

	if changed {
		s.bumpDryRunGenLocked()
	}

	for key, hint := range s.pendingPartitionHints {
		if now.Sub(hint.recordedAt) > dryRunCacheTTL {
			delete(s.pendingPartitionHints, key)
		}
	}

	pruneExpiredNegMap(s.viewProbeNeg, now)
}

// PutTable pins a copy of meta in the in-memory cache. The store logs
// a warning and keeps the previous entry if the static budget is full.
func (s *Store) PutTable(meta *TableMeta) {
	if meta == nil {
		return
	}

	s.putStaticCopy(meta)
}

func (s *Store) memLimit() int {
	if s.maxMemTables > 0 {
		return s.maxMemTables
	}

	return maxMemTables
}

func (s *Store) putLocked(meta *TableMeta, fetchedAt time.Time, static bool) {
	key := meta.Ref.IdentityKey()
	if key == "" {
		return
	}

	if !static {
		meta, _ = s.externalOverlayLocked(meta)
	}

	prev, existed := s.mem[key]
	// An in-flight refresh must never replace a newly pinned schema.
	if existed && prev.static && !static {
		return
	}
	wasDynamic := existed && !prev.static
	limit := s.memLimit()

	if !static && !wasDynamic && s.memDynamic >= limit {
		s.evictMemForSpaceLocked(s.now())
	}

	var seq uint64
	if !static {
		s.memSeq++
		seq = s.memSeq
		if !wasDynamic {
			s.memDynamic++
		}
		s.memOrder = append(s.memOrder, memOrderEntry{key: key, seq: seq})
		if len(s.memOrder) > 2*limit {
			s.compactMemOrderLocked()
		}
	} else if wasDynamic && s.memDynamic > 0 {
		s.memDynamic--
	}

	if !existed {
		folded := strings.ToLower(key)
		s.memLower[folded] = append(s.memLower[folded], key)
	}
	s.mem[key] = cacheEntry{key: key, meta: meta, fetchedAt: fetchedAt, static: static, seq: seq}
	s.costGen.Add(1)
}

func (s *Store) evictMemForSpaceLocked(now time.Time) {
	limit := s.memLimit()

	for key, entry := range s.mem {
		if s.isMemEntryExpiredLocked(entry, now) {
			s.deleteMemEntryLocked(key)
		}
	}

	for s.memDynamic >= limit && len(s.memOrder) > 0 {
		slot := s.memOrder[0]
		s.memOrder = s.memOrder[1:]
		if entry, ok := s.mem[slot.key]; ok && !entry.static && entry.seq == slot.seq {
			s.deleteMemEntryLocked(slot.key)
		}
	}

	if s.memDynamic >= limit {
		s.evictOldestDynamicMemLocked()
	}

	if cap(s.memOrder) > 4*limit {
		s.compactMemOrderLocked()
	}
}

func (s *Store) evictOldestDynamicMemLocked() {
	var (
		victimKey string
		victimAt  time.Time
		hasVictim bool
	)

	for key, entry := range s.mem {
		if entry.static {
			continue
		}

		if !hasVictim || entry.fetchedAt.Before(victimAt) || (entry.fetchedAt.Equal(victimAt) && key < victimKey) {
			victimKey = key
			victimAt = entry.fetchedAt
			hasVictim = true
		}
	}

	if hasVictim {
		s.deleteMemEntryLocked(victimKey)
	}
}

func (s *Store) compactMemOrderLocked() {
	live := make([]memOrderEntry, 0, s.memDynamic)
	for _, slot := range s.memOrder {
		if entry, ok := s.mem[slot.key]; ok && !entry.static && entry.seq == slot.seq {
			live = append(live, slot)
		}
	}

	s.memOrder = live
}

func (s *Store) isMemEntryExpiredLocked(entry cacheEntry, now time.Time) bool {
	if entry.static || entry.fetchedAt.IsZero() || entry.meta == nil {
		return false
	}

	ttl := s.policy.ttlForProject(entry.meta.Ref.Project)
	if ttl <= 0 {
		return false
	}

	return now.Sub(entry.fetchedAt) > ttl
}

// GetTable returns an owned copy. It accepts a case-insensitive match
// when the cache contains only one spelling. For SQL resolution use
// BorrowTable, which requires matching dataset and table names.
func (s *Store) GetTable(ref TableRef) (*TableMeta, bool) {
	meta, ok := s.lookupTable(ref, true)
	return meta.Clone(), ok
}

// BorrowTable looks up metadata without waiting for network I/O. On a
// cache miss it schedules an asynchronous fetch if the API is enabled.
// The returned table and its nested data are read-only. Call Clone before
// making changes, or use GetTable for an owned result.
func (s *Store) BorrowTable(ref TableRef) (*TableMeta, bool) {
	return s.lookupTable(ref, false)
}

// BorrowTableFolded is BorrowTable with an unambiguous case-insensitive
// fallback on dataset and table names, matching GetTable's resolution
// without cloning the cached metadata. Exact dataset and table matches
// take precedence; a folded match is returned only when the cache holds
// a single spelling.
func (s *Store) BorrowTableFolded(ref TableRef) (*TableMeta, bool) {
	return s.lookupTable(ref, true)
}

func (s *Store) lookupTable(ref TableRef, allowFold bool) (*TableMeta, bool) {
	s.getTableCalls.Add(1)

	resolved := ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if resolved.Table == "" {
		return nil, false
	}

	if entry, ok := s.cachedTable(resolved, allowFold); ok {
		meta := entry.meta
		if !entry.static {
			actual := resolved
			if meta != nil && meta.Ref.IsComplete() {
				actual = meta.Ref
			}

			if s.isStaleFetch(entry.fetchedAt) {
				s.enqueueFetchIfNeeded(actual)
			}

			if meta != nil {
				s.maybeRetryExternalMetadataLoad()
				if upgraded, ok := s.tryUpgradeCachedSync(actual, meta); ok {
					meta = upgraded
				}
			}

			s.enqueueViewProbeIfNeeded(meta)
			s.maybeEnqueueSiblingDatasetPrefetch(actual)
			s.recordCoalescedDatasetHit(actual.Project, actual.Dataset)
		}

		return meta, true
	}

	if meta, ok := s.tryLoadDiskCache(resolved, allowFold); ok {
		s.maybeEnqueueSiblingDatasetPrefetch(resolved)
		s.recordCoalescedDatasetHit(resolved.Project, resolved.Dataset)

		return meta, true
	}

	s.enqueueFetchIfNeeded(resolved)
	s.maybeEnqueueSiblingDatasetPrefetch(resolved)

	return nil, false
}

func (s *Store) maybeEnqueueSiblingDatasetPrefetch(ref TableRef) {
	if s.indexer == nil || !s.indexer.activeAtomic.Load() || !ref.IsComplete() || isTempDataset(ref.Dataset) {
		return
	}

	dsKey := strings.ToLower(ref.Project + "." + ref.Dataset)
	s.mu.RLock()
	enabled := s.indexCfg.Enabled
	_, hasMem := s.tableLists[dsKey]
	s.mu.RUnlock()

	if !enabled || hasMem {
		return
	}

	if !s.indexer.allowSiblingPrefetch(dsKey, s.now()) {
		return
	}

	s.indexer.enqueuePrefetch(IndexScope{Project: ref.Project, Dataset: ref.Dataset})
}

// PeekTable borrows read-only metadata from memory. Like GetTable, it
// accepts a folded match when only one spelling is cached.
func (s *Store) PeekTable(ref TableRef) (*TableMeta, bool) {
	return s.borrowCachedTable(ref, true)
}

// BorrowCachedTable borrows read-only metadata with exact dataset and table
// spelling, ignoring project case. Like PeekTable, it never queries disk,
// updates lookup counters or schedules a fetch.
func (s *Store) BorrowCachedTable(ref TableRef) (*TableMeta, bool) {
	return s.borrowCachedTable(ref, false)
}

func (s *Store) borrowCachedTable(ref TableRef, allowFold bool) (*TableMeta, bool) {
	if s == nil {
		return nil, false
	}

	resolved := ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if resolved.Table == "" {
		return nil, false
	}

	entry, ok := s.cachedTable(resolved, allowFold)
	if !ok {
		return nil, false
	}

	return entry.meta, true
}

func (s *Store) getEntryFromMemory(ref TableRef) (cacheEntry, bool) {
	return s.cachedTable(ref, false)
}

func (s *Store) cachedTable(ref TableRef, allowFold bool) (cacheEntry, bool) {
	now := s.now()

	s.mu.RLock()
	entry, _, ok := s.getEntryFromMemoryLocked(ref, now)
	if !ok && allowFold {
		var keys []string
		var buf [tableRefStackBufLen]byte
		if key := stackTableKey(buf[:0], ref, true); key != nil {
			keys = s.memLower[string(key)]
		} else {
			keys = s.memLower[ref.NormalizedKey()]
		}
		if len(keys) == 1 {
			entry, ok = s.mem[keys[0]]
			if ok && s.isMemEntryExpiredLocked(entry, now) {
				entry, ok = cacheEntry{}, false
			}
		}
	}
	s.mu.RUnlock()

	return entry, ok
}

func (s *Store) tryLoadDiskCache(ref TableRef, allowFold bool) (*TableMeta, bool) {
	if s.disk == nil || !ref.IsComplete() || isTempDataset(ref.Dataset) {
		return nil, false
	}

	if s.ttlForProject(ref.Project) <= 0 {
		return nil, false
	}

	now := s.now()
	gen, skip := s.recentDiskMissRef(ref, now, allowFold)
	if skip {
		return nil, false
	}

	meta, fetchedAt, ok := s.disk.getTable(ref, now)
	if !ok {
		s.recordDiskMiss(diskMissKey(ref), gen, now, TableRef{})

		return nil, false
	}

	// SQLite stores one row per folded spelling. Remember which spelling
	// exists so only other exact lookups skip this row.
	if meta.Ref.Dataset != ref.Dataset || meta.Ref.Table != ref.Table {
		if !allowFold {
			s.recordDiskMiss(diskMissKey(ref), gen, now, meta.Ref)
			return nil, false
		}
		s.mu.RLock()
		keys := s.memLower[ref.NormalizedKey()]
		ambiguous := len(keys) > 1 || (len(keys) == 1 && keys[0] != meta.Ref.IdentityKey())
		s.mu.RUnlock()
		if ambiguous {
			return nil, false
		}
	}
	s.maybeRetryExternalMetadataLoad()
	meta = s.externalOverlay(meta)
	s.cacheDiskRead(meta, fetchedAt, gen)

	if s.isStaleFetch(fetchedAt) {
		actual := ref
		if meta != nil && meta.Ref.IsComplete() {
			actual = meta.Ref
		}

		s.enqueueFetchIfNeeded(actual)
	}

	s.enqueueViewProbeIfNeeded(meta)

	return meta, true
}

// tryUpgradeCachedSync applies the loaded external layout to the in-memory
// entry for ref, cur being the entry's metadata as last read. An entry the
// layout already shaped is left alone: putLocked applies the layout to every
// entry entering memory, and each snapshot load reapplies it to them all.
func (s *Store) tryUpgradeCachedSync(ref TableRef, cur *TableMeta) (*TableMeta, bool) {
	if !s.layoutSourcesConfigured() || cur == nil || cur.PartitionSource == PartitionSourceExternal {
		return nil, false
	}

	s.mu.RLock()
	_, wouldChange := s.externalOverlayLocked(cur)
	s.mu.RUnlock()

	if !wouldChange {
		return nil, false
	}

	var (
		upgraded  *TableMeta
		fetchedAt time.Time
		changed   bool
	)

	now := s.now()
	s.mu.Lock()
	if !s.closed && s.hasExternalMetadataEntriesLocked() {
		if entry, exactKey, ok := s.getEntryFromMemoryLocked(ref, now); ok {
			upgraded, fetchedAt, changed = s.tryUpgradeWithExternalMetaSyncLocked(entry, exactKey)
			if changed {
				s.broadcastViewProbeDoneLocked()
			}
		}
	}
	s.mu.Unlock()

	if !changed || upgraded == nil {
		return nil, false
	}

	if upgraded.Type == TableTypeView {
		s.writeDiskCache(upgraded, fetchedAt)
	}

	return upgraded, true
}

// cacheDiskRead puts a row read from the disk cache into memory unless the
// disk generation moved since gen, taken before the read. A move means a
// table was removed after a 404, or a newer row written, while the read ran;
// either way the row read may be gone or outdated, so it stays out of memory.
// The read's own caller still gets the row, since its lookup began first.
func (s *Store) cacheDiskRead(meta *TableMeta, fetchedAt time.Time, gen uint64) {
	if s.afterDiskRead != nil {
		s.afterDiskRead(meta.Ref)
	}

	key := meta.Ref.IdentityKey()
	now := s.now()

	s.mu.Lock()
	if gen == s.diskGen {
		if neg, hasNeg := s.negCache[key]; !hasNeg || !now.Before(neg.retryAt) {
			s.putLocked(meta, fetchedAt, false)
		}
	}
	s.mu.Unlock()
}

// diskGeneration returns the current disk generation, to take before a disk
// read that cacheDiskRead will store.
func (s *Store) diskGeneration() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.diskGen
}

func (s *Store) enqueueFetchIfNeeded(ref TableRef) {
	s.enqueueFetch(ref, false)
}

// enqueueFetch reserves a fetch without blocking. Only an explicit
// RefreshTable can force a new fetch of a fresh entry.
func (s *Store) enqueueFetch(ref TableRef, force bool) fetchEnqueueResult {
	if !s.opts.BigQueryAPIEnabled || !ref.IsComplete() {
		return fetchNotNeeded
	}

	key := ref.IdentityKey()
	now := s.now()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return fetchStoreClosed
	}

	if _, pending := s.pending[key]; pending {
		s.mu.Unlock()

		return fetchAlreadyPending
	}

	// An earlier fetch may have published fresh metadata and cleared
	// pending since the caller saw a stale entry or a miss.
	if entry, ok := s.mem[key]; ok && (entry.static ||
		(!force && !s.isStaleFetch(entry.fetchedAt) && !s.isMemEntryExpiredLocked(entry, now))) {
		s.mu.Unlock()

		return fetchNotNeeded
	}

	if neg, hasNeg := s.negCache[key]; hasNeg && now.Before(neg.retryAt) {
		s.mu.Unlock()

		return fetchInBackoff
	}

	s.pending[key] = struct{}{}
	s.mu.Unlock()

	select {
	case s.fetchCh <- ref:
		s.fetchQueueFullWarned.Store(false)

		return fetchQueued
	default:
		s.mu.Lock()
		delete(s.pending, key)
		s.mu.Unlock()
		s.warnFetchQueueFull(ref)

		return fetchQueueFull
	}
}

func (s *Store) runWorker() {
	defer s.wg.Done()

	for {
		select {
		case <-s.ctx.Done():
			return
		case ref := <-s.fetchCh:
			if s.ctx.Err() != nil {
				return
			}

			s.processFetch(ref)
		}
	}
}

func (s *Store) processFetch(ref TableRef) {
	if strings.HasSuffix(ref.Table, "*") {
		s.processWildcardFetch(ref)
		return
	}

	fetchStarted := s.fetchStartTime()
	meta, err := s.rest.FetchTable(s.ctx, ref)
	fullName := ref.FullName()
	key := ref.IdentityKey()
	now := s.now()

	if err == nil && meta != nil {
		meta = meta.Clone()
		meta.Normalize(ref)
		s.writeDiskCache(meta, fetchStarted)
		s.healVPCBlockedIfNeeded(ref.Project, now)
		s.recordCoalescedDatasetHit(ref.Project, ref.Dataset)
	} else if errors.Is(err, ErrTableNotFound) && s.disk != nil && ref.IsComplete() {
		// Delete the disk rows before clearing pending or releasing s.mu so a
		// concurrent lookup cannot resurrect the deleted table from disk.
		s.disk.deleteTable(ref)
		s.disk.deleteLatestPartition(ref)
	}

	s.mu.Lock()
	delete(s.pending, key)
	enriched, probeMeta := s.applyTableFetchOutcomeLocked(ref, key, fullName, meta, err, fetchStarted, now)
	subs := s.snapshotUpdateSubscribersLocked()
	closed := s.closed
	s.broadcastFetchDoneLocked()
	if len(enriched) > 0 {
		s.broadcastViewProbeDoneLocked()
	}
	s.mu.Unlock()

	for _, upd := range enriched {
		if !upd.static {
			s.writeDiskCache(upd.meta, upd.fetchedAt)
		}
	}

	if !closed && s.ctx.Err() == nil && len(subs) > 0 {
		notifyUpdateSubscribers(subs, ref)
		for _, upd := range enriched {
			if upd.meta.Ref.IdentityKey() != ref.IdentityKey() {
				notifyUpdateSubscribers(subs, upd.meta.Ref)
			}
		}
	}

	if !closed && s.ctx.Err() == nil && probeMeta != nil {
		s.enqueueViewProbeIfNeeded(probeMeta)
	}
}

func (s *Store) applyTableFetchOutcomeLocked(
	ref TableRef,
	key, fullName string,
	meta *TableMeta,
	err error,
	fetchStarted, now time.Time,
) ([]enrichedTableUpdate, *TableMeta) {
	switch {
	case err == nil && meta != nil:
		delete(s.negCache, key)
		s.putLocked(meta, fetchStarted, false)
		s.invalidateDiskMissForLocked(ref)
		enriched := s.applyPendingPartitionHintsLocked(now)
		cur, _ := s.getFromMemoryLocked(ref, now)

		return enriched, cur
	case !errors.Is(err, context.Canceled):
		s.logger.Warn("bigquery table metadata fetch failed", slog.String("table", fullName), slog.Any("error", err))
		s.recordNegativeLocked(key)
		if errors.Is(err, ErrTableNotFound) {
			if entry, memKey, ok := s.getEntryFromMemoryLocked(ref, now); ok && !entry.static {
				s.deleteMemEntryLocked(memKey)
			}
			delete(s.latestParts, ref.NormalizedKey())
			s.invalidateDiskMissForLocked(ref)
		}

		return s.applyPendingPartitionHintsLocked(now), nil
	default:
		return nil, nil
	}
}

func (s *Store) processWildcardFetch(wildcardRef TableRef) {
	fullName := wildcardRef.FullName()
	key := wildcardRef.IdentityKey()
	prefix := strings.TrimSuffix(wildcardRef.Table, "*")
	listStarted := s.now()
	summaries, err := s.rest.ListTables(s.ctx, wildcardRef.Project, wildcardRef.Dataset)

	var (
		meta         *TableMeta
		fetchErr     = err
		fetchStarted time.Time
	)

	if err == nil {
		s.cacheWildcardTableList(wildcardRef.Project, wildcardRef.Dataset, summaries, listStarted)
		s.healVPCBlockedIfNeeded(wildcardRef.Project, listStarted)
		s.recordCoalescedDatasetHit(wildcardRef.Project, wildcardRef.Dataset)

		if matchRef, matched := pickWildcardSummaryRef(summaries, prefix); matched {
			fetchStarted = s.fetchStartTime()
			meta, fetchErr = s.rest.FetchTable(s.ctx, matchRef)
			if fetchErr == nil && meta != nil {
				meta = meta.Clone()
				meta.Normalize(matchRef)
				s.writeDiskCache(meta, fetchStarted)
			}
		} else {
			fetchErr = ErrTableNotFound
		}
	}

	s.mu.Lock()
	delete(s.pending, key)

	switch {
	case fetchErr == nil && meta != nil:
		delete(s.negCache, key)
		s.putLocked(meta, fetchStarted, false)
		s.invalidateDiskMissForLocked(wildcardRef)
	case !errors.Is(fetchErr, context.Canceled):
		s.logger.Warn("bigquery wildcard table fetch failed", slog.String("table", fullName), slog.Any("error", fetchErr))
		s.recordNegativeLocked(key)
	}

	subs := s.snapshotUpdateSubscribersLocked()
	closed := s.closed
	s.broadcastFetchDoneLocked()
	s.mu.Unlock()

	if !closed && s.ctx.Err() == nil && len(subs) > 0 {
		notifyUpdateSubscribers(subs, wildcardRef)
	}
}

func (s *Store) cacheWildcardTableList(project, dataset string, summaries []TableSummary, now time.Time) {
	dsKey := strings.ToLower(project + "." + dataset)
	s.mu.Lock()
	s.putTableListLocked(dsKey, summaries, now, false)
	s.mu.Unlock()

	if s.disk == nil {
		return
	}

	s.disk.putTableList(project, dataset, summaries, now)
	if newestNS := tableSummariesNewestTableNS(summaries); newestNS > 0 {
		s.disk.updateDatasetNewestTableNS(project, dataset, newestNS, now)
	}
}

func pickWildcardSummaryRef(summaries []TableSummary, prefix string) (TableRef, bool) {
	sorted := slices.Clone(summaries)
	slices.SortFunc(sorted, func(a, b TableSummary) int {
		return strings.Compare(a.Ref.FullName(), b.Ref.FullName())
	})

	for _, ts := range sorted {
		if strings.HasPrefix(ts.Ref.Table, prefix) {
			return ts.Ref, true
		}
	}

	return TableRef{}, false
}

func (s *Store) recordNegativeLocked(key string) {
	recordNegBackoff(s.negCache, key, s.now())
}

func recordNegBackoff(m map[string]negCacheEntry, key string, now time.Time) {
	recordNegBackoffStatus(m, key, now, false)
}

func recordNegBackoffStatus(m map[string]negCacheEntry, key string, now time.Time, notFound bool) {
	ensureNegMapCapacity(m, key, now)

	entry := m[key]
	shift := min(entry.failures, 4)
	backoff := min(baseNegBackoff<<shift, maxNegBackoff)
	if entry.failures < 4 {
		entry.failures++
	}
	entry.retryAt = now.Add(backoff)
	entry.notFound = notFound
	m[key] = entry
}

func markNegNotFound(m map[string]negCacheEntry, key string, now time.Time) {
	ensureNegMapCapacity(m, key, now)
	m[key] = negCacheEntry{notFound: true}
}

func ensureNegMapCapacity(m map[string]negCacheEntry, key string, now time.Time) {
	if _, exists := m[key]; !exists && len(m) >= maxNegCacheEntries {
		pruneExpiredNegMap(m, now)
		if len(m) >= maxNegCacheEntries {
			evictEarliestNegEntry(m)
		}
	}
}

func isNegActive(m map[string]negCacheEntry, key string, now time.Time) bool {
	neg, ok := m[key]

	return ok && now.Before(neg.retryAt)
}

func isNegNotFound(m map[string]negCacheEntry, key string, now time.Time) bool {
	neg, ok := m[key]

	return ok && neg.notFound && (neg.retryAt.IsZero() || now.Before(neg.retryAt))
}

func pruneExpiredNegMap(m map[string]negCacheEntry, now time.Time) {
	for key, neg := range m {
		if !neg.retryAt.IsZero() && !now.Before(neg.retryAt) {
			delete(m, key)
		}
	}
}

func evictEarliestNegEntry(m map[string]negCacheEntry) {
	var (
		victimKey string
		victimAt  time.Time
		hasVictim bool
	)

	for k, e := range m {
		if !hasVictim || e.retryAt.Before(victimAt) || (e.retryAt.Equal(victimAt) && k < victimKey) {
			victimKey = k
			victimAt = e.retryAt
			hasVictim = true
		}
	}

	if hasVictim {
		delete(m, victimKey)
	}
}

func (s *Store) broadcastFetchDoneLocked() {
	if s.fetchDoneCh != nil {
		close(s.fetchDoneCh)
		s.fetchDoneCh = make(chan struct{})
	}
}

func (s *Store) broadcastViewProbeDoneLocked() {
	if s.viewProbeDoneCh != nil {
		close(s.viewProbeDoneCh)
		s.viewProbeDoneCh = make(chan struct{})
	}
}

func (s *Store) broadcastViewProbeDoneIfLocked(cond bool) {
	if cond {
		s.broadcastViewProbeDoneLocked()
	}
}

// WaitForTable borrows read-only cached metadata for ref immediately if available, or
// waits up to maxWait (or until ctx is canceled) for an in-flight async
// BigQuery REST fetch to complete. It never blocks when BigQueryAPIEnabled is
// false or no fetch is pending. Dataset and table names are case-sensitive.
func (s *Store) WaitForTable(ctx context.Context, ref TableRef, maxWait time.Duration) (*TableMeta, bool) {
	resolved := ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if strings.HasSuffix(resolved.Table, "*") {
		return s.waitForWildcardTable(ctx, resolved, maxWait)
	}

	if meta, ok := s.BorrowTable(ref); ok || maxWait <= 0 {
		return meta, ok
	}

	key := resolved.IdentityKey()

	return waitForCond(ctx, maxWait, func() (*TableMeta, bool, bool, <-chan struct{}) {
		s.mu.RLock()
		if meta, ok := s.getFromMemoryLocked(resolved, s.now()); ok {
			s.mu.RUnlock()

			return meta, true, true, nil
		}
		_, pending := s.pending[key]
		ch := s.fetchDoneCh
		closed := s.closed
		s.mu.RUnlock()

		if !pending || closed || ch == nil {
			return nil, false, true, nil
		}

		return nil, false, false, ch
	})
}

func (s *Store) waitForWildcardTable(ctx context.Context, resolved TableRef, maxWait time.Duration) (*TableMeta, bool) {
	prefix := strings.TrimSuffix(resolved.Table, "*")
	if meta, ok := s.MatchWildcardTable(resolved.Project, resolved.Dataset, prefix); ok || maxWait <= 0 {
		return meta, ok
	}

	key := resolved.IdentityKey()

	return waitForCond(ctx, maxWait, func() (*TableMeta, bool, bool, <-chan struct{}) {
		if meta, ok := s.matchWildcardMemory(resolved.Project, resolved.Dataset, prefix); ok {
			return meta, true, true, nil
		}

		s.mu.RLock()
		_, pending := s.pending[key]
		ch := s.fetchDoneCh
		closed := s.closed
		s.mu.RUnlock()

		if !pending || closed || ch == nil {
			meta, ok := s.matchWildcardMemory(resolved.Project, resolved.Dataset, prefix)

			return meta, ok, true, nil
		}

		return nil, false, false, ch
	})
}

func (s *Store) matchWildcardMemory(project, dataset, tablePrefix string) (*TableMeta, bool) {
	tables := s.ListTables(project, dataset)
	for _, meta := range tables {
		if (dataset == "" || meta.Ref.Dataset == dataset) && strings.HasPrefix(meta.Ref.Table, tablePrefix) {
			return meta, true
		}
	}

	return nil, false
}

const tableRefStackBufLen = 256

func isASCIIString(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}

	return true
}

// stackTableKey builds an IdentityKey or NormalizedKey for direct map
// indexing. Longer names and Unicode case conversion use the string methods.
func stackTableKey(buf []byte, ref TableRef, fold bool) []byte {
	if fullNameLen(ref) > cap(buf) || !isASCIIString(ref.Project) ||
		!isASCIIString(ref.Dataset) || !isASCIIString(ref.Table) {
		return nil
	}
	key := appendFullName(buf, ref, fold)
	if !fold && ref.Project != "" && ref.Dataset != "" {
		putSegment(key, ref.Project, true)
	}
	return key
}

func (s *Store) getEntryFromMemoryLocked(ref TableRef, now time.Time) (cacheEntry, string, bool) {
	var entry cacheEntry
	var ok bool
	var buf [tableRefStackBufLen]byte
	if key := stackTableKey(buf[:0], ref, false); key != nil {
		entry, ok = s.mem[string(key)]
	} else {
		entry, ok = s.mem[ref.IdentityKey()]
	}
	if !ok || s.isMemEntryExpiredLocked(entry, now) {
		return cacheEntry{}, "", false
	}
	return entry, entry.key, true
}

func (s *Store) getFromMemoryLocked(ref TableRef, now time.Time) (*TableMeta, bool) {
	entry, _, ok := s.getEntryFromMemoryLocked(ref, now)
	if !ok {
		return nil, false
	}

	return entry.meta, true
}

// IsPending reports whether a fetch for any spelling of ref is pending.
// SQL lookups use IsTableFetchPending to distinguish case-sensitive names.
func (s *Store) IsPending(ref TableRef) bool {
	resolved := ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pendingFoldedLocked(resolved)
}

func (s *Store) pendingFoldedLocked(ref TableRef) bool {
	if len(s.pending) == 0 {
		return false
	}
	key := ref.IdentityKey()
	if _, ok := s.pending[key]; ok {
		return true
	}
	// The pending set is bounded by the fetch queue and active workers.
	for other := range s.pending {
		if strings.EqualFold(other, key) {
			return true
		}
	}
	return false
}

// IsTableFetchPending reports whether a fetch for this exact dataset and
// table is queued or in flight.
func (s *Store) IsTableFetchPending(ref TableRef) bool {
	resolved := ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.pending) == 0 {
		return false
	}
	_, ok := s.pending[resolved.IdentityKey()]
	return ok
}

// IsAnyPending reports whether an asynchronous fetch for ref is currently
// queued or in flight as a table, model, or routine.
func (s *Store) IsAnyPending(ref TableRef) bool {
	return s.IsTableFetchPending(ref) || s.IsModelPending(ref) || s.IsRoutinePending(ref)
}

// ListCachedTables returns sorted, owned copies of all live tables in memory.
func (s *Store) ListCachedTables() []*TableMeta {
	now := s.now()

	s.mu.RLock()
	out := make([]*TableMeta, 0, len(s.mem))
	for _, entry := range s.mem {
		if !s.isMemEntryExpiredLocked(entry, now) {
			out = append(out, entry.meta)
		}
	}
	s.mu.RUnlock()

	for i, meta := range out {
		out[i] = meta.Clone()
	}
	slices.SortFunc(out, func(a, b *TableMeta) int {
		return strings.Compare(a.Ref.FullName(), b.Ref.FullName())
	})

	return out
}

// ListDatasets returns distinct sorted dataset names present in the store,
// optionally filtered by project (case-insensitive when non-empty).
func (s *Store) ListDatasets(project string) []string {
	now := s.now()

	s.mu.RLock()
	seen := make(map[string]struct{})
	for _, entry := range s.mem {
		if s.isMemEntryExpiredLocked(entry, now) {
			continue
		}

		ref := entry.meta.Ref
		if ref.Dataset == "" {
			continue
		}

		if project != "" && !strings.EqualFold(ref.Project, project) {
			continue
		}

		seen[ref.Dataset] = struct{}{}
	}
	s.mu.RUnlock()

	out := make([]string, 0, len(seen))
	for ds := range seen {
		out = append(out, ds)
	}

	slices.Sort(out)

	return out
}

// ListTables returns sorted read-only cached tables matching project and dataset
// (case-insensitive when non-empty).
func (s *Store) ListTables(project, dataset string) []*TableMeta {
	now := s.now()

	s.mu.RLock()
	var out []*TableMeta
	for _, entry := range s.mem {
		if s.isMemEntryExpiredLocked(entry, now) {
			continue
		}

		ref := entry.meta.Ref
		if project != "" && !strings.EqualFold(ref.Project, project) {
			continue
		}

		if dataset != "" && !strings.EqualFold(ref.Dataset, dataset) {
			continue
		}

		out = append(out, entry.meta)
	}
	s.mu.RUnlock()

	slices.SortFunc(out, func(a, b *TableMeta) int {
		return strings.Compare(a.Ref.FullName(), b.Ref.FullName())
	})

	return out
}

// MatchWildcardTable borrows a read-only cached table in (project, dataset)
// whose table name begins with tablePrefix, falling back to the persistent disk
// cache or enqueuing an asynchronous BigQuery discovery fetch on cache miss.
// Dataset and prefix matching are case-sensitive.
func (s *Store) MatchWildcardTable(project, dataset, tablePrefix string) (*TableMeta, bool) {
	resolved := TableRef{Project: project, Dataset: dataset}.WithDefaults(
		s.opts.DefaultProject,
		s.opts.DefaultDataset,
	)

	if meta, ok := s.matchWildcardMemory(resolved.Project, resolved.Dataset, tablePrefix); ok {
		return meta, true
	}

	if s.disk != nil && resolved.Project != "" && resolved.Dataset != "" &&
		!isTempDataset(resolved.Dataset) && s.ttlForProject(resolved.Project) > 0 {
		now := s.now()
		gen := s.diskGeneration()
		if meta, fetchedAt, ok := s.disk.matchWildcardTable(resolved.Project, resolved.Dataset, tablePrefix, now); ok {
			if s.afterDiskRead != nil {
				s.afterDiskRead(meta.Ref)
			}

			if s.acceptWildcardDiskMatch(meta, fetchedAt, gen, resolved, tablePrefix, now) {
				return meta, true
			}
		}
	}

	if resolved.Project != "" && resolved.Dataset != "" {
		s.enqueueFetchIfNeeded(TableRef{
			Project: resolved.Project,
			Dataset: resolved.Dataset,
			Table:   tablePrefix + "*",
		})
	}

	return nil, false
}

func (s *Store) acceptWildcardDiskMatch(
	meta *TableMeta,
	fetchedAt time.Time,
	gen uint64,
	resolved TableRef,
	tablePrefix string,
	now time.Time,
) bool {
	if s.isStaleFetch(fetchedAt) {
		return false
	}

	tableKey := meta.Ref.IdentityKey()
	wildcardKey := (TableRef{
		Project: resolved.Project,
		Dataset: resolved.Dataset,
		Table:   tablePrefix + "*",
	}).IdentityKey()

	s.mu.Lock()
	defer s.mu.Unlock()

	if gen != s.diskGen {
		return false
	}

	if neg, hasNeg := s.negCache[tableKey]; hasNeg && now.Before(neg.retryAt) {
		return false
	}

	if neg, hasNeg := s.negCache[wildcardKey]; hasNeg && now.Before(neg.retryAt) {
		return false
	}

	s.putLocked(meta, fetchedAt, false)

	return true
}

// SuggestTableName returns the closest cached table name for mistyped path parts,
// or an empty string if no reasonable suggestion exists. A table matches by
// its name, dataset.table or full name, in any letter case, within
// maxSuggestDist edits; among equally close tables the smallest full name
// wins.
//
// Analysis asks for a suggestion at every missed table on every pass, so
// the scan reads the cached tables in place, stops each distance once it
// exceeds the best so far, and allocates nothing for ASCII names.
func (s *Store) SuggestTableName(parts []string) string {
	if len(parts) == 0 {
		return ""
	}

	m := newSuggestMatcher(suggestTarget(parts))
	now := s.now()

	var (
		best     TableRef
		bestDist = maxSuggestDist + 1
	)

	s.mu.RLock()
	for _, entry := range s.mem {
		if entry.meta == nil || s.isMemEntryExpiredLocked(entry, now) {
			continue
		}

		ref := entry.meta.Ref
		d := m.refDistance(ref, bestDist)
		if d < bestDist || (d == bestDist && d <= maxSuggestDist && fullNameLess(ref, best)) {
			best, bestDist = ref, d
		}
	}
	s.mu.RUnlock()

	if bestDist > maxSuggestDist {
		return ""
	}

	return best.FullName()
}

func (s *Store) loadSchemaDirs() {
	seen := make(map[string]bool)
	for _, rawDir := range s.opts.SchemaDirs {
		dir := filepath.Clean(rawDir)
		if seen[dir] {
			continue
		}
		if len(seen) >= maxSchemaRoots {
			s.staticLimit(fmt.Errorf("schema directory limit reached, skipping %q and remaining roots (max_roots=%d)", dir, maxSchemaRoots))
			return
		}
		seen[dir] = true
		info, err := os.Stat(dir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				s.logger.Warn("skipping unreadable schema_dir", slog.String("dir", dir), slog.Any("error", err))
			}

			continue
		}

		if !info.IsDir() {
			continue
		}

		s.walkSchemaDir(dir)
	}
}

// schemaDirLimits bound a schema_dirs walk: a directory set to a
// repository root must not walk its dependency trees or every file in it.
// Schema files sit at most two folders deep (<project>/<dataset>/<table>.json).
var schemaDirLimits = fsbound.Limits{MaxEntries: 100_000, MaxDepth: 8}

// maxSchemaFileBytes caps one schema file; a 10,000-column table is about
// 2 MiB of JSON.
const maxSchemaFileBytes = 8 << 20

func (s *Store) walkSchemaDir(root string) {
	truncated, err := fsbound.Walk(root, schemaDirLimits, func(path string, d fs.DirEntry) error {
		if strings.HasSuffix(strings.ToLower(d.Name()), ".json") {
			s.loadSchemaFile(root, path)
		}

		return nil
	})
	if err != nil {
		s.logger.Warn("skipping schema_dir walk failure", slog.String("dir", root), slog.Any("error", err))
	}

	if truncated {
		s.staticLimit(fmt.Errorf("schema_dir walk stopped at its limit in %q (max_entries=%d, max_depth=%d)",
			root, schemaDirLimits.MaxEntries, schemaDirLimits.MaxDepth))
	}
}

func (s *Store) loadSchemaFile(root, path string) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		s.logger.Warn("skipping schema file with invalid relative path", slog.String("path", path), slog.Any("error", err))

		return
	}

	fallbackRef := inferRefFromSchemaRelPath(rel).WithDefaults(
		s.opts.DefaultProject,
		s.opts.DefaultDataset,
	)

	data, err := fsbound.ReadFileNoFollow(path, maxSchemaFileBytes)
	if errors.Is(err, fsbound.ErrTooLarge) {
		s.staticLimit(fmt.Errorf("skipping schema file %q (max_file_bytes=%d): %w", path, maxSchemaFileBytes, err))
		return
	}
	if err != nil {
		s.logger.Warn("skipping unreadable schema file", slog.String("path", path), slog.Any("error", err))

		return
	}

	meta, err := DecodeTableJSON(data, fallbackRef)
	if err != nil {
		s.logger.Warn("skipping corrupt schema file", slog.String("path", path), slog.Any("error", err))

		return
	}

	if meta.Ref.Table != "" {
		s.putStatic(meta)
	}
}

func inferRefFromSchemaRelPath(rel string) TableRef {
	slashRel := filepath.ToSlash(rel)
	parts := strings.Split(slashRel, "/")
	if len(parts) == 3 {
		return TableRef{
			Project: parts[0],
			Dataset: parts[1],
			Table:   trimJSONSuffix(parts[2]),
		}
	}

	base := trimJSONSuffix(filepath.Base(rel))
	if ref, err := ParseTableRef(base); err == nil && ref.IsComplete() {
		return ref
	}

	return TableRef{Table: base}
}

func trimJSONSuffix(name string) string {
	if len(name) >= 5 && strings.EqualFold(name[len(name)-5:], ".json") {
		return name[:len(name)-5]
	}

	return name
}

func (s *Store) writeDiskCache(meta *TableMeta, now time.Time) {
	if s.disk == nil || meta == nil || !meta.Ref.IsComplete() || isTempDataset(meta.Ref.Dataset) {
		return
	}

	s.disk.putTable(meta, now)
	if newestNS := tableMetaNewestTableNS(meta); newestNS > 0 {
		s.disk.updateDatasetNewestTableNS(meta.Ref.Project, meta.Ref.Dataset, newestNS, now)
	}
	s.invalidateDiskMissFor(meta.Ref)
}

func levenshtein(a, b string) int {
	ra := []rune(a)
	rb := []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}

	if len(rb) == 0 {
		return len(ra)
	}

	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)

	for j := range prev {
		prev[j] = j
	}

	for i, ca := range ra {
		curr[0] = i + 1
		for j, cb := range rb {
			cost := 1
			if ca == cb {
				cost = 0
			}

			curr[j+1] = min(prev[j+1]+1, curr[j]+1, prev[j]+cost)
		}

		copy(prev, curr)
	}

	return prev[len(rb)]
}
