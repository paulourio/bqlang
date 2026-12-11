package catalog

import (
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxObjectSummaryNameBytes = 1024
	maxObjectSummaryTypeBytes = 128
)

// ObjectSummary holds a routine or model name within its dataset. Type is the
// optional BigQuery routineType (e.g. PROCEDURE) or modelType (e.g. PCA).
// CreationTime and ModifiedTime are the routines.list or models.list
// creationTime and lastModifiedTime; zero means unknown.
type ObjectSummary struct {
	Name         string    `json:"name"`
	Type         string    `json:"type,omitempty"`
	CreationTime time.Time `json:"creationTime,omitzero"`
	ModifiedTime time.Time `json:"modifiedTime,omitzero"`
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

type objectListKey struct {
	kind    SearchObjectKind
	project string
	dataset string
}

type objectList struct {
	project, dataset string
	kind             SearchObjectKind
	entries          []ObjectSummary
	fetchedAt        time.Time
	seq              uint64
}

func (s *Store) putObjectList(kind SearchObjectKind, project, dataset string, entries []ObjectSummary) {
	project, dataset = strings.TrimSpace(project), strings.TrimSpace(dataset)
	if s == nil || project == "" || dataset == "" || isTempDataset(dataset) {
		return
	}

	limit := s.disk.objectListEntryLimit()
	clean, truncated := normalizeObjectList(entries, limit)
	if truncated {
		s.logger.Warn("catalog listing exceeds search index cap; extra entries omitted",
			slog.String("kind", string(kind)), slog.String("project", project),
			slog.String("dataset", dataset), slog.Int("entries", len(entries)),
			slog.Int("max_indexed", limit))
	}

	list := objectList{project: project, dataset: dataset, kind: kind, entries: clean, fetchedAt: s.fetchStartTime()}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return
	}

	s.putMemoryObjectListLocked(list)
	s.mu.Unlock()

	if s.disk == nil || s.policy.ttlForProject(project) <= 0 {
		return
	}

	s.disk.putObjectList(list)
	s.healVPCBlockedIfNeeded(project, list.fetchedAt)
}

func clampUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}

	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}

	return s[:end]
}

func normalizeObjectList(entries []ObjectSummary, limit int) ([]ObjectSummary, bool) {
	size := min(len(entries), limit)
	var out []ObjectSummary
	seen := make(map[string]struct{}, size)
	truncated := false
	for _, entry := range entries {
		entry.Name = strings.TrimSpace(entry.Name)
		if entry.Name == "" {
			continue
		}
		if len(entry.Name) > maxObjectSummaryNameBytes {
			truncated = true
			continue
		}
		key := strings.ToLower(entry.Name)
		if _, ok := seen[key]; ok {
			continue
		}
		if len(out) == limit {
			return out, true
		}

		seen[key] = struct{}{}
		entry.Type = clampUTF8Bytes(strings.ToUpper(strings.TrimSpace(entry.Type)), maxObjectSummaryTypeBytes)
		entry.CreationTime = truncTime(entry.CreationTime)
		entry.ModifiedTime = truncTime(entry.ModifiedTime)
		out = append(out, entry)
	}

	return out, truncated
}

func (s *Store) deleteMemoryObjectListLocked(key objectListKey, list *objectList) {
	delete(s.objectLists, key)
	if list != nil {
		s.objectListEntries = max(0, s.objectListEntries-len(list.entries))
	}
}

func (s *Store) evictMemoryObjectListsLocked(needEntries int, now time.Time) {
	for k, list := range s.objectLists {
		if s.objectListExpiredLocked(list, now) {
			s.deleteMemoryObjectListLocked(k, list)
		}
	}

	for len(s.objectLists) >= maxListCacheEntries || (len(s.objectLists) > 0 && s.objectListEntries+needEntries > maxMemTables) {
		var (
			victimKey objectListKey
			victim    *objectList
		)
		for k, l := range s.objectLists {
			if victim == nil || l.fetchedAt.Before(victim.fetchedAt) || (l.fetchedAt.Equal(victim.fetchedAt) && l.seq < victim.seq) {
				victimKey = k
				victim = l
			}
		}
		if victim == nil {
			break
		}
		s.deleteMemoryObjectListLocked(victimKey, victim)
	}
}

