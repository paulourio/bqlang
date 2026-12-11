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
	partialProjectRetryTTL    = 5 * time.Minute
	indexerIdlePollInterval   = 15 * time.Second
	siblingPrefetchCooldown   = 10 * time.Minute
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

	activeAtomic atomic.Bool

	mu                sync.Mutex
	startRequested    bool
	started           bool
	running           bool
	leaseHeld         bool
	lastLeaseRenew    time.Time
	stage             string
	activeSource      SearchSource
	lastFullIndexAt   time.Time
	rateLimited       bool
	rateLimitFailures int
	rateLimitUntil    time.Time
	lastError         string
	lastErrorScope    string
	lastErrorAt       time.Time
	excludedProjects  []string
	forceFullPending  bool

	prefetchQueue      []IndexScope
	prefetchIndex      map[prefetchQueueKey]int
	prefetchFullWarned bool
	siblingPrefetchAt  map[string]time.Time
	locationRefreshed  map[string]struct{}

	limiter *indexRateLimiter
	wakeCh  chan struct{}
}

func newCatalogIndexer(store *Store) *catalogIndexer {
	return &catalogIndexer{
		store:             store,
		ownerID:           newIndexerOwnerID(),
		leaseTTL:          indexerLeaseTTL,
		leaseHeartbeat:    indexerLeaseHeartbeat,
		idlePoll:          indexerIdlePollInterval,
		activeSource:      SearchSourceBigQueryList,
		prefetchIndex:     make(map[prefetchQueueKey]int),
		siblingPrefetchAt: make(map[string]time.Time),
		locationRefreshed: make(map[string]struct{}),
		limiter:           newIndexRateLimiter(store.indexCfg.MaxRequestsPerSecond),
		wakeCh:            make(chan struct{}, 1),
	}
}

func (idx *catalogIndexer) isStartRequested() bool {
	idx.mu.Lock()
	req := idx.startRequested
	idx.mu.Unlock()

	return req
}

func (idx *catalogIndexer) hasForceFullPending() bool {
	idx.mu.Lock()
	pending := idx.forceFullPending
	idx.mu.Unlock()

	return pending
}

func (idx *catalogIndexer) consumeForceFullPending() bool {
	idx.mu.Lock()
	pending := idx.forceFullPending
	idx.forceFullPending = false
	idx.mu.Unlock()

	return pending
}

func (idx *catalogIndexer) allowSiblingPrefetch(dsKey string, now time.Time) bool {
	idx.mu.Lock()
	defer idx.mu.Unlock()

	if prev, ok := idx.siblingPrefetchAt[dsKey]; ok && now.Sub(prev) < siblingPrefetchCooldown {
		return false
	}

	if _, exists := idx.siblingPrefetchAt[dsKey]; !exists && len(idx.siblingPrefetchAt) >= maxNegCacheEntries {
		idx.evictSiblingPrefetchLocked(now)
	}

	idx.siblingPrefetchAt[dsKey] = now

	return true
}

func (idx *catalogIndexer) evictSiblingPrefetchLocked(now time.Time) {
	for k, ts := range idx.siblingPrefetchAt {
		if now.Sub(ts) >= siblingPrefetchCooldown {
			delete(idx.siblingPrefetchAt, k)
		}
	}

	if len(idx.siblingPrefetchAt) < maxNegCacheEntries {
		return
	}

	var oldestKey string
	var oldestAt time.Time
	for k, ts := range idx.siblingPrefetchAt {
		if oldestKey == "" || ts.Before(oldestAt) {
			oldestKey = k
			oldestAt = ts
		}
	}
	if oldestKey != "" {
		delete(idx.siblingPrefetchAt, oldestKey)
	}
}

func (idx *catalogIndexer) clearSiblingPrefetchCooldown(projLower string) {
	idx.mu.Lock()
	defer idx.mu.Unlock()

	if projLower == "" {
		clear(idx.siblingPrefetchAt)

		return
	}

	prefix := projLower + "."
	for k := range idx.siblingPrefetchAt {
		if strings.HasPrefix(k, prefix) {
			delete(idx.siblingPrefetchAt, k)
		}
	}
}

