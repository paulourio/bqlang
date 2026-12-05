package catalog

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxPrefetchHints          = 64
	maxIndexerWorkers         = 8
	indexRateLimitBaseBackoff = 30 * time.Second
	indexRateLimitMaxBackoff  = 5 * time.Minute
	forbiddenTombstoneTTL     = 24 * time.Hour
	indexerIdlePollInterval   = 15 * time.Second
)

var indexerOwnerSeq atomic.Uint64

func newIndexerOwnerID() string {
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])

	return fmt.Sprintf("pid%d-seq%d-%s", os.Getpid(), indexerOwnerSeq.Add(1), hex.EncodeToString(rnd[:]))
}

// indexRateLimiter implements a stdlib-only token bucket honoring ctx cancellation.
type indexRateLimiter struct {
	mu       sync.Mutex
	rps      float64
	burst    float64
	tokens   float64
	lastTick time.Time
}

func newIndexRateLimiter(rps float64) *indexRateLimiter {
	if rps <= 0 {
		rps = defaultIndexMaxRequestsPerSec
	}

	burst := math.Max(1, math.Min(math.Ceil(rps), 4))

	return &indexRateLimiter{
		rps:      rps,
		burst:    burst,
		tokens:   burst,
		lastTick: time.Now(),
	}
}

func (l *indexRateLimiter) setRate(rps float64) {
	if rps <= 0 {
		rps = defaultIndexMaxRequestsPerSec
	}

	burst := math.Max(1, math.Min(math.Ceil(rps), 4))

	l.mu.Lock()
	l.rps = rps
	l.burst = burst
	if l.tokens > burst {
		l.tokens = burst
	}
	l.mu.Unlock()
}

func (l *indexRateLimiter) wait(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		l.mu.Lock()
		if l.rps >= 1000 {
			l.mu.Unlock()

			return nil
		}

		now := time.Now()
		elapsed := now.Sub(l.lastTick).Seconds()
		if elapsed > 0 {
			l.tokens = math.Min(l.burst, l.tokens+elapsed*l.rps)
			l.lastTick = now
		}

		if l.tokens >= 1.0 {
			l.tokens -= 1.0
			l.mu.Unlock()

			return nil
		}

		waitSec := (1.0 - l.tokens) / l.rps
		l.mu.Unlock()

		delay := max(time.Duration(waitSec*float64(time.Second)), time.Millisecond)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()

			return ctx.Err()
		case <-timer.C:
		}
	}
}

type prefetchQueueKey struct {
	projectLower string
	datasetLower string
}

type catalogIndexer struct {
	store   *Store
	ownerID string

	leaseTTL       time.Duration
	leaseHeartbeat time.Duration
	idlePoll       time.Duration

	mu                  sync.Mutex
	started             bool
	running             bool
	leaseHeld           bool
	lastLeaseRenew      time.Time
	stage               string
	activeSource        SearchSource
	lastFullIndexAt     time.Time
	rateLimited         bool
	rateLimitFailures   int
	rateLimitUntil      time.Time
	lastError           string
	lastErrorAt         time.Time
	excludedProjectsCnt int

	prefetchQueue      []IndexScope
	prefetchIndex      map[prefetchQueueKey]int
	prefetchFullWarned bool

	limiter *indexRateLimiter
	wakeCh  chan struct{}
}

func newCatalogIndexer(store *Store) *catalogIndexer {
	return &catalogIndexer{
		store:          store,
		ownerID:        newIndexerOwnerID(),
		leaseTTL:       indexerLeaseTTL,
		leaseHeartbeat: indexerLeaseHeartbeat,
		idlePoll:       indexerIdlePollInterval,
		activeSource:   SearchSourceBigQueryList,
		prefetchIndex:  make(map[prefetchQueueKey]int),
		limiter:        newIndexRateLimiter(store.indexCfg.MaxRequestsPerSecond),
		wakeCh:         make(chan struct{}, 1),
	}
}

func (idx *catalogIndexer) wake() {
	select {
	case idx.wakeCh <- struct{}{}:
	default:
	}
}

