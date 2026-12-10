package catalog

import (
	"context"
	"database/sql"
	"log/slog"
	"maps"
	"math"
	"strings"
	"time"
)

const (
	usageCoalesceWindow     = 10 * time.Minute
	usageHalfLife           = 7 * 24 * time.Hour
	usageFlushInterval      = 10 * time.Second
	maxPendingUsageFlushes  = 2048
	maxUsageCoalesceEntries = maxNegCacheEntries

	usageHotScoreThreshold  = 3.0
	usageHotRecencyWindow   = 24 * time.Hour
	usageWarmScoreThreshold = 0.5
	usageWarmRecencyWindow  = 7 * 24 * time.Hour

	volatilityDynamicWindow   = 24 * time.Hour
	volatilityStaticAge       = 30 * time.Hour * 24
	maxVolatilityBackoffExp   = 6
	maxScheduleDeltaEntries   = 1024
	maxScheduleBatchLookupRow = 128
)

type datasetUsageKey struct {
	projectLower string
	datasetLower string
}

type pendingUsageHit struct {
	projectLower string
	datasetLower string
	lastHitAt    int64
	deltaScore   float64
	deltaCount   int
}

type usageRow struct {
	hitScore  float64
	lastHitAt int64
	hitCount  int
}

type metaVolatility struct {
	newestTableNS   int64
	unchangedStreak int
}

type scheduleSnapshot struct {
	usage         map[datasetUsageKey]usageRow
	datasetMeta   map[datasetUsageKey]metaVolatility
	projectMeta   map[string]metaVolatility
	dsMetaDelta   map[datasetUsageKey]metaVolatility
	projMetaDelta map[string]metaVolatility
}

func (s scheduleSnapshot) lookupDatasetMeta(key datasetUsageKey) metaVolatility {
	if mv, ok := s.dsMetaDelta[key]; ok {
		return mv
	}

	return s.datasetMeta[key]
}

func (s scheduleSnapshot) lookupProjectMeta(projLower string) (metaVolatility, bool) {
	if mv, ok := s.projMetaDelta[projLower]; ok {
		return mv, true
	}

	mv, ok := s.projectMeta[projLower]

	return mv, ok
}

type usageTracker struct {
	store         *Store
	flushInterval time.Duration

	coalesceAt        map[datasetUsageKey]time.Time
	pending           map[datasetUsageKey]pendingUsageHit
	memUsage          map[datasetUsageKey]usageRow
	pendingFullWarned bool
	flushLoopStarted  bool
	flushWakeCh       chan struct{}
}

func newUsageTracker(store *Store) *usageTracker {
	return &usageTracker{
		store:         store,
		flushInterval: usageFlushInterval,
		coalesceAt:    make(map[datasetUsageKey]time.Time),
		pending:       make(map[datasetUsageKey]pendingUsageHit),
		memUsage:      make(map[datasetUsageKey]usageRow),
		flushWakeCh:   make(chan struct{}, 1),
	}
}

// RecordDatasetHit records an immediate dataset usage hit (for example when
// an embedder expands a dataset in a schema explorer or selects a search hit),
// bypassing the 10-minute keystroke coalescing window (M2). Temporary
// (_-prefixed) datasets and incomplete identifiers are ignored.
func (s *Store) RecordDatasetHit(project, dataset string) {
	if s == nil || s.usage == nil {
		return
	}

	s.usage.record(project, dataset, false)
}

func (s *Store) recordCoalescedDatasetHit(project, dataset string) {
	if s == nil || s.usage == nil {
		return
	}

	s.usage.record(project, dataset, true)
}

func (s *Store) canPersistUsage() bool {
	return s.disk != nil && s.disk.canPersistProjects()
}

func (s *Store) canPersistProjectUsage(project string) bool {
	return s.disk != nil && s.policy.ttlForProject(project) > 0
}

func (u *usageTracker) record(project, dataset string, coalesce bool) {
	projLower := strings.ToLower(strings.TrimSpace(project))
	dsLower := strings.ToLower(strings.TrimSpace(dataset))
	if projLower == "" || dsLower == "" || isTempDataset(dsLower) {
		return
	}

	now := u.store.now()
	nowNS := now.UnixNano()
	key := datasetUsageKey{projectLower: projLower, datasetLower: dsLower}
	canPersist := u.store.canPersistProjectUsage(projLower)

	u.store.usageMu.Lock()
	if coalesce && !u.allowCoalescedLocked(key, now) {
		u.store.usageMu.Unlock()

		return
	}

	var (
		warnPendingCap  bool
		shouldStartLoop bool
		shouldWakeFlush bool
	)
	if !canPersist {
		// Maintain bounded in-memory decayed usage when persistence is disabled
		// (memory-only Store or CacheTTLSeconds <= 0).
		cur := u.memUsage[key]
		u.memUsage[key] = usageRow{
			hitScore:  decayUsageScore(cur.hitScore, cur.lastHitAt, nowNS) + 1.0,
			lastHitAt: max(cur.lastHitAt, nowNS),
			hitCount:  cur.hitCount + 1,
		}
		if len(u.memUsage) > maxPendingUsageFlushes {
			evictOldestUsageRow(u.memUsage, key)
		}
	} else {
		warnPendingCap = u.bufferPendingLocked(key, nowNS)
		shouldStartLoop = u.shouldStartFlushLoopLocked()
		shouldWakeFlush = u.flushLoopStarted && len(u.pending) >= maxPendingUsageFlushes/2
	}
	u.store.usageMu.Unlock()

	if warnPendingCap {
		u.store.logger.Warn(
			"catalog usage flush buffer reached limit; evicted oldest pending hit",
			slog.Int("max_pending_usage_flushes", maxPendingUsageFlushes),
		)
	}

	if shouldStartLoop {
		u.startFlushLoop()
	} else if shouldWakeFlush {
		select {
		case u.flushWakeCh <- struct{}{}:
		default:
		}
	}
}