func (idx *catalogIndexer) countExtraExcludedProjects(dbBlocked map[string]struct{}) int {
	idx.mu.Lock()
	excluded := idx.excludedProjects
	idx.mu.Unlock()

	extra := 0
	for _, projLower := range excluded {
		if _, alreadyBlocked := dbBlocked[projLower]; !alreadyBlocked {
			extra++
		}
	}

	return extra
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

	if proj == "" && ds == "" {
		if scope.Force {
			idx.mu.Lock()
			idx.forceFullPending = true
			idx.mu.Unlock()
		}
		idx.wake()

		return true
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

// resetHealth forgets the rate-limit backoff and the last error, as a
// re-index does.
func (idx *catalogIndexer) resetHealth() {
	idx.mu.Lock()
	changed := idx.rateLimited || idx.rateLimitFailures > 0 || !idx.rateLimitUntil.IsZero() || idx.lastError != ""
	idx.rateLimited = false
	idx.rateLimitFailures = 0
	idx.rateLimitUntil = time.Time{}
	idx.clearLastErrorLocked()
	idx.mu.Unlock()

	if changed {
		idx.store.notifyIndexStatusSubscribers()
	}
}

func (idx *catalogIndexer) clearLastErrorLocked() {
	idx.lastError, idx.lastErrorScope, idx.lastErrorAt = "", "", time.Time{}
}

// recordRateLimit backs the index off. A rate limit is a state of its
// own (RateLimited), not an error: it ends by itself.
func (idx *catalogIndexer) recordRateLimit(scope string, err error) {
	now := idx.store.now()

	idx.mu.Lock()
	shift := min(idx.rateLimitFailures, 4)
	backoff := min(indexRateLimitBaseBackoff<<shift, indexRateLimitMaxBackoff)
	if idx.rateLimitFailures < 4 {
		idx.rateLimitFailures++
	}
	idx.rateLimited = true
	idx.rateLimitUntil = now.Add(backoff)
	idx.mu.Unlock()

	idx.store.logger.Info("catalog index: rate limited",
		slog.String("scope", scope), slog.Duration("backoff", backoff), slog.Any("error", err))
	idx.store.notifyIndexStatusSubscribers()
}

// recordSuccess notes a request that worked: the index is healthy again,
// so the rate-limit backoff and the last error end.
func (idx *catalogIndexer) recordSuccess() {
	idx.mu.Lock()
	changed := idx.rateLimited || idx.rateLimitFailures > 0 || idx.lastError != ""
	idx.rateLimited = false
	idx.rateLimitFailures = 0
	idx.rateLimitUntil = time.Time{}
	idx.clearLastErrorLocked()
	idx.mu.Unlock()

	if changed {
		idx.store.notifyIndexStatusSubscribers()
	}
}

// isScopeRefusal reports a failure that concerns one scope only: no access
// to it (HTTP 403, VPC Service Controls), a dataset or table gone since it
// was listed, an object BigQuery refuses in its current state (HTTP 400
// "invalid", such as an unlinked linked dataset), a query that would bill
// past its cap, or a reference BigQuery rejects. The index skips that scope and stays healthy; failed
// credentials, server errors and network errors are not refusals.
func isScopeRefusal(err error) bool {
	return errors.Is(err, errAccessDenied) ||
		errors.Is(err, ErrVPCServiceControls) ||
		errors.Is(err, ErrTableNotFound) ||
		errors.Is(err, errInvalidObject) ||
		errors.Is(err, errQueryLimitExceeded) ||
		errors.Is(err, ErrInvalidTableRef)
}

// recordError logs a failed index request for scope (such as "tables of
// p.ds"). A scope refusal is logged and nothing more. Any other failure
// becomes the status's LastError until a later request succeeds.
func (idx *catalogIndexer) recordError(scope string, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}

	if isScopeRefusal(err) {
		idx.store.logger.Info("catalog index: skipped", slog.String("scope", scope), slog.Any("error", err))

		return
	}

	idx.store.logger.Warn("catalog index: request failed", slog.String("scope", scope), slog.Any("error", err))

	now := idx.store.now()
	idx.mu.Lock()
	idx.lastError = err.Error()
	idx.lastErrorScope = scope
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
		Enabled:         cfg.Enabled && idx.store.policy.maxTTL() > 0,
		Running:         idx.running,
		LeaseHeld:       idx.leaseHeld,
		Stage:           idx.stage,
		ActiveSource:    idx.activeSource,
		Coverage:        cov,
		LastFullIndexAt: idx.lastFullIndexAt,
		RateLimited:     idx.rateLimited,
		LastError:       idx.lastError,
		LastErrorScope:  idx.lastErrorScope,
		LastErrorAt:     idx.lastErrorAt,
	}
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

		if !idx.hasPrefetch() && !idx.hasForceFullPending() && !idx.waitForWakeOrTimer(idx.idlePoll) {
			return
		}
	}
}

