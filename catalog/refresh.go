package catalog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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

// ParseTableRef parses a table reference as written in SQL or BigQuery error
// messages: "table", "dataset.table", "project.dataset.table",
// "project:dataset.table", "example.com:proj.dataset.table", or
// "example.com:proj:dataset.table", with or without backticks around the whole
// path or each segment. Empty segments and malformed paths return
// ErrInvalidTableRef.
func ParseTableRef(s string) (TableRef, error) {
	parts, ok := splitTableRefParts(s)
	if !ok || len(parts) == 0 || len(parts) > 3 {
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

// splitTableRefParts parses a raw SQL/error table reference string into 1-3
// validated non-empty segments ([table], [dataset, table], or
// [project, dataset, table]).
func splitTableRefParts(raw string) ([]string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, false
	}

	if !strings.ContainsRune(trimmed, '`') {
		return splitSingleRefSegment(trimmed)
	}

	segs, ok := splitBacktickDotted(trimmed)
	if !ok || len(segs) == 0 {
		return nil, false
	}

	switch len(segs) {
	case 1:
		return splitSingleRefSegment(segs[0])
	case 2:
		if proj, ds, splitOK := splitLeadingProjectDataset(segs[0]); splitOK {
			return []string{proj, ds, segs[1]}, true
		}

		if strings.ContainsAny(segs[0], ".:") || strings.ContainsAny(segs[1], ".:") {
			return nil, false
		}

		return segs, true
	case 3:
		return segs, true
	default:
		// Rejoin domain-scoped project prefixes split on unquoted dots before
		// backticked dataset/table segments, e.g. example.com:proj.`ds`.`tbl`.
		prefix := strings.Join(segs[:len(segs)-2], ".")
		if isValidDomainProject(prefix) {
			return []string{prefix, segs[len(segs)-2], segs[len(segs)-1]}, true
		}

		return nil, false
	}
}

// splitBacktickDotted splits s on dots outside backtick-quoted segments,
// unwraps matching outer backticks on each segment, and rejects empty segments
// or unbalanced backticks.
func splitBacktickDotted(s string) ([]string, bool) {
	var (
		parts      []string
		inBacktick bool
		start      int
	)

	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if inBacktick && i+1 < len(s) {
				i++
			}
		case '`':
			inBacktick = !inBacktick
		case '.':
			if !inBacktick {
				seg, ok := unwrapTableSegment(s[start:i])
				if !ok {
					return nil, false
				}

				parts = append(parts, seg)
				start = i + 1
			}
		}
	}

	if inBacktick {
		return nil, false
	}

	seg, ok := unwrapTableSegment(s[start:])
	if !ok {
		return nil, false
	}

	parts = append(parts, seg)

	return parts, true
}

func unwrapTableSegment(raw string) (string, bool) {
	seg := strings.TrimSpace(raw)
	if seg == "" {
		return "", false
	}

	if strings.HasPrefix(seg, "`") || strings.HasSuffix(seg, "`") {
		if len(seg) < 2 || seg[0] != '`' || seg[len(seg)-1] != '`' {
			return "", false
		}

		seg = seg[1 : len(seg)-1]
	}

	if strings.TrimSpace(seg) == "" {
		return "", false
	}

	return seg, true
}

// splitSingleRefSegment splits a single unquoted table reference string into
// 1-3 validated segments, handling standard dot syntax, legacy colon syntax
// (project:dataset.table), and domain-scoped projects
// (example.com:proj.dataset.table and example.com:proj:dataset.table).
func splitSingleRefSegment(seg string) ([]string, bool) {
	seg = strings.TrimSpace(seg)
	if seg == "" {
		return nil, false
	}

	switch strings.Count(seg, ":") {
	case 0:
		parts, ok := splitStrictDotSegments(seg)
		if !ok || len(parts) == 0 || len(parts) > 3 {
			return nil, false
		}

		return parts, true
	case 1:
		return splitSingleColonRef(seg)
	case 2:
		return splitDoubleColonRef(seg)
	default:
		return nil, false
	}
}

func splitSingleColonRef(seg string) ([]string, bool) {
	before, after, _ := strings.Cut(seg, ":")
	before = strings.TrimSpace(before)
	after = strings.TrimSpace(after)
	afterParts, ok := splitStrictDotSegments(after)
	if !ok {
		return nil, false
	}

	switch len(afterParts) {
	case 3:
		// Domain-scoped project with dot separator: example.com:proj.ds.tbl
		proj := before + ":" + afterParts[0]
		if !isValidDomainProject(proj) {
			return nil, false
		}

		return []string{proj, afterParts[1], afterParts[2]}, true
	case 2:
		// Legacy project:dataset.table separator (non-domain project).
		if before == "" || strings.ContainsAny(before, ".:") {
			return nil, false
		}

		return []string{before, afterParts[0], afterParts[1]}, true
	default:
		return nil, false
	}
}

func splitDoubleColonRef(seg string) ([]string, bool) {
	// Domain-scoped project with legacy colon separator: example.com:proj:ds.tbl
	lastColon := strings.LastIndexByte(seg, ':')
	proj := strings.TrimSpace(seg[:lastColon])
	rest := strings.TrimSpace(seg[lastColon+1:])
	if !isValidDomainProject(proj) {
		return nil, false
	}

	restParts, ok := splitStrictDotSegments(rest)
	if !ok || len(restParts) != 2 {
		return nil, false
	}

	return []string{proj, restParts[0], restParts[1]}, true
}

func splitStrictDotSegments(s string) ([]string, bool) {
	if s == "" {
		return nil, false
	}

	raw := strings.Split(s, ".")
	parts := make([]string, 0, len(raw))
	for _, seg := range raw {
		trimmed := strings.TrimSpace(seg)
		if trimmed == "" {
			return nil, false
		}

		parts = append(parts, trimmed)
	}

	return parts, true
}

func isValidDomainProject(proj string) bool {
	domain, id, ok := strings.Cut(proj, ":")
	if !ok || strings.ContainsAny(id, ".:") || strings.TrimSpace(id) == "" {
		return false
	}

	parts, valid := splitStrictDotSegments(domain)

	return valid && len(parts) > 0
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
	delete(s.negCache, lowerKey)
	delete(s.viewProbeNeg, lowerKey)
	delete(s.latestParts, lowerKey)
	if m, ok := s.models[lowerKey]; ok && !m.static {
		delete(s.models, lowerKey)
		s.modelCacheFullWarned = false
	}
	delete(s.modelNeg, lowerKey)
	if r, ok := s.routines[lowerKey]; ok && !r.static {
		delete(s.routines, lowerKey)
		s.routineCacheFullWarned = false
	}
	delete(s.routineNeg, lowerKey)
	delete(s.routineNotFound, lowerKey)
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