func (idx *catalogIndexer) enqueuePrefetch(scope IndexScope) bool {
	proj := strings.TrimSpace(scope.Project)
	ds := strings.TrimSpace(scope.Dataset)
	if proj == "" && ds != "" {
		return false
	}

	if ds != "" && isTempDataset(ds) {
		return false
	}

	key := prefetchQueueKey{
		projectLower: strings.ToLower(proj),
		datasetLower: strings.ToLower(ds),
	}

	idx.mu.Lock()
	if pos, exists := idx.prefetchIndex[key]; exists {
		idx.prefetchQueue[pos].Force = idx.prefetchQueue[pos].Force || scope.Force
		idx.mu.Unlock()
		idx.wake()

		return true
	}

	if len(idx.prefetchQueue) >= maxPrefetchHints {
		shouldWarn := !idx.prefetchFullWarned
		idx.prefetchFullWarned = true
		idx.mu.Unlock()

		if shouldWarn {
			idx.store.logger.Warn(
				"catalog prefetch queue reached limit; dropping additional prefetch hints",
				slog.Int("max_prefetch_hints", maxPrefetchHints),
			)
		}

		return false
	}

	idx.prefetchIndex[key] = len(idx.prefetchQueue)
	idx.prefetchQueue = append(idx.prefetchQueue, IndexScope{
		Project: proj,
		Dataset: ds,
		Force:   scope.Force,
	})
	idx.prefetchFullWarned = false
	idx.mu.Unlock()

	idx.wake()

	return true
}

func (idx *catalogIndexer) popPrefetch() (IndexScope, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()

	if len(idx.prefetchQueue) == 0 {
		return IndexScope{}, false
	}

	scope := idx.prefetchQueue[0]
	idx.prefetchQueue = idx.prefetchQueue[1:]
	clear(idx.prefetchIndex)
	for i, s := range idx.prefetchQueue {
		idx.prefetchIndex[prefetchQueueKey{
			projectLower: strings.ToLower(s.Project),
			datasetLower: strings.ToLower(s.Dataset),
		}] = i
	}

	return scope, true
}

func (idx *catalogIndexer) hasPrefetch() bool {
	idx.mu.Lock()
	n := len(idx.prefetchQueue)
	idx.mu.Unlock()

	return n > 0
}

func (idx *catalogIndexer) resetRateLimit() {
	idx.mu.Lock()
	changed := idx.rateLimited || idx.rateLimitFailures > 0 || !idx.rateLimitUntil.IsZero()
	idx.rateLimited = false
	idx.rateLimitFailures = 0
	idx.rateLimitUntil = time.Time{}
	idx.mu.Unlock()

	if changed {
		idx.store.notifyIndexStatusSubscribers()
	}
}

func (idx *catalogIndexer) recordRateLimit(err error) {
	now := idx.store.now()

	idx.mu.Lock()
	shift := min(idx.rateLimitFailures, 4)
	backoff := min(indexRateLimitBaseBackoff<<shift, indexRateLimitMaxBackoff)
	if idx.rateLimitFailures < 4 {
		idx.rateLimitFailures++
	}
	idx.rateLimited = true
	idx.rateLimitUntil = now.Add(backoff)
	idx.lastError = err.Error()
	idx.lastErrorAt = now
	idx.mu.Unlock()

	idx.store.notifyIndexStatusSubscribers()
}

func (idx *catalogIndexer) recordSuccess() {
	idx.mu.Lock()
	changed := idx.rateLimited || idx.rateLimitFailures > 0
	idx.rateLimited = false
	idx.rateLimitFailures = 0
	idx.rateLimitUntil = time.Time{}
	idx.mu.Unlock()

	if changed {
		idx.store.notifyIndexStatusSubscribers()
	}
}

func (idx *catalogIndexer) recordError(err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}

	now := idx.store.now()
	idx.mu.Lock()
	idx.lastError = err.Error()
	idx.lastErrorAt = now
	idx.mu.Unlock()

	idx.store.notifyIndexStatusSubscribers()
}

func (idx *catalogIndexer) isRateLimited(now time.Time) (time.Duration, bool) {
	idx.mu.Lock()
	defer idx.mu.Unlock()

	if idx.rateLimitUntil.IsZero() || !now.Before(idx.rateLimitUntil) {
		idx.rateLimited = false

		return 0, false
	}

	return idx.rateLimitUntil.Sub(now), true
}

func (idx *catalogIndexer) status(cfg IndexConfig, cov IndexCoverage) CatalogIndexStatus {
	idx.mu.Lock()
	st := CatalogIndexStatus{
		Enabled:         cfg.Enabled && idx.store.opts.CacheTTLSeconds > 0,
		Running:         idx.running,
		LeaseHeld:       idx.leaseHeld,
		Stage:           idx.stage,
		ActiveSource:    idx.activeSource,
		Coverage:        cov,
		LastFullIndexAt: idx.lastFullIndexAt,
		RateLimited:     idx.rateLimited,
		LastError:       idx.lastError,
		LastErrorAt:     idx.lastErrorAt,
	}
	st.Coverage.BlockedProjects += idx.excludedProjectsCnt
	idx.mu.Unlock()

	return st
}