func (u *usageTracker) allowCoalescedLocked(key datasetUsageKey, now time.Time) bool {
	if prev, ok := u.coalesceAt[key]; ok && now.Sub(prev) < usageCoalesceWindow {
		return false
	}

	if _, exists := u.coalesceAt[key]; !exists && len(u.coalesceAt) >= maxUsageCoalesceEntries {
		u.evictCoalesceLocked(now)
	}

	u.coalesceAt[key] = now

	return true
}

func (u *usageTracker) evictCoalesceLocked(now time.Time) {
	for k, ts := range u.coalesceAt {
		if now.Sub(ts) >= usageCoalesceWindow {
			delete(u.coalesceAt, k)
		}
	}

	if len(u.coalesceAt) < maxUsageCoalesceEntries {
		return
	}

	var (
		oldestKey datasetUsageKey
		oldestAt  time.Time
		hasOldest bool
	)
	for k, ts := range u.coalesceAt {
		if !hasOldest || ts.Before(oldestAt) {
			oldestKey = k
			oldestAt = ts
			hasOldest = true
		}
	}
	if hasOldest {
		delete(u.coalesceAt, oldestKey)
	}
}

func (u *usageTracker) bufferPendingLocked(key datasetUsageKey, nowNS int64) bool {
	if !u.store.canPersistProjectUsage(key.projectLower) {
		return false
	}

	if existing, exists := u.pending[key]; exists {
		existing.deltaScore = decayUsageScore(existing.deltaScore, existing.lastHitAt, nowNS) + 1.0
		existing.lastHitAt = max(existing.lastHitAt, nowNS)
		existing.deltaCount++
		u.pending[key] = existing

		return false
	}

	warned := false
	if len(u.pending) >= maxPendingUsageFlushes {
		evictOldestPendingHit(u.pending)
		if !u.pendingFullWarned {
			u.pendingFullWarned = true
			warned = true
		}
	}

	u.pending[key] = pendingUsageHit{
		projectLower: key.projectLower,
		datasetLower: key.datasetLower,
		lastHitAt:    nowNS,
		deltaScore:   1.0,
		deltaCount:   1,
	}

	return warned
}

func evictOldestPendingHit(m map[datasetUsageKey]pendingUsageHit) {
	var (
		oldestKey datasetUsageKey
		oldestNS  int64
		hasOldest bool
	)
	for k, v := range m {
		if !hasOldest || v.lastHitAt < oldestNS {
			oldestKey = k
			oldestNS = v.lastHitAt
			hasOldest = true
		}
	}
	if hasOldest {
		delete(m, oldestKey)
	}
}

func evictOldestUsageRow(m map[datasetUsageKey]usageRow, keep datasetUsageKey) {
	var (
		oldestKey datasetUsageKey
		oldestNS  int64
		hasOldest bool
	)
	for k, v := range m {
		if k == keep {
			continue
		}
		if !hasOldest || v.lastHitAt < oldestNS {
			oldestKey = k
			oldestNS = v.lastHitAt
			hasOldest = true
		}
	}
	if hasOldest {
		delete(m, oldestKey)
	}
}

func (u *usageTracker) shouldStartFlushLoopLocked() bool {
	if u.flushLoopStarted || !u.store.canPersistUsage() {
		return false
	}

	return len(u.pending) > 0
}

func (u *usageTracker) startFlushLoop() {
	u.store.mu.Lock()
	if u.store.closed {
		u.store.mu.Unlock()

		return
	}

	u.store.usageMu.Lock()
	if u.flushLoopStarted {
		u.store.usageMu.Unlock()
		u.store.mu.Unlock()

		return
	}
	u.flushLoopStarted = true
	u.store.usageMu.Unlock()

	u.store.wg.Add(1)
	u.store.mu.Unlock()

	go u.runFlushLoop()
}

func (u *usageTracker) runFlushLoop() {
	defer u.store.wg.Done()

	interval := u.flushInterval
	if interval <= 0 {
		interval = usageFlushInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-u.store.ctx.Done():
			return
		case <-ticker.C:
			u.flush()
		case <-u.flushWakeCh:
			u.flush()
		}
	}
}

func (u *usageTracker) flush() {
	if u == nil || !u.store.canPersistUsage() {
		return
	}

	u.store.usageMu.Lock()
	if len(u.pending) == 0 {
		u.store.usageMu.Unlock()

		return
	}

	batch := make([]pendingUsageHit, 0, len(u.pending))
	for _, hit := range u.pending {
		batch = append(batch, hit)
	}
	clear(u.pending)
	u.pendingFullWarned = false
	u.store.usageMu.Unlock()

	u.store.disk.flushUsageHits(batch)
}

func (u *usageTracker) lookupPendingOrMem(key datasetUsageKey) (pending pendingUsageHit, hasPending bool, mem usageRow, hasMem bool) {
	canPersist := u.store.canPersistProjectUsage(key.projectLower)
	u.store.usageMu.Lock()
	if canPersist {
		pending, hasPending = u.pending[key]
	} else {
		mem, hasMem = u.memUsage[key]
	}
	u.store.usageMu.Unlock()

	return pending, hasPending, mem, hasMem
}

