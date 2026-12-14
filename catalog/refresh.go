package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
)

// Errors returned by Store.RefreshTable.
var (
	// ErrFetchQueueFull reports that the asynchronous fetch queue holds
	// fetchQueueSize tables already, so no fetch was queued.
	ErrFetchQueueFull = errors.New("catalog fetch queue is full")
	// ErrStoreClosed reports a call on a closed Store.
	ErrStoreClosed = errors.New("catalog store is closed")
)

// RefreshStats reports what a refresh did to the Store's cached tables.
type RefreshStats struct {
	// Queued counts tables whose BigQuery fetch was queued by the call.
	Queued int `json:"queued"`
	// Stale counts cached tables marked for a refetch on their next lookup.
	// They keep serving their cached metadata until that fetch succeeds.
	Stale int `json:"stale"`
	// Evicted counts cached tables dropped from memory so that their next
	// lookup reads the disk cache again.
	Evicted int `json:"evicted"`
	// Static counts tables from schema_dirs or PutTable, which a refresh
	// leaves unchanged.
	Static int `json:"static"`
}

// Add returns the sum of r and o.
func (r RefreshStats) Add(o RefreshStats) RefreshStats {
	return RefreshStats{
		Queued:  r.Queued + o.Queued,
		Stale:   r.Stale + o.Stale,
		Evicted: r.Evicted + o.Evicted,
		Static:  r.Static + o.Static,
	}
}

// RefreshTable discards what the Store knows about ref so that the next
// lookup sees the table's current schema. Missing project and dataset are
// taken from the Store's defaults.
//
// With the BigQuery API enabled it queues a fetch right away and keeps
// serving the cached metadata until the fetch completes; subscribers run
// when it does. A fetch that finds no table drops the cached metadata from
// memory and the disk cache. With the API disabled it drops the in-memory
// entry so the next lookup reads the disk cache, which another process may
// have updated. Tables from schema_dirs or PutTable are left unchanged.
//
// RefreshTable never waits for the network. It fails with ErrFetchQueueFull
// when the fetch queue is full.
func (s *Store) RefreshTable(ref TableRef) (RefreshStats, error) {
	resolved := ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !resolved.IsComplete() {
		return RefreshStats{}, fmt.Errorf("%w: %q needs a project and dataset", ErrInvalidTableRef, ref.FullName())
	}

	now := s.now()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return RefreshStats{}, ErrStoreClosed
	}

	entry, key, found := s.getEntryFromMemoryLocked(resolved, now)
	if found && entry.static {
		s.mu.Unlock()

		return RefreshStats{Static: 1}, nil
	}

	lowerKey := resolved.NormalizedKey()
	delete(s.negCache, resolved.IdentityKey())
	delete(s.viewProbeNeg, lowerKey)
	delete(s.extMeta.checked, lowerKey)
	delete(s.latestParts, lowerKey)
	s.models.refreshOneLocked(lowerKey)
	s.routines.refreshOneLocked(lowerKey)
	s.invalidateDiskMissForLocked(resolved)

	if !s.opts.BigQueryAPIEnabled {
		var stats RefreshStats
		if found {
			s.deleteMemEntryLocked(key)
			stats.Evicted = 1
		}
		s.mu.Unlock()

		return stats, nil
	}
	s.mu.Unlock()

	if s.disk != nil {
		s.disk.deleteLatestPartition(resolved)
	}

	switch s.enqueueFetch(resolved) {
	case fetchQueued, fetchAlreadyPending:
		return RefreshStats{Queued: 1}, nil
	case fetchQueueFull:
		return RefreshStats{}, fmt.Errorf("%w: %d tables wait for a fetch; retry %s later", ErrFetchQueueFull, fetchQueueSize, resolved.FullName())
	case fetchStoreClosed:
		return RefreshStats{}, ErrStoreClosed
	default:
		return RefreshStats{}, nil
	}
}