func (idx *catalogIndexer) setState(running, leaseHeld bool, stage string) {
	idx.mu.Lock()
	changed := idx.running != running || idx.leaseHeld != leaseHeld || idx.stage != stage
	idx.running = running
	idx.leaseHeld = leaseHeld
	idx.stage = stage
	idx.mu.Unlock()

	if changed {
		idx.store.notifyIndexStatusSubscribers()
	}
}

func (idx *catalogIndexer) ensureLease(now time.Time, forceCheck bool) bool {
	if idx.store.disk == nil {
		idx.mu.Lock()
		changed := !idx.leaseHeld
		idx.leaseHeld = true
		idx.lastLeaseRenew = now
		idx.mu.Unlock()
		if changed {
			idx.store.notifyIndexStatusSubscribers()
		}

		return true
	}

	idx.mu.Lock()
	held := idx.leaseHeld
	lastRenew := idx.lastLeaseRenew
	hb := idx.leaseHeartbeat
	ttl := idx.leaseTTL
	idx.mu.Unlock()

	if held && !forceCheck && !lastRenew.IsZero() && now.Sub(lastRenew) < hb {
		return true
	}

	acquired := idx.store.disk.acquireOrRenewLease(idx.ownerID, now, ttl)

	idx.mu.Lock()
	changed := idx.leaseHeld != acquired
	idx.leaseHeld = acquired
	if acquired {
		idx.lastLeaseRenew = now
	}
	idx.mu.Unlock()

	if changed {
		idx.store.notifyIndexStatusSubscribers()
	}

	return acquired
}

func (idx *catalogIndexer) releaseLease() {
	if idx.store.disk != nil {
		idx.store.disk.releaseLease(idx.ownerID)
	}

	idx.mu.Lock()
	changed := idx.leaseHeld || idx.running
	idx.leaseHeld = false
	idx.running = false
	idx.stage = ""
	idx.mu.Unlock()

	if changed {
		idx.store.notifyIndexStatusSubscribers()
	}
}

func (idx *catalogIndexer) runLoop() {
	defer idx.store.wg.Done()

	for idx.store.ctx.Err() == nil {
		waitDur, runNow := idx.prepareLoopTick()
		if !runNow {
			if !idx.waitForWakeOrTimer(waitDur) {
				return
			}

			continue
		}

		idx.runCycle(idx.store.currentIndexConfig())
		if idx.store.ctx.Err() != nil {
			return
		}

		if !idx.hasPrefetch() && !idx.waitForWakeOrTimer(idx.idlePoll) {
			return
		}
	}
}

func (idx *catalogIndexer) prepareLoopTick() (waitDur time.Duration, runNow bool) {
	cfg := idx.store.currentIndexConfig()
	if !cfg.Enabled || !idx.store.opts.BigQueryAPIEnabled || idx.store.opts.CacheTTLSeconds <= 0 {
		idx.releaseLease()

		return idx.idlePoll, false
	}

	if rem, limited := idx.isRateLimited(idx.store.now()); limited {
		idx.setState(false, idx.isLeaseHeld(), "rate_limited")

		return min(rem, idx.idlePoll), false
	}

	if !idx.ensureLease(idx.store.now(), true) {
		idx.setState(false, false, "standby")

		return idx.leaseHeartbeat, false
	}

	return 0, true
}

func (idx *catalogIndexer) isLeaseHeld() bool {
	idx.mu.Lock()
	held := idx.leaseHeld
	idx.mu.Unlock()

	return held
}

func (idx *catalogIndexer) waitForWakeOrTimer(d time.Duration) bool {
	if d <= 0 {
		d = time.Second
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-idx.store.ctx.Done():
		return false
	case <-idx.wakeCh:
		return true
	case <-timer.C:
		return true
	}
}