func (idx *catalogIndexer) prepareLoopTick() (waitDur time.Duration, runNow bool) {
	cfg := idx.store.currentIndexConfig()
	if !cfg.Enabled || !idx.store.opts.BigQueryAPIEnabled || idx.store.policy.maxTTL() <= 0 {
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
	forceFull := idx.consumeForceFullPending()
	didWork := false

	// Priority 0: Drain prefetch hints first.
	pfWorked, ok := idx.drainPrefetch(ctx, cfg, true)
	if !ok {
		idx.setState(false, idx.isLeaseHeld(), "idle")

		return
	}
	didWork = didWork || pfWorked

	if !idx.canContinue(ctx) {
		idx.setState(false, idx.isLeaseHeld(), "idle")

		return
	}

	// Stage 1: projects.list (only enter stage if due).
	if idx.isProjectsStageDue(forceFull, idx.store.now()) {
		idx.setState(true, true, "projects")
		didWork = true
		if !idx.runStageProjects(ctx, cfg, forceFull) {
			idx.setState(false, idx.isLeaseHeld(), "idle")

			return
		}
	}

	pfWorked, ok = idx.drainPrefetch(ctx, cfg, true)
	if !ok {
		idx.setState(false, idx.isLeaseHeld(), "idle")

		return
	}
	didWork = didWork || pfWorked

	// Stage 2: datasets.list across due active scoped projects.
	activeProjects, dsWorked, ok := idx.runStageDatasets(ctx, cfg, forceFull)
	if !ok {
		idx.setState(false, idx.isLeaseHeld(), "idle")

		return
	}
	didWork = didWork || dsWorked

	pfWorked, ok = idx.drainPrefetch(ctx, cfg, true)
	if !ok {
		idx.setState(false, idx.isLeaseHeld(), "idle")

		return
	}
	didWork = didWork || pfWorked

	// Stage 3: tables.list across due datasets.
	tblWorked, ok := idx.runStageTables(ctx, cfg, activeProjects, forceFull)
	if !ok {
		idx.setState(false, idx.isLeaseHeld(), "idle")

		return
	}
	didWork = didWork || tblWorked

	// Stage 4: regional INFORMATION_SCHEMA.COLUMNS for partition and
	// clustering columns, once per cache TTL per project and location.
	colWorked, ok := idx.runStageColumnsInfoSchema(ctx, cfg, activeProjects)
	if !ok {
		idx.setState(false, idx.isLeaseHeld(), "idle")

		return
	}
	didWork = didWork || colWorked

	idx.finishCycle(didWork)
}

func (idx *catalogIndexer) finishCycle(didWork bool) {
	now := idx.store.now()
	idx.mu.Lock()
	updatedLastFull := false
	if didWork || idx.lastFullIndexAt.IsZero() {
		idx.lastFullIndexAt = now
		updatedLastFull = true
	}
	changed := updatedLastFull || idx.running || idx.stage != "idle"
	idx.running = false
	idx.stage = "idle"
	idx.mu.Unlock()

	if changed {
		idx.store.notifyIndexStatusSubscribers()
	}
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

func (idx *catalogIndexer) drainPrefetch(ctx context.Context, cfg IndexConfig, updateStage bool) (didWork, ok bool) {
	for {
		scope, has := idx.popPrefetch()
		if !has {
			return didWork, true
		}

		if !idx.canContinue(ctx) {
			return didWork, false
		}

		if scope.Project == "" && scope.Dataset == "" {
			if scope.Force {
				idx.mu.Lock()
				idx.forceFullPending = true
				idx.mu.Unlock()
			}

			continue
		}

		if updateStage {
			idx.setState(true, true, "prefetch")
		}
		didWork = true

		if scope.Dataset == "" {
			if !idx.refreshProjectDatasets(ctx, cfg, scope.Project, scope.Force) {
				return didWork, false
			}

			continue
		}

		if !idx.refreshDatasetTables(ctx, cfg, scope.Project, scope.Dataset, scope.Force) {
			return didWork, false
		}
	}
}

func (idx *catalogIndexer) isProjectsStageDue(force bool, now time.Time) bool {
	if !force {
		idx.store.mu.RLock()
		negActive := isNegActive(idx.store.negCache, "list:projects", now)
		idx.store.mu.RUnlock()
		if negActive {
			return false
		}
	}

	if idx.store.disk == nil {
		return true
	}

	prev, hasPrev := idx.store.disk.getIndexMeta("projects", "", "", "")

	return force || !hasPrev || prev.ExpiresAt <= now.UnixNano()
}

func reusableETag(prev indexMetaRow, hasPrev, force bool) string {
	if force || !hasPrev || prev.ETag == "" {
		return ""
	}

	if prev.Status != "ok" && prev.Status != "empty" {
		return ""
	}

	return prev.ETag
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

	fetchStarted := idx.store.fetchStartTime()
	page, notModified, err := idx.store.rest.ListProjectsWithETag(ctx, reusableETag(prev, hasPrev, force))
	if err != nil {
		return idx.handleProjectsListError(err, now)
	}

	idx.recordSuccess()
	if notModified {
		if idx.touchProjectsNotModified(cfg, prev, page.ETag, fetchStarted) {
			return true
		}

		// Cached project rows were evicted while index_meta retained ETag:
		// re-fetch unconditionally to repopulate cache.db.
		if err = idx.limiter.wait(ctx); err != nil {
			return false
		}
		fetchStarted = idx.store.fetchStartTime()
		page, _, err = idx.store.rest.ListProjectsWithETag(ctx, "")
		if err != nil {
			return idx.handleProjectsListError(err, now)
		}
		idx.recordSuccess()
	}

	idx.persistProjectsPage(cfg, page, prev, hasPrev, fetchStarted)

	return true
}

func (idx *catalogIndexer) handleProjectsListError(err error, now time.Time) bool {
	const scope = "the project list"

	if errors.Is(err, ErrRateLimited) {
		idx.recordRateLimit(scope, err)

		return false
	}
	idx.recordError(scope, err)
	idx.recordTransientListNeg("projects", "", "", now)

	return false
}

func (idx *catalogIndexer) touchProjectsNotModified(cfg IndexConfig, prev indexMetaRow, refreshedETag string, fetchStarted time.Time) bool {
	idx.store.mu.Lock()
	delete(idx.store.negCache, "list:projects")
	memHasProjects := len(idx.store.projects) > 0
	for k, entry := range idx.store.projects {
		entry.loadedAt = fetchStarted
		idx.store.projects[k] = entry
	}
	idx.store.mu.Unlock()

	if idx.store.disk == nil {
		return memHasProjects || prev.Status == "empty"
	}

	if !idx.store.disk.touchProjectsFetchedAt(prev.Status == "empty", fetchStarted) {
		return false
	}

	ttl := max(cfg.WarmRefreshTTL, idx.store.policy.maxTTL())
	idx.store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:       "projects",
		ETag:            firstNonEmpty(refreshedETag, prev.ETag),
		ContentHash:     prev.ContentHash,
		UnchangedStreak: prev.UnchangedStreak + 1,
		Status:          prev.Status,
		FetchedAt:       fetchStarted.UnixNano(),
		ExpiresAt:       fetchStarted.Add(ttl).UnixNano(),
	}, fetchStarted)

	return true
}