// RefreshAll discards what the Store knows about every cached table and
// listing so that later lookups see current schemas.
//
// With the BigQuery API enabled, cached tables keep serving their metadata
// and each is refetched on its next lookup, so only tables still in use are
// fetched, through the Store's bounded fetch queue and workers. Cached
// dataset and table listings are dropped and listed again on their next use.
// With the API disabled, cached tables and listings are dropped from memory
// and reread from the disk cache on their next lookup. Tables from
// schema_dirs or PutTable are left unchanged. Negative lookup backoffs are
// cleared in both cases.
//
// RefreshAll queues no fetch itself and never waits for the network.
func (s *Store) RefreshAll() RefreshStats {
	now := s.now()

	var stats RefreshStats

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return stats
	}

	var maxFetchedAt int64
	for key, entry := range s.mem {
		switch {
		case entry.static:
			stats.Static++
		case s.opts.BigQueryAPIEnabled:
			stats.Stale++
			if !entry.fetchedAt.IsZero() && entry.fetchedAt.UnixNano() > maxFetchedAt {
				maxFetchedAt = entry.fetchedAt.UnixNano()
			}
		default:
			s.deleteMemEntryLocked(key)
			stats.Evicted++
		}
	}

	if s.opts.BigQueryAPIEnabled {
		// Advance refreshAt strictly past now, any previous refreshAt, and any
		// cached fetchedAt so same-tick calls or backward wall-clock steps
		// never fail to mark prior fetches stale.
		next := now.UnixNano() + 1
		if prev := s.refreshAt.Load(); next <= prev {
			next = prev + 1
		}
		if maxFetchedAt >= next {
			next = maxFetchedAt + 1
		}
		s.refreshAt.Store(next)
	}

	clear(s.datasetLists)
	clear(s.tableLists)
	clear(s.objectLists)
	s.objectListEntries = 0
	if !s.opts.BigQueryAPIEnabled {
		clear(s.projects)
	}
	clear(s.negCache)
	clear(s.liveRecheckAt)
	s.liveSearchRateLimitUntil = time.Time{}
	clear(s.semanticRecheckAt)
	s.maxSemanticRecheckWindow = 0
	clear(s.viewProbeNeg)
	s.extMeta.checked = nil
	s.extMeta.retryAt = time.Time{}
	s.extMeta.failures = 0
	if !s.opts.BigQueryAPIEnabled {
		s.extMeta.layouts = nil
		s.extMeta.loaded = false
		s.extMeta.fetchedAt = time.Time{}
	}
	clear(s.latestParts)
	s.models.refreshAllLocked()
	s.routines.refreshAllLocked()
	clear(s.dryRuns)
	s.dryRunOrder = s.dryRunOrder[:0]
	clear(s.dryRunNeg)
	s.bumpDryRunGenLocked()
	s.invalidateDiskMissesLocked()

	return stats
}

// fetchStartTime returns a timestamp for a newly initiated fetch that is never
// earlier than the last RefreshAll watermark, so a fetch that begins after
// RefreshAll on the same clock tick or after a backward clock step is not
// immediately misclassified as stale.
func (s *Store) fetchStartTime() time.Time {
	now := s.now()
	if at := s.refreshAt.Load(); at != 0 && now.UnixNano() < at {
		return time.Unix(0, at).UTC()
	}

	return now
}

// isStaleFetch reports whether metadata fetched at fetchedAt predates the
// last RefreshAll and must be fetched again.
func (s *Store) isStaleFetch(fetchedAt time.Time) bool {
	at := s.refreshAt.Load()

	return at != 0 && fetchedAt.UnixNano() < at
}

func (s *Store) deleteMemEntryLocked(key string) {
	if entry, ok := s.mem[key]; ok {
		if !entry.static && s.memDynamic > 0 {
			s.memDynamic--
		}
		s.staticBytes -= entry.staticBytes
		delete(s.mem, key)
		folded := strings.ToLower(key)
		keys := s.memLower[folded]
		if len(keys) <= 1 {
			delete(s.memLower, folded)
		} else if i := slices.Index(keys, key); i >= 0 {
			s.memLower[folded] = slices.Delete(keys, i, i+1)
		}
		s.costGen.Add(1)
	}
}

// forgetMissingTable drops the cached metadata of a table BigQuery reports
// as missing, from the disk cache and memory. Static entries stay. The disk
// row goes first, so a concurrent lookup cannot reload it into memory.
func (s *Store) forgetMissingTable(ref TableRef) {
	if s.disk != nil && ref.IsComplete() {
		s.disk.deleteTable(ref)
		s.disk.deleteLatestPartition(ref)
	}

	s.mu.Lock()
	if entry, key, ok := s.getEntryFromMemoryLocked(ref, s.now()); ok && !entry.static {
		s.deleteMemEntryLocked(key)
	}
	delete(s.latestParts, ref.NormalizedKey())
	s.invalidateDiskMissForLocked(ref)
	s.mu.Unlock()
}

type fetchEnqueueResult int

const (
	fetchNotNeeded fetchEnqueueResult = iota
	fetchQueued
	fetchAlreadyPending
	fetchInBackoff
	fetchQueueFull
	fetchStoreClosed
)