func (idx *catalogIndexer) runCycle(cfg IndexConfig) {
	ctx := idx.store.ctx
	forceFull := false

	// Priority 0: Drain prefetch hints first.
	if fullRequested, ok := idx.drainPrefetch(ctx, cfg); !ok {
		return
	} else if fullRequested {
		forceFull = true
	}

	if !idx.canContinue(ctx) {
		return
	}

	// Stage 1: projects.list.
	idx.setState(true, true, "projects")
	if !idx.runStageProjects(ctx, cfg, forceFull) {
		idx.setState(false, idx.isLeaseHeld(), "idle")

		return
	}

	if _, ok := idx.drainPrefetch(ctx, cfg); !ok {
		return
	}

	// Stage 2: datasets.list across active scoped projects.
	idx.setState(true, true, "datasets")
	activeProjects, ok := idx.runStageDatasets(ctx, cfg, forceFull)
	if !ok {
		idx.setState(false, idx.isLeaseHeld(), "idle")

		return
	}

	if _, ok := idx.drainPrefetch(ctx, cfg); !ok {
		return
	}

	// Stage 3: tables.list across due datasets.
	idx.setState(true, true, "tables")
	if !idx.runStageTables(ctx, cfg, activeProjects, forceFull) {
		idx.setState(false, idx.isLeaseHeld(), "idle")

		return
	}

	now := idx.store.now()
	idx.mu.Lock()
	idx.lastFullIndexAt = now
	idx.running = false
	idx.stage = "idle"
	idx.mu.Unlock()
	idx.store.notifyIndexStatusSubscribers()
}

func (idx *catalogIndexer) canContinue(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}

	if !idx.store.currentIndexConfig().Enabled {
		return false
	}

	now := idx.store.now()
	if _, limited := idx.isRateLimited(now); limited {
		return false
	}

	return idx.ensureLease(now, false)
}

func (idx *catalogIndexer) drainPrefetch(ctx context.Context, cfg IndexConfig) (forceFull, ok bool) {
	for {
		scope, has := idx.popPrefetch()
		if !has {
			return forceFull, true
		}

		if !idx.canContinue(ctx) {
			return forceFull, false
		}

		idx.setState(true, true, "prefetch")

		switch {
		case scope.Project == "" && scope.Dataset == "":
			if scope.Force {
				forceFull = true
			}
		case scope.Dataset == "":
			if !idx.refreshProjectDatasets(ctx, cfg, scope.Project, scope.Force) {
				return forceFull, false
			}
		default:
			if !idx.refreshDatasetTables(ctx, cfg, scope.Project, scope.Dataset, scope.Force) {
				return forceFull, false
			}
		}
	}
}

func (idx *catalogIndexer) runStageProjects(ctx context.Context, cfg IndexConfig, force bool) bool {
	if !idx.canContinue(ctx) {
		return false
	}

	now := idx.store.now()
	var prev indexMetaRow
	var hasPrev bool
	if idx.store.disk != nil {
		prev, hasPrev = idx.store.disk.getIndexMeta("projects", "", "", "")
		if !force && hasPrev && prev.ExpiresAt > now.UnixNano() {
			return true
		}
	}

	if err := idx.limiter.wait(ctx); err != nil {
		return false
	}

	projects, err := idx.store.rest.ListProjects(ctx)
	if err != nil {
		if errors.Is(err, ErrRateLimited) {
			idx.recordRateLimit(err)

			return false
		}
		idx.recordError(err)

		return false
	}

	idx.recordSuccess()
	idx.store.PutProjects(projects)

	if idx.store.disk != nil {
		ids := make([]string, 0, len(projects))
		for _, p := range projects {
			if p.ID != "" {
				ids = append(ids, strings.ToLower(p.ID))
			}
		}
		hash := hashStrings(ids)
		status := "ok"
		if len(ids) == 0 {
			status = "empty"
		}

		streak := 0
		if hasPrev && prev.Status == status && prev.ContentHash == hash && hash != "" {
			streak = prev.UnchangedStreak + 1
		}

		ttl := max(cfg.WarmRefreshTTL, idx.store.policy.baseTTL)
		idx.store.disk.putIndexMeta(indexMetaRow{
			ScopeKind:       "projects",
			ContentHash:     hash,
			UnchangedStreak: streak,
			Status:          status,
			FetchedAt:       now.UnixNano(),
			ExpiresAt:       now.Add(ttl).UnixNano(),
		}, now)
	}

	return true
}