func (u *usageTracker) snapshotPendingAndMem() (pending map[datasetUsageKey]pendingUsageHit, mem map[datasetUsageKey]usageRow) {
	u.store.usageMu.Lock()
	if len(u.pending) > 0 {
		pending = maps.Clone(u.pending)
	}
	if len(u.memUsage) > 0 {
		mem = maps.Clone(u.memUsage)
	}
	u.store.usageMu.Unlock()

	return pending, mem
}

// flushUsageHits persists batched usage increments using a single atomic SQLite
// exponential-decay UPSERT per dataset so concurrent processes never lose
// updates via read-modify-write (M2).
func (c *diskCache) filterPersistableUsageHits(hits []pendingUsageHit) []pendingUsageHit {
	if c.policy.baseTTL > 0 {
		return hits
	}

	filtered := make([]pendingUsageHit, 0, len(hits))
	for _, h := range hits {
		if c.policy.ttlForProject(h.projectLower) > 0 {
			filtered = append(filtered, h)
		}
	}

	return filtered
}

func (c *diskCache) flushUsageHits(hits []pendingUsageHit) {
	if len(hits) == 0 || !c.canPersistProjects() {
		return
	}

	hits = c.filterPersistableUsageHits(hits)
	if len(hits) == 0 {
		return
	}

	const upsertUsageSQL = `INSERT INTO dataset_usage (project_lower, dataset_lower, last_hit_at, hit_score, hit_count)
	VALUES (?, ?, ?, ?, ?)
	ON CONFLICT(project_lower, dataset_lower) DO UPDATE SET
		hit_score   = dataset_usage.hit_score * POWER(0.5, MAX(0.0, CAST(excluded.last_hit_at - dataset_usage.last_hit_at AS REAL)) / ?) + excluded.hit_score,
		last_hit_at = MAX(dataset_usage.last_hit_at, excluded.last_hit_at),
		hit_count   = dataset_usage.hit_count + excluded.hit_count`

	halfLifeNS := float64(usageHalfLife)
	now := c.now()

	for start := 0; start < len(hits); start += maxBulkWriteChunkRows {
		end := min(start+maxBulkWriteChunkRows, len(hits))
		chunk := hits[start:end]

		db, release, err := c.acquireDB(true)
		if err != nil {
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
		tx, txErr := db.BeginTx(ctx, nil)
		if txErr == nil {
			txErr = execUsageChunk(ctx, tx, upsertUsageSQL, chunk, halfLifeNS)
			if txErr == nil {
				txErr = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
		}
		if txErr == nil && end == len(hits) {
			c.maybePruneOnWrite(ctx, db, now)
		}
		cancel()
		release()

		if txErr != nil {
			c.resetIfCorrupt(db, txErr)

			return
		}
	}

	c.markScheduleDirty()
}

func execUsageChunk(ctx context.Context, tx *sql.Tx, query string, chunk []pendingUsageHit, halfLifeNS float64) error {
	stmt, err := tx.PrepareContext(ctx, query)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, h := range chunk {
		if _, err := stmt.ExecContext(ctx, h.projectLower, h.datasetLower, h.lastHitAt, h.deltaScore, h.deltaCount, halfLifeNS); err != nil {
			return err
		}
	}

	return nil
}

// updateDatasetNewestTableNS advances index_meta.newest_table_ns (canonical
// UnixNano, C4) for a dataset when tables.get or list paths observe a newer
// creation/modification timestamp. When no index_meta row exists yet, it seeds
// a non-fresh placeholder (status='unindexed', expires_at=now+retentionTTL) so
// the background indexer still lists the dataset while preserving the observed
// newest_table_ns and letting pruneExpired reap abandoned placeholders.
func (c *diskCache) updateDatasetNewestTableNS(project, dataset string, newestNS int64, now time.Time) {
	if newestNS <= 0 || c.policy.ttlForProject(project) <= 0 {
		return
	}

	projLower := strings.ToLower(strings.TrimSpace(project))
	dsLower := strings.ToLower(strings.TrimSpace(dataset))
	if projLower == "" || dsLower == "" || isTempDataset(dsLower) {
		return
	}

	db, release, err := c.acquireDB(true)
	if err != nil {
		return
	}

	placeholderExpNS := now.Add(c.indexRetentionTTL()).UnixNano()

	ctx, cancel := context.WithTimeout(context.Background(), diskCacheOpTimeout)
	_, execErr := db.ExecContext(
		ctx,
		`INSERT INTO index_meta (
			scope_kind, billing_lower, project_lower, dataset_lower,
			newest_table_ns, status, fetched_at, expires_at
		)
		VALUES ('dataset', '', ?, ?, ?, 'unindexed', ?, ?)
		ON CONFLICT(scope_kind, billing_lower, project_lower, dataset_lower) DO UPDATE SET
			newest_table_ns = MAX(index_meta.newest_table_ns, excluded.newest_table_ns),
			fetched_at      = CASE
				WHEN index_meta.status = 'unindexed' THEN MAX(index_meta.fetched_at, excluded.fetched_at)
				ELSE index_meta.fetched_at
			END,
			expires_at      = CASE
				WHEN index_meta.status = 'unindexed' THEN MAX(index_meta.expires_at, excluded.expires_at)
				ELSE index_meta.expires_at
			END`,
		projLower,
		dsLower,
		newestNS,
		now.UnixNano(),
		placeholderExpNS,
	)
	cancel()
	release()

	if execErr != nil {
		c.resetIfCorrupt(db, execErr)

		return
	}

	c.updateScheduleDatasetMeta(projLower, dsLower, newestNS, 0, false)
}

func (c *diskCache) markScheduleDirty() {
	c.scheduleMu.Lock()
	c.scheduleDirty = true
	c.scheduleGen++
	c.scheduleMu.Unlock()
}

func (c *diskCache) resetScheduleCache() {
	c.scheduleMu.Lock()
	c.scheduleDirty = true
	c.scheduleLoaded = false
	c.scheduleDataVersion = 0
	c.scheduleSnap = scheduleSnapshot{}
	c.scheduleGen++
	c.scheduleMu.Unlock()
}

func (c *diskCache) updateScheduleDatasetMeta(projLower, dsLower string, newestNS int64, streak int, replaceStreak bool) {
	key := datasetUsageKey{projectLower: projLower, datasetLower: dsLower}

	c.scheduleMu.Lock()
	defer c.scheduleMu.Unlock()

	if !c.scheduleLoaded || c.scheduleDirty {
		return
	}

	cur := c.scheduleSnap.lookupDatasetMeta(key)
	next := cur
	next.newestTableNS = max(cur.newestTableNS, newestNS)
	if replaceStreak {
		next.unchangedStreak = streak
	}
	if next == cur {
		return
	}

	if _, exists := c.scheduleSnap.dsMetaDelta[key]; !exists && len(c.scheduleSnap.dsMetaDelta) >= maxScheduleDeltaEntries {
		c.scheduleDirty = true
		c.scheduleGen++

		return
	}

	// Copy-on-write on the small delta map keeps previously returned snapshots
	// race-free for concurrent readers while avoiding 50k-row reloads.
	cloned := maps.Clone(c.scheduleSnap.dsMetaDelta)
	if cloned == nil {
		cloned = make(map[datasetUsageKey]metaVolatility, 8)
	}
	cloned[key] = next
	c.scheduleSnap.dsMetaDelta = cloned
}

func (c *diskCache) updateScheduleProjectMeta(projLower string, newestNS int64, streak int) {
	c.scheduleMu.Lock()
	defer c.scheduleMu.Unlock()

	if !c.scheduleLoaded || c.scheduleDirty {
		return
	}

	cur, _ := c.scheduleSnap.lookupProjectMeta(projLower)
	next := metaVolatility{
		newestTableNS:   max(cur.newestTableNS, newestNS),
		unchangedStreak: streak,
	}
	if next == cur {
		return
	}

	if _, exists := c.scheduleSnap.projMetaDelta[projLower]; !exists && len(c.scheduleSnap.projMetaDelta) >= maxScheduleDeltaEntries {
		c.scheduleDirty = true
		c.scheduleGen++

		return
	}

	cloned := maps.Clone(c.scheduleSnap.projMetaDelta)
	if cloned == nil {
		cloned = make(map[string]metaVolatility, 8)
	}
	cloned[projLower] = next
	c.scheduleSnap.projMetaDelta = cloned
}

func (c *diskCache) readDataVersion() (int64, bool) {
	db, release, err := c.acquireDB(false)
	if err != nil {
		return 0, false
	}
	defer release()

	return readSQLiteDataVersion(diskReadContext(), db)
}

func readSQLiteDataVersion(ctx context.Context, db *sql.DB) (int64, bool) {
	var dv int64
	if err := db.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&dv); err != nil {
		return 0, false
	}

	return dv, true
}

// tryGetFreshScheduleSnapshot returns the cached scheduleSnapshot if it has
// already been loaded and remains valid (verified via PRAGMA data_version once
// coverageRefreshInterval elapses). It never triggers a full 70k-row reload so
// interactive SearchCached stays fast and bounded on cold stores (P1-1).
func (c *diskCache) tryGetFreshScheduleSnapshot(now time.Time) (scheduleSnapshot, bool) {
	c.scheduleMu.Lock()
	if !c.scheduleLoaded || c.scheduleDirty {
		c.scheduleMu.Unlock()

		return scheduleSnapshot{}, false
	}

	if now.Sub(c.scheduleLoadedAt) < coverageRefreshInterval {
		snap := c.scheduleSnap
		c.scheduleMu.Unlock()

		return snap, true
	}

	lastDV := c.scheduleDataVersion
	gen := c.scheduleGen
	c.scheduleMu.Unlock()

	dv, ok := c.readDataVersion()
	if !ok {
		return scheduleSnapshot{}, false
	}

	if dv != lastDV {
		c.markScheduleDirty()

		return scheduleSnapshot{}, false
	}

	c.scheduleMu.Lock()
	if c.scheduleGen == gen && c.scheduleLoaded && !c.scheduleDirty {
		c.scheduleLoadedAt = now
		snap := c.scheduleSnap
		c.scheduleMu.Unlock()

		return snap, true
	}
	c.scheduleMu.Unlock()

	return scheduleSnapshot{}, false
}

func (c *diskCache) cachedScheduleSnapshot(now time.Time) scheduleSnapshot {
	c.scheduleMu.Lock()
	if !c.scheduleDirty && c.scheduleLoaded && now.Sub(c.scheduleLoadedAt) < coverageRefreshInterval {
		snap := c.scheduleSnap
		c.scheduleMu.Unlock()

		return snap
	}

	needReload := c.scheduleDirty || !c.scheduleLoaded
	lastDV := c.scheduleDataVersion
	gen := c.scheduleGen
	c.scheduleMu.Unlock()

	if !needReload {
		if dv, ok := c.readDataVersion(); ok && dv == lastDV {
			c.scheduleMu.Lock()
			if c.scheduleGen == gen && c.scheduleLoaded && !c.scheduleDirty {
				c.scheduleLoadedAt = now
				snap := c.scheduleSnap
				c.scheduleMu.Unlock()

				return snap
			}
			c.scheduleMu.Unlock()
		}
	}

	snap, dv, ok := c.queryScheduleSnapshotFromDB()
	if !ok {
		c.scheduleMu.Lock()
		snap = c.scheduleSnap
		c.scheduleMu.Unlock()

		return snap
	}

	c.scheduleMu.Lock()
	if c.scheduleGen == gen {
		c.scheduleSnap = snap
		c.scheduleLoadedAt = now
		c.scheduleDataVersion = dv
		c.scheduleLoaded = true
		c.scheduleDirty = false
	}
	c.scheduleMu.Unlock()

	return snap
}

func (c *diskCache) queryScheduleSnapshotFromDB() (scheduleSnapshot, int64, bool) {
	db, release, err := c.acquireDB(false)
	if err != nil {
		return scheduleSnapshot{}, 0, false
	}
	defer release()

	ctx := diskReadContext()
	dv, _ := readSQLiteDataVersion(ctx, db)

	usageLimit := c.maxDatasetUsage
	if usageLimit <= 0 {
		usageLimit = maxDiskCacheDatasetUsage
	}
	metaLimit := c.maxIndexMeta
	if metaLimit <= 0 {
		metaLimit = maxDiskCacheIndexMeta
	}

	snap := scheduleSnapshot{
		usage:       queryAllUsageRowsFromDB(ctx, db, usageLimit),
		datasetMeta: make(map[datasetUsageKey]metaVolatility),
		projectMeta: make(map[string]metaVolatility),
	}

	queryAllVolatilityFromDB(ctx, db, metaLimit, snap.datasetMeta, snap.projectMeta)

	return snap, dv, true
}

// queryDatasetScheduleBatch fetches dataset_usage and index_meta rows for only
// the bounded set of distinct (project_lower, dataset_lower) pairs returned by
// SearchCached, using primary-key lookups instead of loading all 70k rows (P1-1).
func (c *diskCache) queryDatasetScheduleBatch(keys []datasetUsageKey) scheduleSnapshot {
	if len(keys) == 0 {
		return scheduleSnapshot{}
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return scheduleSnapshot{}
	}
	defer release()

	ctx := diskReadContext()
	snap := scheduleSnapshot{
		usage:       make(map[datasetUsageKey]usageRow, len(keys)),
		datasetMeta: make(map[datasetUsageKey]metaVolatility, len(keys)),
	}

	for start := 0; start < len(keys); start += maxScheduleBatchLookupRow {
		end := min(start+maxScheduleBatchLookupRow, len(keys))
		chunk := keys[start:end]
		queryUsageBatchFromDB(ctx, db, chunk, snap.usage)
		queryDatasetVolatilityBatchFromDB(ctx, db, chunk, snap.datasetMeta)
	}

	return snap
}

func sqlPairValuesPlaceholders(n int) string {
	var b strings.Builder
	b.Grow(n * 6)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("(?,?)")
	}

	return b.String()
}