func (s *Store) putMemoryObjectListLocked(list objectList) {
	if s.objectLists == nil {
		s.objectLists = make(map[objectListKey]*objectList)
	}

	key := objectListKey{
		kind:    list.kind,
		project: strings.ToLower(list.project),
		dataset: strings.ToLower(list.dataset),
	}
	if old, exists := s.objectLists[key]; exists {
		s.deleteMemoryObjectListLocked(key, old)
	}
	if len(list.entries) == 0 {
		return
	}

	if len(s.objectLists) >= maxListCacheEntries || s.objectListEntries+len(list.entries) > maxMemTables {
		s.evictMemoryObjectListsLocked(len(list.entries), s.now())
	}

	s.objectListSeq++
	list.seq = s.objectListSeq
	stored := list
	s.objectLists[key] = &stored
	s.objectListEntries += len(stored.entries)
}

func (s *Store) objectListFieldsExpiredLocked(project string, fetchedAt, now time.Time) bool {
	ttl := s.policy.ttlForProject(project)
	return ttl > 0 && now.Sub(fetchedAt) > max(ttl, s.indexCfg.RetentionTTL)
}

func (s *Store) objectListExpiredLocked(list *objectList, now time.Time) bool {
	return s.objectListFieldsExpiredLocked(list.project, list.fetchedAt, now)
}

func buildObjectListHit(kind SearchObjectKind, project, dataset string, entry ObjectSummary, source SearchSource) SearchHit {
	hit := SearchHit{
		Kind: kind, Project: project, Dataset: dataset, Name: entry.Name, Source: source,
		CreationTime: entry.CreationTime, ModifiedTime: entry.ModifiedTime,
	}
	if kind == SearchKindRoutine {
		hit.RoutineType = entry.Type
	} else {
		hit.ModelType = entry.Type
	}

	return hit
}

func (s *Store) collectMemoryObjectListsLocked(acc *searchAccumulator, parsed parsedSearchQuery, now time.Time) {
	project, dataset, term := qualifiedFilters(parsed)
	allowSub := len(term) >= minSubstringSearchLen
	pred := acc.filter.pred
	hasPred := !pred.empty()
	if hasPred && pred.hasPosLabel {
		return
	}
	for k, list := range s.objectLists {
		if !acc.filter.allowsKind(k.kind) || !acc.filter.allowsProjectLower(k.project) ||
			(project != "" && k.project != project) ||
			(dataset != "" && k.dataset != dataset) ||
			s.objectListExpiredLocked(list, now) {
			continue
		}
		if hasPred && (!pred.project.matchesSingle(list.project) || !pred.dataset.matchesSingle(list.dataset) ||
			!pred.any.matchesSingleMustNotOnly(list.project) || !pred.any.matchesSingleMustNotOnly(list.dataset)) {
			continue
		}

		collectMemoryObjectListEntries(acc, list, k.project, k.dataset, term, allowSub)
	}
}

func collectMemoryObjectListEntries(acc *searchAccumulator, list *objectList, projLow, dsLow, term string, allowSub bool) {
	meta := searchHitMeta{fetchedAt: list.fetchedAt}
	pred := acc.filter.pred
	hasPred := !pred.empty()
	if f := acc.fuzzy; f != nil {
		prio := f.filter.priorityOf(projLow, dsLow)
		for _, entry := range list.entries {
			if hasPred && !pred.matchesLeaf(list.project, list.dataset, entry.Name, "", nil, entryTimes(entry), true) {
				continue
			}
			tier, ok := f.matcher.tier(entry.Name)
			if !ok {
				continue
			}
			f.offerScored(tier, prio, projLow, dsLow, buildObjectListHit(list.kind, list.project, list.dataset, entry, SearchSourceMemory), meta)
		}

		return
	}

	for _, entry := range list.entries {
		if term != "" && !matchesSearchTerm(entry.Name, "", term, allowSub) {
			continue
		}
		if hasPred && !pred.matchesLeaf(list.project, list.dataset, entry.Name, "", nil, entryTimes(entry), false) {
			continue
		}
		key := searchHitKey{
			kind:    list.kind,
			project: projLow,
			dataset: dsLow,
			name:    strings.ToLower(entry.Name),
		}
		acc.addWithKey(key, buildObjectListHit(list.kind, list.project, list.dataset, entry, SearchSourceMemory), meta)
	}
}

func entryTimes(entry ObjectSummary) objectTimes {
	return timesOf(entry.CreationTime, entry.ModifiedTime)
}

func addObjectListHit(acc *searchAccumulator, kind SearchObjectKind, project, dataset string, entry ObjectSummary, source SearchSource, fetchedAt time.Time) {
	acc.add(buildObjectListHit(kind, project, dataset, entry, source), searchHitMeta{fetchedAt: fetchedAt})
}