func (idx *catalogIndexer) selectActiveProjects(cfg IndexConfig) ([]string, int) {
	candidates := make(map[string]string)
	add := func(id string) {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			return
		}
		low := strings.ToLower(trimmed)
		if _, exists := candidates[low]; !exists {
			candidates[low] = trimmed
		}
	}

	for _, p := range cfg.PriorityProjects {
		add(p)
	}
	add(idx.store.opts.DefaultProject)
	for p := range idx.store.opts.ProjectCacheTTLSeconds {
		add(p)
	}
	if idx.store.disk != nil {
		for _, p := range idx.store.disk.listCachedProjectSummaries(maxDiskCacheProjects) {
			add(p.ID)
		}
	}

	idx.store.mu.RLock()
	for _, entry := range idx.store.projects {
		add(entry.summary.ID)
	}
	idx.store.mu.RUnlock()

	filtered := make([]string, 0, len(candidates))
	excluded := 0
	for _, id := range candidates {
		if !projectAllowedByGlobs(id, cfg.IncludeProjects, cfg.ExcludeProjects) {
			excluded++

			continue
		}
		filtered = append(filtered, id)
	}

	idx.orderProjects(filtered, cfg)

	if !cfg.UnlimitedProjects && cfg.MaxIndexedProjects > 0 && len(filtered) > cfg.MaxIndexedProjects {
		idx.store.logger.Warn(
			"catalog indexer project list exceeds MaxIndexedProjects; extra projects were omitted",
			slog.Int("projects", len(filtered)),
			slog.Int("max_indexed_projects", cfg.MaxIndexedProjects),
		)
		filtered = filtered[:cfg.MaxIndexedProjects]
	}

	return filtered, excluded
}

func buildPriorityRankMap(items []string) map[string]int {
	ranks := make(map[string]int, len(items))
	for i, raw := range items {
		k := strings.ToLower(strings.TrimSpace(raw))
		if k != "" {
			if _, exists := ranks[k]; !exists {
				ranks[k] = i
			}
		}
	}

	return ranks
}

func compareOptionalRank(rankMap map[string]int, a, b string) int {
	pa, hasA := rankMap[a]
	pb, hasB := rankMap[b]
	if hasA != hasB {
		if hasA {
			return -1
		}

		return 1
	}
	if hasA {
		return cmp.Compare(pa, pb)
	}

	return 0
}

func (idx *catalogIndexer) orderProjects(projects []string, cfg IndexConfig) {
	prioRank := buildPriorityRankMap(cfg.PriorityProjects)
	defLower := strings.ToLower(strings.TrimSpace(idx.store.opts.DefaultProject))

	var usage map[string]float64
	if idx.store.disk != nil {
		usage = idx.store.disk.queryProjectUsageScores()
	}

	slices.SortFunc(projects, func(a, b string) int {
		la, lb := strings.ToLower(a), strings.ToLower(b)
		if c := compareOptionalRank(prioRank, la, lb); c != 0 {
			return c
		}

		if defLower != "" && (la == defLower) != (lb == defLower) {
			if la == defLower {
				return -1
			}

			return 1
		}

		if c := cmp.Compare(usage[lb], usage[la]); c != 0 {
			return c
		}

		return strings.Compare(la, lb)
	})
}

func projectAllowedByGlobs(project string, include, exclude []string) bool {
	projLower := strings.ToLower(strings.TrimSpace(project))
	if projLower == "" {
		return false
	}

	if len(include) > 0 && !matchesAnyGlob(projLower, include) {
		return false
	}

	if len(exclude) > 0 && matchesAnyGlob(projLower, exclude) {
		return false
	}

	return true
}

func matchesAnyGlob(targetLower string, patterns []string) bool {
	for _, raw := range patterns {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}

		matched, err := path.Match(pat, targetLower)
		if err != nil {
			if targetLower == pat {
				return true
			}

			continue
		}

		if matched {
			return true
		}
	}

	return false
}

func (idx *catalogIndexer) runStageDatasets(ctx context.Context, cfg IndexConfig, force bool) ([]string, bool) {
	projects, excluded := idx.selectActiveProjects(cfg)
	idx.mu.Lock()
	idx.excludedProjectsCnt = excluded
	idx.mu.Unlock()

	if len(projects) == 0 {
		return nil, true
	}

	ok := idx.runBoundedItems(ctx, cfg.MaxConcurrency, len(projects), func(i int) bool {
		if idx.hasPrefetch() {
			if _, pfOK := idx.drainPrefetch(ctx, cfg); !pfOK {
				return false
			}
			idx.setState(true, true, "datasets")
		}

		return idx.refreshProjectDatasets(ctx, cfg, projects[i], force)
	})

	return projects, ok
}