func queryUsageBatchFromDB(
	ctx context.Context,
	db *sql.DB,
	chunk []datasetUsageKey,
	out map[datasetUsageKey]usageRow,
) {
	args := make([]any, 0, len(chunk)*2)
	for _, k := range chunk {
		args = append(args, k.projectLower, k.datasetLower)
	}

	//nolint:gosec // sqlPairValuesPlaceholders emits only "(?,?)" tokens.
	query := `SELECT project_lower, dataset_lower, hit_score, last_hit_at, hit_count
		        FROM dataset_usage
		       WHERE (project_lower, dataset_lower) IN (VALUES ` + sqlPairValuesPlaceholders(len(chunk)) + `)`
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			proj, ds string
			row      usageRow
		)
		if scanErr := rows.Scan(&proj, &ds, &row.hitScore, &row.lastHitAt, &row.hitCount); scanErr == nil && proj != "" && ds != "" {
			out[datasetUsageKey{projectLower: proj, datasetLower: ds}] = row
		}
	}
	_ = rows.Err()
}

func queryDatasetVolatilityBatchFromDB(
	ctx context.Context,
	db *sql.DB,
	chunk []datasetUsageKey,
	out map[datasetUsageKey]metaVolatility,
) {
	var b strings.Builder
	b.Grow(len(chunk) * 20)
	args := make([]any, 0, len(chunk)*2)
	for i, k := range chunk {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("('dataset','',?,?)")
		args = append(args, k.projectLower, k.datasetLower)
	}

	query := `SELECT project_lower, dataset_lower, newest_table_ns, unchanged_streak
		        FROM index_meta
		       WHERE (scope_kind, billing_lower, project_lower, dataset_lower) IN (VALUES ` + b.String() + `)`
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			proj, ds string
			mv       metaVolatility
		)
		if scanErr := rows.Scan(&proj, &ds, &mv.newestTableNS, &mv.unchangedStreak); scanErr == nil && proj != "" && ds != "" {
			out[datasetUsageKey{projectLower: proj, datasetLower: ds}] = mv
		}
	}
	_ = rows.Err()
}

