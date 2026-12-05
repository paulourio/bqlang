package catalog

import (
	"log/slog"
	"slices"
	"strings"
	"time"
)

// ObjectSummary holds a routine or model name within its dataset. Type is the
// optional BigQuery routineType (e.g. PROCEDURE) or modelType (e.g. PCA).
type ObjectSummary struct {
	Name string
	Type string
}

// PutRoutineList replaces the dataset's routine listing for catalog search.
// An empty list clears the listing. With disk caching enabled for the project,
// the listing is available to other stores sharing cache.db.
func (s *Store) PutRoutineList(project, dataset string, routines []ObjectSummary) {
	s.putObjectList(SearchKindRoutine, project, dataset, routines)
}

// PutModelList replaces the dataset's model listing for catalog search.
// It has the same replacement and persistence semantics as PutRoutineList.
func (s *Store) PutModelList(project, dataset string, models []ObjectSummary) {
	s.putObjectList(SearchKindModel, project, dataset, models)
}

type objectList struct {
	project, dataset string
	kind             SearchObjectKind
	entries          []ObjectSummary
	fetchedAt        time.Time
}

func (s *Store) putObjectList(kind SearchObjectKind, project, dataset string, entries []ObjectSummary) {
	project, dataset = strings.TrimSpace(project), strings.TrimSpace(dataset)
	if s == nil || project == "" || dataset == "" || isTempDataset(dataset) {
		return
	}

	limit := s.disk.listEntryLimit()
	clean, truncated := normalizeObjectList(entries, limit)
	if truncated {
		s.logger.Warn("catalog listing exceeds search index cap; extra entries omitted",
			slog.String("kind", string(kind)), slog.String("project", project),
			slog.String("dataset", dataset), slog.Int("max_indexed", limit))
	}

	list := objectList{project: project, dataset: dataset, kind: kind, entries: clean, fetchedAt: s.fetchStartTime()}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return
	}

	if s.disk == nil || s.policy.ttlForProject(project) <= 0 {
		s.putMemoryObjectListLocked(list)
		s.mu.Unlock()

		return
	}
	s.mu.Unlock()

	s.disk.putObjectList(list)
}

func normalizeObjectList(entries []ObjectSummary, limit int) ([]ObjectSummary, bool) {
	size := min(len(entries), limit)
	var out []ObjectSummary
	seen := make(map[string]struct{}, size)
	for _, entry := range entries {
		entry.Name = strings.TrimSpace(entry.Name)
		key := strings.ToLower(entry.Name)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		if len(out) == limit {
			return out, true
		}

		seen[key] = struct{}{}
		entry.Type = strings.TrimSpace(entry.Type)
		out = append(out, entry)
	}

	return out, false
}

func (s *Store) putMemoryObjectListLocked(list objectList) {
	s.objectLists = slices.DeleteFunc(s.objectLists, func(old objectList) bool {
		return old.kind == list.kind && strings.EqualFold(old.project, list.project) && strings.EqualFold(old.dataset, list.dataset)
	})
	if len(list.entries) == 0 {
		return
	}

	// Preserve the newest complete lists up to the in-memory catalog budget.
	first, count := len(s.objectLists), len(list.entries)
	for first > 0 && len(s.objectLists)-first+1 < maxListCacheEntries {
		count += len(s.objectLists[first-1].entries)
		if count > maxMemTables {
			break
		}
		first--
	}
	s.objectLists = append(slices.Delete(s.objectLists, 0, first), list)
}

func (s *Store) objectListExpiredLocked(list objectList, now time.Time) bool {
	ttl := s.policy.ttlForProject(list.project)
	return ttl > 0 && now.Sub(list.fetchedAt) > max(ttl, s.indexCfg.RetentionTTL)
}

func (s *Store) collectMemoryObjectListsLocked(acc *searchAccumulator, parsed parsedSearchQuery, now time.Time) {
	project, dataset, term := qualifiedFilters(parsed)
	for _, list := range s.objectLists {
		if s.objectListExpiredLocked(list, now) || !acc.filter.allowsKind(list.kind) || !acc.filter.allowsProject(list.project) ||
			(project != "" && !strings.EqualFold(project, list.project)) ||
			(dataset != "" && !strings.EqualFold(dataset, list.dataset)) {
			continue
		}

		for _, entry := range list.entries {
			if matchesSearchTerm(entry.Name, "", term, len(term) >= minSubstringSearchLen) {
				addObjectListHit(acc, list.kind, list.project, list.dataset, entry, SearchSourceMemory, list.fetchedAt)
			}
		}
	}
}

func addObjectListHit(acc *searchAccumulator, kind SearchObjectKind, project, dataset string, entry ObjectSummary, source SearchSource, fetchedAt time.Time) {
	hit := SearchHit{Kind: kind, Project: project, Dataset: dataset, Name: entry.Name, Source: source}
	if kind == SearchKindRoutine {
		hit.RoutineType = entry.Type
	} else {
		hit.ModelType = entry.Type
	}
	acc.add(hit, searchHitMeta{fetchedAt: fetchedAt})
}
