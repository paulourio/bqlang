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
type ObjectSummary struct {
	Name string `json:"name"`
	Type string `json:"type,omitempty"`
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

func (policy cacheTTLPolicy) objectExpired(project string, fetchedAt, now time.Time, retention time.Duration) bool {
	ttl := policy.ttlForProject(project)
	return ttl > 0 && now.Sub(fetchedAt) > max(ttl, retention)
}

func (s *Store) objectListExpiredLocked(list *objectList, now time.Time) bool {
	return s.policy.objectExpired(list.project, list.fetchedAt, now, s.indexCfg.RetentionTTL)
}

func buildObjectListHit(kind SearchObjectKind, project, dataset string, entry ObjectSummary, source SearchSource) SearchHit {
	hit := SearchHit{Kind: kind, Project: project, Dataset: dataset, Name: entry.Name, Source: source}
	if kind == SearchKindRoutine {
		hit.RoutineType = entry.Type
	} else {
		hit.ModelType = entry.Type
	}

	return hit
}

// A memory search uses the same scope and expiry policy for listed and individually cached routines and models.
type memoryObjectSearch struct {
	acc                    *searchAccumulator
	project, dataset, term string
	allowSub               bool
	now                    time.Time
	retention              time.Duration
	policy                 cacheTTLPolicy
}

func (s *Store) memoryObjectSearchLocked(acc *searchAccumulator, parsed parsedSearchQuery, now time.Time) memoryObjectSearch {
	project, dataset, term := qualifiedFilters(parsed)
	return memoryObjectSearch{
		acc: acc, project: project, dataset: dataset, term: term,
		allowSub: len(term) >= minSubstringSearchLen,
		now:      now, retention: s.indexCfg.RetentionTTL, policy: s.policy,
	}
}

func (m *memoryObjectSearch) collectRoutine(e entityCacheEntry[*RoutineMeta]) {
	if e.meta != nil {
		m.collectEntity(SearchKindRoutine, e.meta.Ref, e.meta.RoutineType, e.fetchedAt, e.static)
	}
}

func (m *memoryObjectSearch) collectModel(e entityCacheEntry[*ModelMeta]) {
	if e.meta != nil {
		m.collectEntity(SearchKindModel, e.meta.Ref, e.meta.ModelType, e.fetchedAt, e.static)
	}
}

func (m *memoryObjectSearch) collectEntity(kind SearchObjectKind, ref TableRef, subtype string, fetchedAt time.Time, static bool) {
	if ref.Table == "" || isTempDataset(ref.Dataset) || (!static && m.policy.objectExpired(ref.Project, fetchedAt, m.now, m.retention)) {
		return
	}
	if (m.project != "" && !strings.EqualFold(ref.Project, m.project)) || (m.dataset != "" && !strings.EqualFold(ref.Dataset, m.dataset)) {
		return
	}
	if !m.acc.matches(ref.Table, "", m.term, m.allowSub) {
		return
	}
	hit := buildObjectListHit(kind, ref.Project, ref.Dataset, ObjectSummary{Name: ref.Table, Type: subtype}, SearchSourceMemory)
	m.acc.add(hit, searchHitMeta{fetchedAt: fetchedAt, isStatic: static})
}

func (m *memoryObjectSearch) allowsList(k objectListKey, list *objectList) bool {
	return m.acc.filter.allowsKind(k.kind) && m.acc.filter.allowsProjectLower(k.project) &&
		(m.project == "" || k.project == m.project) && (m.dataset == "" || k.dataset == m.dataset) &&
		!m.policy.objectExpired(list.project, list.fetchedAt, m.now, m.retention)
}

func (m *memoryObjectSearch) collectList(key objectListKey, list *objectList, rows []ObjectSummary) {
	meta := searchHitMeta{fetchedAt: list.fetchedAt}
	if f := m.acc.fuzzy; f != nil {
		prio := f.filter.priorityOf(key.project, key.dataset)
		for _, entry := range rows {
			tier, ok := f.matcher.tier(entry.Name)
			if !ok {
				continue
			}
			f.offerScored(tier, prio, key.project, key.dataset, buildObjectListHit(list.kind, list.project, list.dataset, entry, SearchSourceMemory), meta)
		}

		return
	}

	for _, entry := range rows {
		if matchesSearchTerm(entry.Name, "", m.term, m.allowSub) {
			hitKey := searchHitKey{
				kind:    list.kind,
				project: key.project,
				dataset: key.dataset,
				name:    strings.ToLower(entry.Name),
			}
			m.acc.addWithKey(hitKey, buildObjectListHit(list.kind, list.project, list.dataset, entry, SearchSourceMemory), meta)
		}
	}
}

func addObjectListHit(acc *searchAccumulator, kind SearchObjectKind, project, dataset string, entry ObjectSummary, source SearchSource, fetchedAt time.Time) {
	acc.add(buildObjectListHit(kind, project, dataset, entry, source), searchHitMeta{fetchedAt: fetchedAt})
}
