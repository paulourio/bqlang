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

// ParseTableRef parses a table reference as written in SQL: "table",
// "dataset.table", or "project.dataset.table", with or without backticks
// around the whole path or each segment. A domain-scoped project such as
// "example.com:proj" keeps its dot.
func ParseTableRef(s string) (TableRef, error) {
	var parts []string
	for seg := range strings.SplitSeq(strings.TrimSpace(s), ".") {
		parts = append(parts, strings.Trim(strings.TrimSpace(seg), "`"))
	}

	if len(parts) > 3 {
		parts = []string{
			strings.Join(parts[:len(parts)-2], "."),
			parts[len(parts)-2],
			parts[len(parts)-1],
		}
	}

	if slices.Contains(parts, "") {
		return TableRef{}, fmt.Errorf("%w: %q", ErrInvalidTableRef, s)
	}

	switch len(parts) {
	case 1:
		return TableRef{Table: parts[0]}, nil
	case 2:
		return TableRef{Dataset: parts[0], Table: parts[1]}, nil
	default:
		return TableRef{Project: parts[0], Dataset: parts[1], Table: parts[2]}, nil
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

	delete(s.negCache, strings.ToLower(resolved.FullName()))
	delete(s.viewProbeNeg, resolved.NormalizedKey())
	delete(s.latestParts, resolved.NormalizedKey())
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

	for key, entry := range s.mem {
		switch {
		case entry.static:
			stats.Static++
		case s.opts.BigQueryAPIEnabled:
			stats.Stale++
		default:
			s.deleteMemEntryLocked(key)
			stats.Evicted++
		}
	}

	if s.opts.BigQueryAPIEnabled {
		s.refreshAt.Store(now.UnixNano())
	}

	clear(s.datasetLists)
	clear(s.tableLists)
	clear(s.negCache)
	clear(s.liveRecheckAt)
	clear(s.viewProbeNeg)
	clear(s.latestParts)
	for k, e := range s.models {
		if !e.static {
			delete(s.models, k)
		}
	}
	s.modelCacheFullWarned = false
	clear(s.modelNeg)
	for k, e := range s.routines {
		if !e.static {
			delete(s.routines, k)
		}
	}
	s.routineCacheFullWarned = false
	clear(s.routineNeg)
	clear(s.routineNotFound)
	clear(s.dryRunNeg)
	s.bumpDryRunGenLocked()
	s.invalidateDiskMissesLocked()

	return stats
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
		delete(s.mem, key)
		s.costGen.Add(1)
	}

	lower := strings.ToLower(key)
	if s.memLower[lower] == key {
		delete(s.memLower, lower)
	}
}

// forgetMissingTable drops the cached metadata of a table BigQuery reports
// as missing, from the disk cache and memory. Static entries stay. The disk
// row goes first, so a concurrent lookup cannot reload it into memory.
func (s *Store) forgetMissingTable(ref TableRef) {
	if s.disk != nil && ref.IsComplete() {
		s.disk.deleteTable(ref)
	}

	s.mu.Lock()
	if entry, key, ok := s.getEntryFromMemoryLocked(ref, s.now()); ok && !entry.static {
		s.deleteMemEntryLocked(key)
	}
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