func queryAllUsageRowsFromDB(ctx context.Context, db *sql.DB, limit int) map[datasetUsageKey]usageRow {
	rows, err := db.QueryContext(
		ctx,
		`SELECT project_lower, dataset_lower, hit_score, last_hit_at, hit_count
		   FROM dataset_usage
		  ORDER BY hit_score DESC, last_hit_at DESC
		  LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()

	out := make(map[datasetUsageKey]usageRow)
	for rows.Next() {
		var (
			proj, ds string
			row      usageRow
		)
		if scanErr := rows.Scan(&proj, &ds, &row.hitScore, &row.lastHitAt, &row.hitCount); scanErr == nil && proj != "" && ds != "" {
			out[datasetUsageKey{projectLower: proj, datasetLower: ds}] = row
		}
	}
	if rows.Err() != nil {
		return out
	}

	return out
}

func queryAllVolatilityFromDB(
	ctx context.Context,
	db *sql.DB,
	limit int,
	dsOut map[datasetUsageKey]metaVolatility,
	projOut map[string]metaVolatility,
) {
	rows, err := db.QueryContext(
		ctx,
		`SELECT scope_kind, project_lower, dataset_lower, newest_table_ns, unchanged_streak
		   FROM index_meta
		  WHERE scope_kind IN ('project', 'dataset') AND billing_lower = ''
		  LIMIT ?`,
		limit,
	)
	if err != nil {
		return
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			kind, proj, ds string
			newestNS       int64
			streak         int
		)
		if scanErr := rows.Scan(&kind, &proj, &ds, &newestNS, &streak); scanErr != nil || proj == "" {
			continue
		}

		switch kind {
		case "dataset":
			if ds == "" {
				continue
			}
			dsOut[datasetUsageKey{projectLower: proj, datasetLower: ds}] = metaVolatility{
				newestTableNS:   newestNS,
				unchangedStreak: streak,
			}
		case "project":
			projOut[proj] = metaVolatility{
				newestTableNS:   newestNS,
				unchangedStreak: streak,
			}
		}
	}
	_ = rows.Err()
}

// tableMetaNewestTableNS converts TableMeta's millisecond CreationTime and
// LastModifiedTime into canonical UnixNano (C4).
func tableMetaNewestTableNS(meta *TableMeta) int64 {
	if meta == nil {
		return 0
	}

	var newestNS int64
	if meta.CreationTime > 0 {
		newestNS = max(newestNS, time.UnixMilli(meta.CreationTime.Int64()).UTC().UnixNano())
	}
	if meta.LastModifiedTime > 0 {
		newestNS = max(newestNS, time.UnixMilli(meta.LastModifiedTime.Int64()).UTC().UnixNano())
	}

	return newestNS
}

// tableSummariesNewestTableNS extracts the maximum CreationTime in canonical
// UnixNano across a slice of TableSummary items (C4).
func tableSummariesNewestTableNS(tables []TableSummary) int64 {
	var newestNS int64
	for _, t := range tables {
		if !t.CreationTime.IsZero() {
			newestNS = max(newestNS, t.CreationTime.UnixNano())
		}
	}

	return newestNS
}

// unixMicrosToTableTime converts BigQuery INFORMATION_SCHEMA UNIX_MICROS
// timestamps into UTC time.Time at the wire boundary (C4).
func unixMicrosToTableTime(us int64) time.Time {
	if us <= 0 {
		return time.Time{}
	}

	return time.UnixMicro(us).UTC()
}

// unixMicrosToNS converts BigQuery INFORMATION_SCHEMA UNIX_MICROS timestamps
// into canonical UnixNano (C4).
func unixMicrosToNS(us int64) int64 {
	t := unixMicrosToTableTime(us)
	if t.IsZero() {
		return 0
	}

	return t.UnixNano()
}

// decayUsageScore computes the exponentially decayed usage score at nowNS using
// the 7-day half-life (matching SQLite's POWER(0.5, elapsed / halfLife)).
func decayUsageScore(score float64, lastHitNS, nowNS int64) float64 {
	if score <= 0 || lastHitNS <= 0 {
		return 0
	}

	elapsed := float64(nowNS - lastHitNS)
	if elapsed <= 0 {
		return score
	}

	return score * math.Pow(0.5, elapsed/float64(usageHalfLife))
}

func computeBaseRefreshTTL(cfg IndexConfig, isPriority bool, score float64, lastHitNS int64, now time.Time) time.Duration {
	hotTTL := cfg.HotRefreshTTL
	if hotTTL <= 0 {
		hotTTL = defaultHotRefreshTTL
	}
	warmTTL := cfg.WarmRefreshTTL
	if warmTTL <= 0 {
		warmTTL = defaultWarmRefreshTTL
	}
	coldTTL := cfg.ColdRefreshTTL
	if coldTTL <= 0 {
		coldTTL = defaultColdRefreshTTL
	}

	if isPriority {
		return hotTTL
	}

	nowNS := now.UnixNano()
	age := time.Duration(math.MaxInt64)
	if lastHitNS > 0 {
		if nowNS >= lastHitNS {
			age = time.Duration(nowNS - lastHitNS)
		} else {
			age = 0
		}
	}

	if score >= usageHotScoreThreshold && age <= usageHotRecencyWindow {
		return hotTTL
	}

	if score >= usageWarmScoreThreshold || age <= usageWarmRecencyWindow {
		return warmTTL
	}

	return coldTTL
}

func applyVolatilityMultiplier(
	base time.Duration,
	cfg IndexConfig,
	newestTableNS int64,
	unchangedStreak int,
	now time.Time,
) time.Duration {
	if unchangedStreak <= 0 {
		return base
	}

	nowNS := now.UnixNano()
	if newestTableNS > 0 {
		var tableAge time.Duration
		if nowNS > newestTableNS {
			tableAge = time.Duration(nowNS - newestTableNS)
		}

		// Dynamic target: a table was created/modified within 24h -> keep 1x base TTL.
		if tableAge <= volatilityDynamicWindow {
			return base
		}
	}

	staticCap := cfg.StaticRefreshTTL
	if staticCap <= 0 {
		staticCap = defaultStaticRefreshTTL
	}
	capTTL := max(base, staticCap)

	var factor int64
	if newestTableNS > 0 && nowNS > newestTableNS && time.Duration(nowNS-newestTableNS) > volatilityStaticAge {
		// Distribution/static target (>30d since newest table): jump immediately to 4x on
		// streak 1 and double monotonically up to StaticRefreshTTL.
		shift := min(unchangedStreak+1, maxVolatilityBackoffExp+2)
		factor = int64(1) << shift
	} else {
		shift := min(unchangedStreak, maxVolatilityBackoffExp)
		factor = int64(1) << shift
	}

	if base > 0 && factor > int64(capTTL/base) {
		return capTTL
	}

	return min(base*time.Duration(factor), capTTL)
}

func mergeUsageRow(dbRow usageRow, pending pendingUsageHit) usageRow {
	return usageRow{
		hitScore:  decayUsageScore(dbRow.hitScore, dbRow.lastHitAt, pending.lastHitAt) + pending.deltaScore,
		lastHitAt: max(dbRow.lastHitAt, pending.lastHitAt),
		hitCount:  dbRow.hitCount + pending.deltaCount,
	}
}

func isPriorityDataset(cfg IndexConfig, projLower, dsLower string) bool {
	for _, ref := range cfg.PriorityDatasets {
		if strings.EqualFold(strings.TrimSpace(ref.Project), projLower) &&
			strings.EqualFold(strings.TrimSpace(ref.Dataset), dsLower) {
			return true
		}
	}

	return false
}

func isPriorityProject(cfg IndexConfig, projLower string) bool {
	for _, p := range cfg.PriorityProjects {
		if strings.EqualFold(strings.TrimSpace(p), projLower) {
			return true
		}
	}

	for _, ref := range cfg.PriorityDatasets {
		if strings.EqualFold(strings.TrimSpace(ref.Project), projLower) {
			return true
		}
	}

	return false
}

func (s *Store) resolvedUsageForDataset(key datasetUsageKey, snap scheduleSnapshot, nowNS int64) (score float64, lastHitNS int64) {
	canPersist := s.canPersistProjectUsage(key.projectLower)
	var row usageRow
	if canPersist {
		row = snap.usage[key]
	}

	if s.usage != nil {
		p, hasPending, memRow, hasMem := s.usage.lookupPendingOrMem(key)
		if !canPersist {
			if hasMem {
				row = memRow
			}
		} else if hasPending {
			row = mergeUsageRow(row, p)
		}
	}

	return decayUsageScore(row.hitScore, row.lastHitAt, nowNS), row.lastHitAt
}

func (s *Store) rolledUpProjectSignals(projLower string, snap scheduleSnapshot, nowNS int64) (maxScore float64, maxLastHitNS, maxNewestNS int64) {
	for key, row := range snap.usage {
		if key.projectLower != projLower {
			continue
		}
		sc := decayUsageScore(row.hitScore, row.lastHitAt, nowNS)
		maxScore = max(maxScore, sc)
		maxLastHitNS = max(maxLastHitNS, row.lastHitAt)
	}

	if s.usage != nil {
		pendingScore, pendingHitNS := s.rollupPendingOrMemProjectUsage(projLower, snap, nowNS)
		maxScore = max(maxScore, pendingScore)
		maxLastHitNS = max(maxLastHitNS, pendingHitNS)
	}

	if pm, ok := snap.lookupProjectMeta(projLower); ok {
		maxNewestNS = max(maxNewestNS, pm.newestTableNS)
	}
	for key, dm := range snap.datasetMeta {
		if key.projectLower == projLower {
			maxNewestNS = max(maxNewestNS, dm.newestTableNS)
		}
	}
	for key, dm := range snap.dsMetaDelta {
		if key.projectLower == projLower {
			maxNewestNS = max(maxNewestNS, dm.newestTableNS)
		}
	}

	return maxScore, maxLastHitNS, maxNewestNS
}

func (s *Store) rollupPendingOrMemProjectUsage(projLower string, snap scheduleSnapshot, nowNS int64) (maxScore float64, maxLastHitNS int64) {
	pending, mem := s.usage.snapshotPendingAndMem()
	if !s.canPersistProjectUsage(projLower) {
		for key, row := range mem {
			if key.projectLower != projLower {
				continue
			}
			sc := decayUsageScore(row.hitScore, row.lastHitAt, nowNS)
			maxScore = max(maxScore, sc)
			maxLastHitNS = max(maxLastHitNS, row.lastHitAt)
		}

		return maxScore, maxLastHitNS
	}

	for key, p := range pending {
		if key.projectLower != projLower {
			continue
		}
		merged := mergeUsageRow(snap.usage[key], p)
		sc := decayUsageScore(merged.hitScore, merged.lastHitAt, nowNS)
		maxScore = max(maxScore, sc)
		maxLastHitNS = max(maxLastHitNS, merged.lastHitAt)
	}

	return maxScore, maxLastHitNS
}

func (s *Store) effectiveDatasetTTL(project, dataset string, now time.Time) time.Duration {
	cfg := s.currentIndexConfig()
	projLower := strings.ToLower(strings.TrimSpace(project))
	dsLower := strings.ToLower(strings.TrimSpace(dataset))
	if projLower == "" || dsLower == "" {
		return s.policy.ttlForProject(project)
	}

	var snap scheduleSnapshot
	if s.disk != nil {
		snap = s.disk.cachedScheduleSnapshot(now)
	}
	mv := snap.lookupDatasetMeta(datasetUsageKey{projectLower: projLower, datasetLower: dsLower})

	return s.effectiveDatasetTTLWithSnapshot(cfg, project, dataset, snap, mv.newestTableNS, mv.unchangedStreak, now)
}

func (s *Store) effectiveDatasetTTLWithMeta(
	cfg IndexConfig,
	project, dataset string,
	newestTableNS int64,
	unchangedStreak int,
	now time.Time,
) time.Duration {
	var snap scheduleSnapshot
	if s.disk != nil {
		snap = s.disk.cachedScheduleSnapshot(now)
	}

	return s.effectiveDatasetTTLWithSnapshot(cfg, project, dataset, snap, newestTableNS, unchangedStreak, now)
}

func (s *Store) effectiveDatasetTTLWithSnapshot(
	cfg IndexConfig,
	project, dataset string,
	snap scheduleSnapshot,
	newestTableNS int64,
	unchangedStreak int,
	now time.Time,
) time.Duration {
	projLower := strings.ToLower(strings.TrimSpace(project))
	dsLower := strings.ToLower(strings.TrimSpace(dataset))
	key := datasetUsageKey{projectLower: projLower, datasetLower: dsLower}

	score, lastHitNS := s.resolvedUsageForDataset(key, snap, now.UnixNano())
	base := computeBaseRefreshTTL(cfg, isPriorityDataset(cfg, projLower, dsLower), score, lastHitNS, now)
	ttl := applyVolatilityMultiplier(base, cfg, newestTableNS, unchangedStreak, now)

	if overrideTTL, hasOverride := s.policy.projectOverrideTTL(project); hasOverride {
		ttl = max(ttl, overrideTTL)
	}

	return ttl
}

func (s *Store) effectiveProjectTTLWithMeta(
	cfg IndexConfig,
	project string,
	unchangedStreak int,
	now time.Time,
) (ttl time.Duration, rolledNewestNS int64) {
	var snap scheduleSnapshot
	if s.disk != nil {
		snap = s.disk.cachedScheduleSnapshot(now)
	}

	return s.effectiveProjectTTLWithSnapshot(cfg, project, snap, unchangedStreak, now)
}

func (s *Store) effectiveProjectTTLWithSnapshot(
	cfg IndexConfig,
	project string,
	snap scheduleSnapshot,
	unchangedStreak int,
	now time.Time,
) (ttl time.Duration, rolledNewestNS int64) {
	projLower := strings.ToLower(strings.TrimSpace(project))
	maxScore, maxLastHitNS, rolledNewestNS := s.rolledUpProjectSignals(projLower, snap, now.UnixNano())

	base := computeBaseRefreshTTL(cfg, isPriorityProject(cfg, projLower), maxScore, maxLastHitNS, now)
	ttl = applyVolatilityMultiplier(base, cfg, rolledNewestNS, unchangedStreak, now)

	if overrideTTL, hasOverride := s.policy.projectOverrideTTL(project); hasOverride {
		ttl = max(ttl, overrideTTL)
	}

	return ttl, rolledNewestNS
}

func (s *Store) projectUsageScoresAt(now time.Time) map[string]float64 {
	nowNS := now.UnixNano()
	out := make(map[string]float64)
	canPersist := s.canPersistUsage()

	var snap scheduleSnapshot
	if canPersist {
		snap = s.disk.cachedScheduleSnapshot(now)
		for key, row := range snap.usage {
			sc := decayUsageScore(row.hitScore, row.lastHitAt, nowNS)
			if sc > out[key.projectLower] {
				out[key.projectLower] = sc
			}
		}
	}

	if s.usage == nil {
		return out
	}

	pending, mem := s.usage.snapshotPendingAndMem()
	for key, row := range mem {
		sc := decayUsageScore(row.hitScore, row.lastHitAt, nowNS)
		if sc > out[key.projectLower] {
			out[key.projectLower] = sc
		}
	}
	if !canPersist {
		return out
	}

	for key, p := range pending {
		merged := mergeUsageRow(snap.usage[key], p)
		sc := decayUsageScore(merged.hitScore, merged.lastHitAt, nowNS)
		if sc > out[key.projectLower] {
			out[key.projectLower] = sc
		}
	}

	return out
}

func (s *Store) datasetUsageScoresAt(now time.Time) map[string]float64 {
	nowNS := now.UnixNano()
	out := make(map[string]float64)
	canPersist := s.canPersistUsage()

	var snap scheduleSnapshot
	if canPersist {
		snap = s.disk.cachedScheduleSnapshot(now)
		for key, row := range snap.usage {
			out[key.projectLower+"."+key.datasetLower] = decayUsageScore(row.hitScore, row.lastHitAt, nowNS)
		}
	}

	if s.usage == nil {
		return out
	}

	pending, mem := s.usage.snapshotPendingAndMem()
	for key, row := range mem {
		out[key.projectLower+"."+key.datasetLower] = decayUsageScore(row.hitScore, row.lastHitAt, nowNS)
	}
	if !canPersist {
		return out
	}

	for key, p := range pending {
		merged := mergeUsageRow(snap.usage[key], p)
		out[key.projectLower+"."+key.datasetLower] = decayUsageScore(merged.hitScore, merged.lastHitAt, nowNS)
	}

	return out
}
