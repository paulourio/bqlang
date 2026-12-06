package catalog

import (
	"context"
	"iter"
	"slices"
	"sync"
	"time"
)

const pickerMemoryPageSize = 64

// pickerMap advances the Go map iterator under the store lock, copying a page
// of entries at a time. Writers replace cached records and listing slices.
// Scoring and caller callbacks can therefore read each page after unlocking.
func pickerMap[K comparable, V any](ctx context.Context, mu *sync.RWMutex, entries *map[K]V) iter.Seq2[K, V] {
	type row struct {
		key   K
		value V
	}
	return func(yield func(K, V) bool) {
		if ctx.Err() != nil {
			return
		}
		var buf [pickerMemoryPageSize]row
		page := buf[:0]
		emit := func() bool {
			for _, r := range page {
				if ctx.Err() != nil || !yield(r.key, r.value) {
					return false
				}
			}
			return true
		}
		mu.RLock()
		for k, v := range *entries {
			page = append(page, row{k, v})
			if len(page) == len(buf) {
				mu.RUnlock()
				if !emit() {
					return
				}
				page = page[:0]
				mu.RLock()
			}
		}
		mu.RUnlock()
		emit()
	}
}

func (s *Store) collectPickerMemory(ctx context.Context, acc *searchAccumulator, parsed parsedSearchQuery, limit int, now time.Time) {
	filter := acc.filter
	if len(parsed.segments) == 1 && filter.allowsKind(SearchKindProject) {
		term := parsed.segments[0]
		for _, entry := range pickerMap(ctx, &s.mu, &s.projects) {
			acc.collectProject(entry.summary, searchHitMeta{fetchedAt: entry.loadedAt}, term)
		}
		acc.collectDefaultProject(s.opts.DefaultProject, term)
	}
	if len(parsed.segments) <= 2 && filter.allowsKind(SearchKindDataset) {
		for project, entry := range pickerMap(ctx, &s.mu, &s.datasetLists) {
			for page := range datasetPages(entry) {
				if ctx.Err() != nil {
					return
				}
				acc.collectDatasetEntry(project, page, parsed)
			}
		}
	}
	if filter.wantsTablesOrShards() {
		s.collectPickerTables(ctx, acc, parsed, limit)
	}
	if ctx.Err() != nil || (!filter.allowsKind(SearchKindRoutine) && !filter.allowsKind(SearchKindModel)) {
		return
	}
	s.collectPickerObjects(ctx, acc, parsed, now)
}

func (s *Store) collectPickerObjects(ctx context.Context, acc *searchAccumulator, parsed parsedSearchQuery, now time.Time) {
	s.mu.RLock()
	objects := s.memoryObjectSearchLocked(acc, parsed, now)
	s.mu.RUnlock()
	if acc.filter.allowsKind(SearchKindRoutine) {
		for _, entry := range pickerMap(ctx, &s.mu, &s.routines.entries) {
			objects.collectRoutine(entry)
		}
	}
	if acc.filter.allowsKind(SearchKindModel) {
		for _, entry := range pickerMap(ctx, &s.mu, &s.models.entries) {
			objects.collectModel(entry)
		}
	}
	for key, list := range pickerMap(ctx, &s.mu, &s.objectLists) {
		if !objects.allowsList(key, list) {
			continue
		}
		for rows := range slices.Chunk(list.entries, pickerMemoryPageSize) {
			if ctx.Err() != nil {
				return
			}
			objects.collectList(key, list, rows)
		}
	}
}

func (s *Store) collectPickerTables(ctx context.Context, acc *searchAccumulator, parsed parsedSearchQuery, limit int) {
	c := newMemTableCollector(acc, parsed, acc.filter, limit)
	for _, entry := range pickerMap(ctx, &s.mu, &s.mem) {
		c.visitCacheEntry(entry)
	}
	for _, entry := range pickerMap(ctx, &s.mu, &s.tableLists) {
		for rows := range slices.Chunk(entry.tables, pickerMemoryPageSize) {
			if ctx.Err() != nil {
				return
			}
			c.visitTableList(rows, entry.loadedAt)
		}
	}
	if ctx.Err() == nil {
		c.finish(ctx)
	}
}

// Some cached listings have only dataset names. Others have full summaries.
func datasetPages(entry datasetListCacheEntry) iter.Seq[datasetListCacheEntry] {
	return func(yield func(datasetListCacheEntry) bool) {
		if len(entry.summaries) > 0 {
			for rows := range slices.Chunk(entry.summaries, pickerMemoryPageSize) {
				if !yield(datasetListCacheEntry{summaries: rows, loadedAt: entry.loadedAt}) {
					return
				}
			}
			return
		}
		for rows := range slices.Chunk(entry.datasets, pickerMemoryPageSize) {
			if !yield(datasetListCacheEntry{datasets: rows, loadedAt: entry.loadedAt}) {
				return
			}
		}
	}
}