func (idx *catalogIndexer) refreshProjectDatasets(ctx context.Context, cfg IndexConfig, project string, force bool) bool {
	if !idx.canContinue(ctx) {
		return false
	}

	now := idx.store.now()
	prev, hasPrev, skip := idx.checkMetaFresh("project", project, "", force, now)
	if skip {
		return true
	}

	if err := idx.limiter.wait(ctx); err != nil {
		return false
	}

	fetchStarted := idx.store.fetchStartTime()
	page, err := idx.store.rest.ListDatasetSummaries(ctx, project)
	if err != nil {
		return idx.handleListError("project", project, "", err, now)
	}

	idx.recordSuccess()
	idx.persistProjectDatasetPage(cfg, project, page, prev, hasPrev, fetchStarted)

	return true
}

func (idx *catalogIndexer) checkMetaFresh(scopeKind, project, dataset string, force bool, now time.Time) (indexMetaRow, bool, bool) {
	if idx.store.disk == nil {
		return indexMetaRow{}, false, false
	}

	if !force && idx.store.disk.isVPCBlocked(project, now) {
		return indexMetaRow{}, false, true
	}

	prev, hasPrev := idx.store.disk.getIndexMeta(scopeKind, "", project, dataset)
	if !force && hasPrev && prev.ExpiresAt > now.UnixNano() && prev.Status != "partial" {
		return prev, true, true
	}

	return prev, hasPrev, false
}

func (idx *catalogIndexer) persistProjectDatasetPage(
	cfg IndexConfig,
	project string,
	page DatasetListPage,
	prev indexMetaRow,
	hasPrev bool,
	fetchStarted time.Time,
) {
	partial := len(page.Unreachable) > 0 || page.Truncated
	names := make([]string, 0, len(page.Datasets))
	hashItems := make([]string, 0, len(page.Datasets))
	for _, ds := range page.Datasets {
		if ds.Ref.Dataset == "" || isTempDataset(ds.Ref.Dataset) {
			continue
		}
		names = append(names, ds.Ref.Dataset)
		hashItems = append(hashItems, strings.ToLower(ds.Ref.Dataset)+"|"+strings.ToLower(ds.Location)+"|"+strings.ToLower(ds.Type))
	}
	slices.Sort(names)

	key := strings.ToLower(project)
	idx.store.mu.Lock()
	delete(idx.store.negCache, "list:datasets:"+key)
	idx.store.putDatasetListLocked(key, names, page.Datasets, fetchStarted, partial)
	idx.store.mu.Unlock()

	if idx.store.disk == nil {
		return
	}

	idx.store.disk.putDatasetListSummaries(project, page.Datasets, partial, fetchStarted)
	idx.store.healVPCBlockedIfNeeded(project, fetchStarted)

	status := listMetaStatus(len(names), partial)
	hash := hashStrings(hashItems)
	streak := nextUnchangedStreak(prev, hasPrev, status, hash)
	ttl := idx.projectRefreshTTL(cfg, project)
	idx.store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:       "project",
		ProjectLower:    key,
		ETag:            page.ETag,
		ContentHash:     hash,
		UnchangedStreak: streak,
		Status:          status,
		FetchedAt:       fetchStarted.UnixNano(),
		ExpiresAt:       fetchStarted.Add(ttl).UnixNano(),
	}, fetchStarted)
}

func listMetaStatus(count int, partial bool) string {
	if partial {
		return "partial"
	}

	if count == 0 {
		return "empty"
	}

	return "ok"
}

func nextUnchangedStreak(prev indexMetaRow, hasPrev bool, status, hash string) int {
	if hasPrev && prev.Status == status && prev.ContentHash == hash && hash != "" {
		return prev.UnchangedStreak + 1
	}

	return 0
}

func (idx *catalogIndexer) runStageTables(ctx context.Context, cfg IndexConfig, activeProjects []string, force bool) bool {
	datasets := idx.collectDueDatasets(cfg, activeProjects)
	if len(datasets) == 0 {
		return true
	}

	var vpcAborted sync.Map

	return idx.runBoundedItems(ctx, cfg.MaxConcurrency, len(datasets), func(i int) bool {
		if idx.hasPrefetch() {
			if _, pfOK := idx.drainPrefetch(ctx, cfg); !pfOK {
				return false
			}
			idx.setState(true, true, "tables")
		}

		ds := datasets[i]
		projLow := strings.ToLower(ds.Ref.Project)
		if _, aborted := vpcAborted.Load(projLow); aborted {
			return true
		}

		if !idx.refreshDatasetTables(ctx, cfg, ds.Ref.Project, ds.Ref.Dataset, force) {
			if idx.store.disk != nil && idx.store.disk.isVPCBlocked(ds.Ref.Project, idx.store.now()) {
				vpcAborted.Store(projLow, struct{}{})

				return true
			}

			return false
		}

		if idx.store.disk != nil && idx.store.disk.isVPCBlocked(ds.Ref.Project, idx.store.now()) {
			vpcAborted.Store(projLow, struct{}{})
		}

		return true
	})
}