// warnFetchQueueFull logs once per episode that a fetch was dropped because
// the queue is full. The dropped table is fetched on a later lookup.
func (s *Store) warnFetchQueueFull(ref TableRef) {
	if s.fetchQueueFullWarned.CompareAndSwap(false, true) {
		s.logger.LogAttrs(context.Background(), slog.LevelWarn,
			"bigquery fetch queue is full; the table is fetched on a later lookup",
			slog.String("table", ref.FullName()), slog.Int("queue_size", fetchQueueSize))
	}
}

// CanRecheckTable reports whether ref currently has a live non-static
// in-memory cache entry whose fetchedAt timestamp is at least minAge old, is
// outside its semantic recheck cooldown window, and (when the BigQuery API is
// enabled) is neither pending a fetch nor in negative lookup backoff.
func (s *Store) CanRecheckTable(ref TableRef, minAge time.Duration) bool {
	if s == nil || minAge <= 0 {
		return false
	}

	resolved := ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !resolved.IsComplete() {
		return false
	}

	now := s.now()

	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.closed {
		return false
	}

	entry, _, found := s.lookupRecheckEntryLocked(resolved, now)
	if !found || entry.static || entry.fetchedAt.IsZero() || now.Sub(entry.fetchedAt) < minAge {
		return false
	}

	tableKey := resolved.IdentityKey()
	if last, ok := s.semanticRecheckAt[tableKey]; ok && now.Sub(last) < minAge {
		return false
	}

	if s.opts.BigQueryAPIEnabled {
		if _, pending := s.pending[tableKey]; pending {
			return false
		}

		if isNegActive(s.negCache, tableKey, now) {
			return false
		}
	}

	return true
}

// RecheckTable refreshes ref after a persistent semantic diagnostic if ref has
// a live non-static in-memory entry whose metadata is at least minAge old and
// ref has not been rechecked within minAge.
//
// Static tables (from schema_dirs or PutTable) are never rechecked and report
// RefreshStats{Static: 1}. When BigQueryAPIEnabled is false, an eligible table
// is dropped from memory (together with disk-miss memoization and cached latest
// partition) so the next lookup re-reads the disk cache. When BigQueryAPIEnabled
// is true, an eligible table is queued asynchronously without blocking; if the
// fetch queue is full, pending and cooldown state are rolled back and
// ErrFetchQueueFull is returned without emitting warnFetchQueueFull.
func (s *Store) RecheckTable(ref TableRef, minAge time.Duration) (RefreshStats, error) {
	if s == nil || minAge <= 0 {
		return RefreshStats{}, nil
	}

	resolved := ref.WithDefaults(s.opts.DefaultProject, s.opts.DefaultDataset)
	if !resolved.IsComplete() {
		return RefreshStats{}, nil
	}

	now := s.now()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return RefreshStats{}, ErrStoreClosed
	}

	entry, key, found := s.lookupRecheckEntryLocked(resolved, now)
	if !found {
		s.mu.Unlock()

		return RefreshStats{}, nil
	}

	if entry.static {
		s.mu.Unlock()

		return RefreshStats{Static: 1}, nil
	}

	if entry.fetchedAt.IsZero() || now.Sub(entry.fetchedAt) < minAge {
		s.mu.Unlock()

		return RefreshStats{}, nil
	}

	tableKey := resolved.IdentityKey()
	if last, ok := s.semanticRecheckAt[tableKey]; ok && now.Sub(last) < minAge {
		s.mu.Unlock()

		return RefreshStats{}, nil
	}

	if !s.opts.BigQueryAPIEnabled {
		s.recordSemanticRecheckLocked(tableKey, now, minAge)
		evicted := s.evictRecheckOfflineLocked(resolved, entry, key, resolved.NormalizedKey(), now)
		s.mu.Unlock()

		return RefreshStats{Evicted: evicted}, nil
	}

	if _, pending := s.pending[tableKey]; pending {
		s.mu.Unlock()

		return RefreshStats{}, nil
	}

	if isNegActive(s.negCache, tableKey, now) {
		s.mu.Unlock()

		return RefreshStats{}, nil
	}

	prevAt, hadPrev := s.semanticRecheckAt[tableKey]
	s.pending[tableKey] = struct{}{}
	s.recordSemanticRecheckLocked(tableKey, now, minAge)
	s.mu.Unlock()

	select {
	case s.fetchCh <- resolved:
		s.fetchQueueFullWarned.Store(false)

		return RefreshStats{Queued: 1}, nil
	default:
		s.mu.Lock()
		delete(s.pending, tableKey)
		if hadPrev {
			s.semanticRecheckAt[tableKey] = prevAt
		} else {
			delete(s.semanticRecheckAt, tableKey)
		}
		s.broadcastFetchDoneLocked()
		s.mu.Unlock()

		return RefreshStats{}, fmt.Errorf("%w: %d tables wait for a fetch; skipping semantic recheck for %s",
			ErrFetchQueueFull, fetchQueueSize, resolved.FullName())
	}
}