func (idx *catalogIndexer) persistProjectsPage(
	cfg IndexConfig,
	page ProjectListPage,
	prev indexMetaRow,
	hasPrev bool,
	fetchStarted time.Time,
) {
	idx.store.mu.Lock()
	delete(idx.store.negCache, "list:projects")
	idx.store.mu.Unlock()
	idx.store.PutProjects(page.Projects)

	if idx.store.disk == nil {
		return
	}

	ids := make([]string, 0, len(page.Projects))
	for _, p := range page.Projects {
		if p.ID != "" {
			ids = append(ids, strings.ToLower(p.ID))
		}
	}
	hash := hashStrings(ids)
	status := listMetaStatus(len(ids), page.Truncated)
	streak := nextUnchangedStreak(prev, hasPrev, status, hash)

	ttl := max(cfg.WarmRefreshTTL, idx.store.policy.maxTTL())
	idx.store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:       "projects",
		ETag:            page.ETag,
		ContentHash:     hash,
		UnchangedStreak: streak,
		Status:          status,
		FetchedAt:       fetchStarted.UnixNano(),
		ExpiresAt:       fetchStarted.Add(ttl).UnixNano(),
	}, fetchStarted)
}

func (idx *catalogIndexer) selectActiveProjects(cfg IndexConfig) (filtered, excluded []string) {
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

	filtered = make([]string, 0, len(candidates))
	for low, id := range candidates {
		if idx.store.policy.ttlForProject(id) <= 0 {
			continue
		}
		if !projectAllowedByGlobs(id, cfg.IncludeProjects, cfg.ExcludeProjects) {
			excluded = append(excluded, low)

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
	usage := idx.store.projectUsageScoresAt(idx.store.now())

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

func (idx *catalogIndexer) runStageDatasets(ctx context.Context, cfg IndexConfig, force bool) (projects []string, didWork, ok bool) {
	var excluded []string
	projects, excluded = idx.selectActiveProjects(cfg)
	idx.mu.Lock()
	idx.excludedProjects = excluded
	idx.mu.Unlock()

	if len(projects) == 0 {
		return nil, false, true
	}

	now := idx.store.now()
	due := make([]string, 0, len(projects))
	for _, proj := range projects {
		if _, _, skip := idx.checkMetaFresh("project", proj, "", force, now); !skip {
			due = append(due, proj)
		}
	}

	if len(due) == 0 {
		return projects, false, true
	}

	idx.setState(true, true, "datasets")

	ok = idx.runBoundedItems(ctx, cfg.MaxConcurrency, len(due), func(i int) bool {
		if idx.hasPrefetch() {
			if _, pfOK := idx.drainPrefetch(ctx, cfg, false); !pfOK {
				return false
			}
		}

		return idx.refreshProjectDatasets(ctx, cfg, due[i], force)
	})

	return projects, true, ok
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
	page, notModified, err := idx.store.rest.ListDatasetSummariesWithETag(ctx, project, reusableETag(prev, hasPrev, force))
	if err != nil {
		return idx.handleListError("project", project, "", err, now)
	}

	idx.recordSuccess()
	if notModified {
		if idx.touchProjectDatasetsNotModified(cfg, project, prev, page.ETag, fetchStarted) {
			return true
		}

		// Cached dataset_list_cache row was evicted while index_meta retained ETag:
		// re-fetch unconditionally to recover the dataset list.
		if err = idx.limiter.wait(ctx); err != nil {
			return false
		}
		fetchStarted = idx.store.fetchStartTime()
		page, _, err = idx.store.rest.ListDatasetSummariesWithETag(ctx, project, "")
		if err != nil {
			return idx.handleListError("project", project, "", err, now)
		}
		idx.recordSuccess()
	}

	idx.persistProjectDatasetPage(cfg, project, page, prev, hasPrev, fetchStarted)

	return true
}

func (idx *catalogIndexer) touchProjectDatasetsNotModified(
	cfg IndexConfig,
	project string,
	prev indexMetaRow,
	refreshedETag string,
	fetchStarted time.Time,
) bool {
	key := strings.ToLower(project)
	idx.store.mu.Lock()
	delete(idx.store.negCache, "list:datasets:"+key)
	entry, hasMem := idx.store.datasetLists[key]
	if hasMem && !entry.partial {
		entry.loadedAt = fetchStarted
		idx.store.datasetLists[key] = entry
	}
	idx.store.mu.Unlock()

	if idx.store.disk == nil {
		return hasMem && !entry.partial
	}

	if idx.store.policy.ttlForProject(project) <= 0 {
		if !hasMem || entry.partial {
			return false
		}
	} else if !idx.store.disk.touchDatasetListFetchedAt(project, fetchStarted) {
		return false
	}
	idx.store.healVPCBlockedIfNeeded(project, fetchStarted)

	streak := prev.UnchangedStreak + 1
	ttl, rolledNewestNS := idx.store.effectiveProjectTTLWithMeta(cfg, project, streak, fetchStarted)
	idx.store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:       "project",
		ProjectLower:    key,
		ETag:            firstNonEmpty(refreshedETag, prev.ETag),
		ContentHash:     prev.ContentHash,
		NewestTableNS:   max(prev.NewestTableNS, rolledNewestNS),
		UnchangedStreak: streak,
		Status:          prev.Status,
		FetchedAt:       fetchStarted.UnixNano(),
		ExpiresAt:       fetchStarted.Add(ttl).UnixNano(),
	}, fetchStarted)

	return true
}

// listScopeName names a list request for logs and the status's
// LastErrorScope.
func listScopeName(scopeKind, project, dataset string) string {
	switch scopeKind {
	case "project":
		return "datasets of " + project
	case "dataset":
		return "tables of " + project + "." + dataset
	default:
		return "the project list"
	}
}

func listNegCacheKey(scopeKind, project, dataset string) string {
	switch scopeKind {
	case "projects":
		return "list:projects"
	case "project":
		return "list:datasets:" + strings.ToLower(project)
	case "dataset":
		return "list:tables:" + strings.ToLower(project+"."+dataset)
	default:
		return ""
	}
}

func (idx *catalogIndexer) recordTransientListNeg(scopeKind, project, dataset string, now time.Time) {
	negKey := listNegCacheKey(scopeKind, project, dataset)
	if negKey == "" {
		return
	}

	idx.store.mu.Lock()
	recordNegBackoff(idx.store.negCache, negKey, now)
	idx.store.mu.Unlock()
}

func (idx *catalogIndexer) checkMetaFresh(scopeKind, project, dataset string, force bool, now time.Time) (indexMetaRow, bool, bool) {
	if !force {
		if negKey := listNegCacheKey(scopeKind, project, dataset); negKey != "" {
			idx.store.mu.RLock()
			negActive := isNegActive(idx.store.negCache, negKey, now)
			idx.store.mu.RUnlock()
			if negActive {
				return indexMetaRow{}, false, true
			}
		}
	}

	if idx.store.disk == nil {
		return indexMetaRow{}, false, false
	}

	if !force && idx.store.disk.isVPCBlocked(project, now) {
		return indexMetaRow{}, false, true
	}

	prev, hasPrev := idx.store.disk.getIndexMeta(scopeKind, "", project, dataset)
	if !force && hasPrev && prev.ExpiresAt > now.UnixNano() && prev.Status != "unindexed" && prev.Status != "is_partial" {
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
	ttl, rolledNewestNS := idx.store.effectiveProjectTTLWithMeta(cfg, project, streak, fetchStarted)
	if partial {
		ttl = min(ttl, partialProjectRetryTTL)
	}
	idx.store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:       "project",
		ProjectLower:    key,
		ETag:            page.ETag,
		ContentHash:     hash,
		NewestTableNS:   max(prev.NewestTableNS, rolledNewestNS),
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

func (idx *catalogIndexer) runStageTables(ctx context.Context, cfg IndexConfig, activeProjects []string, force bool) (didWork, ok bool) {
	datasets := idx.collectDueDatasets(cfg, activeProjects, force)
	if len(datasets) == 0 {
		return false, true
	}

	idx.setState(true, true, "tables")

	datasets, ok = idx.runStageTablesInfoSchema(ctx, cfg, activeProjects, datasets, force)
	if !ok {
		return true, false
	}
	if len(datasets) == 0 {
		return true, true
	}

	var vpcAborted sync.Map

	ok = idx.runBoundedItems(ctx, cfg.MaxConcurrency, len(datasets), func(i int) bool {
		if idx.hasPrefetch() {
			if _, pfOK := idx.drainPrefetch(ctx, cfg, false); !pfOK {
				return false
			}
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

	return true, ok
}

func (idx *catalogIndexer) collectDueDatasets(cfg IndexConfig, activeProjects []string, force bool) []DatasetSummary {
	locFilter := strings.TrimSpace(cfg.Location)
	var out []DatasetSummary
	seen := make(map[string]struct{})
	now := idx.store.now()

	addDS := func(ds DatasetSummary) {
		if !datasetMatchesIndexScope(ds, locFilter) {
			return
		}

		key := strings.ToLower(ds.Ref.Project) + "." + strings.ToLower(ds.Ref.Dataset)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}

		if _, _, skip := idx.checkMetaFresh("dataset", ds.Ref.Project, ds.Ref.Dataset, force, now); skip {
			return
		}

		out = append(out, ds)
	}

	for _, proj := range activeProjects {
		if !force && idx.store.disk != nil && idx.store.disk.isVPCBlocked(proj, now) {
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

	usage := idx.store.datasetUsageScoresAt(idx.store.now())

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
	page, notModified, err := idx.store.rest.ListTablesWithETag(ctx, project, dataset, reusableETag(prev, hasPrev, force))
	if err != nil {
		return idx.handleListError("dataset", project, dataset, err, now)
	}

	idx.recordSuccess()
	if notModified {
		if idx.touchDatasetTablesNotModified(cfg, project, dataset, prev, page.ETag, fetchStarted) {
			return true
		}

		// Cached table_list_cache row was evicted while index_meta retained ETag:
		// re-fetch unconditionally to recover the table list.
		if err = idx.limiter.wait(ctx); err != nil {
			return false
		}
		fetchStarted = idx.store.fetchStartTime()
		page, _, err = idx.store.rest.ListTablesWithETag(ctx, project, dataset, "")
		if err != nil {
			return idx.handleListError("dataset", project, dataset, err, now)
		}
		idx.recordSuccess()
	}

	idx.persistDatasetTablesPage(cfg, project, dataset, page, prev, hasPrev, fetchStarted, true, "")

	return true
}

func (idx *catalogIndexer) touchDatasetTablesNotModified(
	cfg IndexConfig,
	project, dataset string,
	prev indexMetaRow,
	refreshedETag string,
	fetchStarted time.Time,
) bool {
	key := strings.ToLower(project + "." + dataset)
	idx.store.mu.Lock()
	delete(idx.store.negCache, "list:tables:"+key)
	entry, hasMem := idx.store.tableLists[key]
	if hasMem && !entry.partial {
		entry.loadedAt = fetchStarted
		idx.store.tableLists[key] = entry
	}
	idx.store.mu.Unlock()

	if idx.store.disk == nil {
		return hasMem && !entry.partial
	}

	if idx.store.policy.ttlForProject(project) <= 0 {
		if !hasMem || entry.partial {
			return false
		}
	} else if !idx.store.disk.touchTableListFetchedAt(project, dataset, fetchStarted) {
		return false
	}
	idx.store.healVPCBlockedIfNeeded(project, fetchStarted)

	streak := prev.UnchangedStreak + 1
	ttl := idx.store.effectiveDatasetTTLWithMeta(cfg, project, dataset, prev.NewestTableNS, streak, fetchStarted)
	idx.store.disk.putIndexMeta(indexMetaRow{
		ScopeKind:       "dataset",
		ProjectLower:    strings.ToLower(project),
		DatasetLower:    strings.ToLower(dataset),
		ETag:            firstNonEmpty(refreshedETag, prev.ETag),
		ContentHash:     prev.ContentHash,
		NewestTableNS:   prev.NewestTableNS,
		UnchangedStreak: streak,
		Status:          prev.Status,
		FetchedAt:       fetchStarted.UnixNano(),
		ExpiresAt:       fetchStarted.Add(ttl).UnixNano(),
	}, fetchStarted)

	return true
}

func (idx *catalogIndexer) persistDatasetTablesPage(
	cfg IndexConfig,
	project, dataset string,
	page TableListPage,
	prev indexMetaRow,
	hasPrev bool,
	fetchStarted time.Time,
	healVPC bool,
	statusOverride string,
) {
	key := strings.ToLower(project + "." + dataset)
	tables := page.Tables
	if !healVPC && len(tables) > 0 {
		tables = idx.preserveExistingTableLabels(key, project, dataset, tables)
	}

	idx.store.mu.Lock()
	delete(idx.store.negCache, "list:tables:"+key)
	idx.store.putTableListLocked(key, tables, fetchStarted, page.Truncated)
	idx.store.mu.Unlock()

	if idx.store.disk == nil {
		return
	}

	idx.store.disk.putTableListWithOptions(project, dataset, tables, page.Truncated, healVPC, fetchStarted)
	if healVPC {
		idx.store.healVPCBlockedIfNeeded(project, fetchStarted)
	}

	hashItems := make([]string, 0, len(page.Tables))
	newestNS := prev.NewestTableNS
	for _, t := range page.Tables {
		hashItems = append(hashItems, strings.ToLower(t.Ref.Table)+"|"+strings.ToLower(string(t.Type)))
		if !t.CreationTime.IsZero() {
			newestNS = max(newestNS, t.CreationTime.UnixNano())
		}
	}

	status := statusOverride
	if status == "" {
		status = listMetaStatus(len(page.Tables), page.Truncated)
	}
	hash := hashStrings(hashItems)
	streak := nextUnchangedStreak(prev, hasPrev, status, hash)
	ttl := idx.store.effectiveDatasetTTLWithMeta(cfg, project, dataset, newestNS, streak, fetchStarted)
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

func (idx *catalogIndexer) preserveExistingTableLabels(key, project, dataset string, tables []TableSummary) []TableSummary {
	existing := idx.existingDatasetTableLabels(key, project, dataset)
	if len(existing) == 0 {
		return tables
	}

	out := make([]TableSummary, len(tables))
	for i, ts := range tables {
		if len(ts.Labels) == 0 {
			if labels := existing[strings.ToLower(ts.Ref.Table)]; len(labels) > 0 {
				ts.Labels = cloneLabels(labels)
			}
		}
		out[i] = ts
	}

	return out
}

func (idx *catalogIndexer) existingDatasetTableLabels(key, project, dataset string) map[string]map[string]string {
	var existing map[string]map[string]string
	if idx.store.disk != nil {
		existing = idx.store.disk.loadDatasetTableLabels(project, dataset)
	}

	idx.store.mu.RLock()
	if entry, ok := idx.store.tableLists[key]; ok {
		for _, ts := range entry.tables {
			if len(ts.Labels) == 0 {
				continue
			}
			if existing == nil {
				existing = make(map[string]map[string]string)
			}
			existing[strings.ToLower(ts.Ref.Table)] = cloneLabels(ts.Labels)
		}
	}
	idx.store.mu.RUnlock()

	return existing
}

func (idx *catalogIndexer) handleListError(scopeKind, project, dataset string, err error, now time.Time) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}

	scope := listScopeName(scopeKind, project, dataset)

	if errors.Is(err, ErrRateLimited) {
		idx.recordRateLimit(scope, err)

		return false
	}

	idx.recordError(scope, err)

	if idx.store.disk == nil {
		idx.recordTransientListNeg(scopeKind, project, dataset, now)

		return true
	}

	if errors.Is(err, ErrVPCServiceControls) {
		idx.store.disk.markVPCBlocked(project, err.Error(), now)

		return true
	}

	// Only a denial or an object BigQuery refuses (an unlinked linked
	// dataset) tombstones the scope for a day; credentials that failed
	// (HTTP 401, no token) back off like any transient error, so the
	// index recovers as soon as they work again.
	if errors.Is(err, errAccessDenied) || errors.Is(err, errInvalidObject) {
		idx.store.disk.putIndexMeta(indexMetaRow{
			ScopeKind:    scopeKind,
			ProjectLower: strings.ToLower(project),
			DatasetLower: strings.ToLower(dataset),
			Status:       "forbidden",
			Reason:       err.Error(),
			FetchedAt:    now.UnixNano(),
			ExpiresAt:    now.Add(forbiddenTombstoneTTL).UnixNano(),
		}, now)

		return true
	}

	idx.recordTransientListNeg(scopeKind, project, dataset, now)

	return true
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