func (idx *catalogIndexer) collectDueDatasets(cfg IndexConfig, activeProjects []string) []DatasetSummary {
	locFilter := strings.TrimSpace(cfg.Location)
	var out []DatasetSummary
	seen := make(map[string]struct{})

	addDS := func(ds DatasetSummary) {
		if !datasetMatchesIndexScope(ds, locFilter) {
			return
		}

		key := strings.ToLower(ds.Ref.Project) + "." + strings.ToLower(ds.Ref.Dataset)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, ds)
	}

	now := idx.store.now()
	for _, proj := range activeProjects {
		if idx.store.disk != nil && idx.store.disk.isVPCBlocked(proj, now) {
			continue
		}

		idx.collectProjectDatasetsForStage3(proj, addDS)
	}

	idx.orderDatasets(out, cfg)

	return out
}

func datasetMatchesIndexScope(ds DatasetSummary, locFilter string) bool {
	if ds.Ref.Project == "" || ds.Ref.Dataset == "" || isTempDataset(ds.Ref.Dataset) {
		return false
	}

	return locFilter == "" || ds.Location == "" || strings.EqualFold(ds.Location, locFilter)
}

func (idx *catalogIndexer) collectProjectDatasetsForStage3(proj string, addDS func(DatasetSummary)) {
	if idx.store.disk != nil {
		for _, ds := range idx.store.disk.listCachedDatasetSummariesForProject(proj, maxIndexedDatasetsPerProject) {
			addDS(ds)
		}
	}

	idx.store.mu.RLock()
	entry, ok := idx.store.datasetLists[strings.ToLower(proj)]
	idx.store.mu.RUnlock()
	if !ok {
		return
	}

	for _, ds := range entry.summaries {
		addDS(ds)
	}
	for _, name := range entry.datasets {
		addDS(DatasetSummary{Ref: DatasetRef{Project: proj, Dataset: name}})
	}
}

func (idx *catalogIndexer) orderDatasets(datasets []DatasetSummary, cfg IndexConfig) {
	prioRank := make(map[string]int, len(cfg.PriorityDatasets))
	for i, d := range cfg.PriorityDatasets {
		key := strings.ToLower(strings.TrimSpace(d.Project)) + "." + strings.ToLower(strings.TrimSpace(d.Dataset))
		if key != "." {
			if _, exists := prioRank[key]; !exists {
				prioRank[key] = i
			}
		}
	}

	var usage map[string]float64
	if idx.store.disk != nil {
		usage = idx.store.disk.queryDatasetUsageScores()
	}

	slices.SortFunc(datasets, func(a, b DatasetSummary) int {
		ka := strings.ToLower(a.Ref.Project) + "." + strings.ToLower(a.Ref.Dataset)
		kb := strings.ToLower(b.Ref.Project) + "." + strings.ToLower(b.Ref.Dataset)

		pa, hasPA := prioRank[ka]
		pb, hasPB := prioRank[kb]
		if hasPA != hasPB {
			if hasPA {
				return -1
			}

			return 1
		}
		if hasPA && pa != pb {
			return cmp.Compare(pa, pb)
		}

		if c := cmp.Compare(usage[kb], usage[ka]); c != 0 {
			return c
		}

		return strings.Compare(ka, kb)
	})
}

func (idx *catalogIndexer) refreshDatasetTables(ctx context.Context, cfg IndexConfig, project, dataset string, force bool) bool {
	if !idx.canContinue(ctx) {
		return false
	}

	now := idx.store.now()
	prev, hasPrev, skip := idx.checkMetaFresh("dataset", project, dataset, force, now)
	if skip {
		return true
	}

	if err := idx.limiter.wait(ctx); err != nil {
		return false
	}

	fetchStarted := idx.store.fetchStartTime()
	page, err := idx.store.rest.listTablesPage(ctx, project, dataset)
	if err != nil {
		return idx.handleListError("dataset", project, dataset, err, now)
	}

	idx.recordSuccess()
	idx.persistDatasetTablesPage(cfg, project, dataset, page, prev, hasPrev, fetchStarted)

	return true
}