func (s *Store) evictRecheckOfflineLocked(
	resolved TableRef,
	entry cacheEntry,
	key, lowerKey string,
	now time.Time,
) int {
	if !strings.HasSuffix(resolved.Table, "*") {
		s.deleteMemEntryLocked(key)
		delete(s.latestParts, lowerKey)
		s.invalidateDiskMissForLocked(resolved)
		if entry.meta != nil && entry.meta.Ref.NormalizedKey() != lowerKey {
			delete(s.latestParts, entry.meta.Ref.NormalizedKey())
			s.invalidateDiskMissForLocked(entry.meta.Ref)
		}

		return 1
	}

	lowerPrefix := strings.ToLower(strings.TrimSuffix(resolved.Table, "*"))
	evicted := 0
	for k, e := range s.mem {
		if e.static || !s.matchesWildcardDatasetLocked(e, resolved, now) {
			continue
		}

		if !strings.HasPrefix(strings.ToLower(e.meta.Ref.Table), lowerPrefix) {
			continue
		}

		s.deleteMemEntryLocked(k)
		delete(s.latestParts, e.meta.Ref.NormalizedKey())
		s.invalidateDiskMissForLocked(e.meta.Ref)
		evicted++
	}

	delete(s.latestParts, lowerKey)
	s.invalidateDiskMissForLocked(resolved)

	return evicted
}

func (s *Store) recordSemanticRecheckLocked(key string, now time.Time, minAge time.Duration) {
	if minAge > s.maxSemanticRecheckWindow {
		s.maxSemanticRecheckWindow = minAge
	}

	if _, exists := s.semanticRecheckAt[key]; !exists && len(s.semanticRecheckAt) >= maxNegCacheEntries {
		pruneWindow := s.maxSemanticRecheckWindow
		if pruneWindow <= 0 {
			pruneWindow = minAge
		}

		for k, checkedAt := range s.semanticRecheckAt {
			if now.Sub(checkedAt) >= pruneWindow {
				delete(s.semanticRecheckAt, k)
			}
		}

		if len(s.semanticRecheckAt) >= maxNegCacheEntries {
			evictOldestTimestamp(s.semanticRecheckAt)
		}
	}

	s.semanticRecheckAt[key] = now
}

func (s *Store) lookupRecheckEntryLocked(resolved TableRef, now time.Time) (cacheEntry, string, bool) {
	if !strings.HasSuffix(resolved.Table, "*") {
		return s.getEntryFromMemoryLocked(resolved, now)
	}

	return s.lookupWildcardRecheckEntryLocked(resolved, now)
}

func (s *Store) lookupWildcardRecheckEntryLocked(resolved TableRef, now time.Time) (cacheEntry, string, bool) {
	prefix := strings.TrimSuffix(resolved.Table, "*")
	lowerPrefix := strings.ToLower(prefix)

	var (
		exactEntry cacheEntry
		exactKey   string
		exactFound bool
		foldEntry  cacheEntry
		foldKey    string
		foldFound  bool
	)

	for key, entry := range s.mem {
		if !s.matchesWildcardDatasetLocked(entry, resolved, now) {
			continue
		}

		table := entry.meta.Ref.Table
		if strings.HasPrefix(table, prefix) {
			exactEntry, exactKey, exactFound = pickSmallerEntry(exactEntry, exactKey, exactFound, entry, key)

			continue
		}

		if !exactFound && strings.HasPrefix(strings.ToLower(table), lowerPrefix) {
			foldEntry, foldKey, foldFound = pickSmallerEntry(foldEntry, foldKey, foldFound, entry, key)
		}
	}

	if exactFound {
		return exactEntry, exactKey, true
	}

	return foldEntry, foldKey, foldFound
}

func (s *Store) matchesWildcardDatasetLocked(entry cacheEntry, resolved TableRef, now time.Time) bool {
	if entry.meta == nil || s.isMemEntryExpiredLocked(entry, now) {
		return false
	}

	ref := entry.meta.Ref

	return strings.EqualFold(ref.Project, resolved.Project) && strings.EqualFold(ref.Dataset, resolved.Dataset)
}

func pickSmallerEntry(
	best cacheEntry,
	bestKey string,
	hasBest bool,
	cand cacheEntry,
	candKey string,
) (cacheEntry, string, bool) {
	if !hasBest || cand.meta.Ref.FullName() < best.meta.Ref.FullName() {
		return cand, candKey, true
	}

	return best, bestKey, hasBest
}