func (idx *catalogIndexer) persistDatasetTablesPage(
	cfg IndexConfig,
	project, dataset string,
	page tableListPage,
	prev indexMetaRow,
	hasPrev bool,
	fetchStarted time.Time,
) {
	key := strings.ToLower(project + "." + dataset)
	idx.store.mu.Lock()
	delete(idx.store.negCache, "list:tables:"+key)
	idx.store.putTableListLocked(key, page.Tables, fetchStarted, page.Truncated)
	idx.store.mu.Unlock()

	if idx.store.disk == nil {
		return
	}

	idx.store.disk.putTableListWithFlags(project, dataset, page.Tables, page.Truncated, fetchStarted)
	idx.store.healVPCBlockedIfNeeded(project, fetchStarted)

	hashItems := make([]string, 0, len(page.Tables))
	newestNS := prev.NewestTableNS
	for _, t := range page.Tables {
		hashItems = append(hashItems, strings.ToLower(t.Ref.Table)+"|"+strings.ToLower(string(t.Type)))
		if !t.CreationTime.IsZero() {
			newestNS = max(newestNS, t.CreationTime.UnixNano())
		}
	}

	status := listMetaStatus(len(page.Tables), page.Truncated)
	hash := hashStrings(hashItems)
	streak := nextUnchangedStreak(prev, hasPrev, status, hash)
	ttl := idx.datasetRefreshTTL(cfg, project)
	idx.store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:       "dataset",
		ProjectLower:    strings.ToLower(project),
		DatasetLower:    strings.ToLower(dataset),
		ETag:            page.ETag,
		ContentHash:     hash,
		NewestTableNS:   newestNS,
		UnchangedStreak: streak,
		Status:          status,
		FetchedAt:       fetchStarted.UnixNano(),
		ExpiresAt:       fetchStarted.Add(ttl).UnixNano(),
	}, fetchStarted)
}

func (idx *catalogIndexer) handleListError(scopeKind, project, dataset string, err error, now time.Time) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}

	if errors.Is(err, ErrRateLimited) {
		idx.recordRateLimit(err)

		return false
	}

	idx.recordError(err)

	if idx.store.disk == nil {
		return true
	}

	if errors.Is(err, ErrVPCServiceControls) {
		idx.store.disk.markVPCBlocked(project, err.Error(), now)

		return true
	}

	if errors.Is(err, ErrUnauthorized) {
		idx.store.disk.putIndexMeta(indexMetaRow{
			ScopeKind:    scopeKind,
			ProjectLower: strings.ToLower(project),
			DatasetLower: strings.ToLower(dataset),
			Status:       "forbidden",
			Reason:       err.Error(),
			FetchedAt:    now.UnixNano(),
			ExpiresAt:    now.Add(forbiddenTombstoneTTL).UnixNano(),
		}, now)
	}

	return true
}

func (idx *catalogIndexer) projectRefreshTTL(cfg IndexConfig, project string) time.Duration {
	return max(cfg.WarmRefreshTTL, idx.store.policy.ttlForProject(project))
}

func (idx *catalogIndexer) datasetRefreshTTL(cfg IndexConfig, project string) time.Duration {
	return max(cfg.WarmRefreshTTL, idx.store.policy.ttlForProject(project))
}

func (idx *catalogIndexer) runBoundedItems(ctx context.Context, maxConc, total int, fn func(i int) bool) bool {
	if total <= 0 {
		return true
	}

	workers := min(max(maxConc, 1), maxIndexerWorkers, total)
	if workers == 1 {
		return runSequentialItems(ctx, total, fn)
	}

	var (
		nextIdx atomic.Int64
		aborted atomic.Bool
		wg      sync.WaitGroup
	)

	workerFn := func() {
		for !aborted.Load() && ctx.Err() == nil {
			i := int(nextIdx.Add(1) - 1)
			if i >= total {
				return
			}
			if !fn(i) {
				aborted.Store(true)

				return
			}
		}
	}

	for range workers {
		wg.Go(workerFn)
	}
	wg.Wait()

	return !aborted.Load() && ctx.Err() == nil
}

func runSequentialItems(ctx context.Context, total int, fn func(i int) bool) bool {
	for i := range total {
		if ctx.Err() != nil || !fn(i) {
			return false
		}
	}

	return true
}

func hashStrings(items []string) string {
	if len(items) == 0 {
		return ""
	}

	sorted := slices.Clone(items)
	slices.Sort(sorted)

	h := sha256.New()
	for i, s := range sorted {
		if i > 0 {
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte(s))
	}

	return hex.EncodeToString(h.Sum(nil))
}
