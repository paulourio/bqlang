package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

const (
	defaultSearchCachedLimit = 50
	maxSQLProjectInFilter    = 64
)

// PutProjects stores a list of accessible GCP projects directly into the
// in-memory project cache and, when disk caching is enabled, project_cache in
// cache.db.
func (s *Store) PutProjects(projects []ProjectSummary) {
	if s == nil || len(projects) == 0 {
		return
	}

	clean := normalizeProjectSummaries(projects)
	if len(clean) == 0 {
		return
	}

	now := s.fetchStartTime()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return
	}

	for _, p := range clean {
		key := strings.ToLower(p.ID)
		if _, exists := s.projects[key]; !exists && len(s.projects) >= maxDiskCacheProjects {
			s.evictProjectCacheLocked()
		}

		s.projects[key] = projectCacheEntry{summary: p, loadedAt: now}
	}
	s.mu.Unlock()

	if s.disk != nil {
		s.disk.putProjects(clean, now)
	}
}

func (s *Store) evictProjectCacheLocked() {
	var (
		victimKey string
		victimAt  time.Time
		hasVictim bool
	)

	for k, e := range s.projects {
		if !hasVictim || e.loadedAt.Before(victimAt) || (e.loadedAt.Equal(victimAt) && k < victimKey) {
			victimKey = k
			victimAt = e.loadedAt
			hasVictim = true
		}
	}

	if hasVictim {
		delete(s.projects, victimKey)
	}
}

func normalizeProjectSummaries(projects []ProjectSummary) []ProjectSummary {
	out := make([]ProjectSummary, 0, len(projects))
	seen := make(map[string]struct{}, len(projects))
	for _, p := range projects {
		id := strings.TrimSpace(p.ID)
		if id == "" {
			continue
		}

		lower := strings.ToLower(id)
		if _, dup := seen[lower]; dup {
			continue
		}

		seen[lower] = struct{}{}
		out = append(out, ProjectSummary{
			ID:           id,
			FriendlyName: strings.TrimSpace(p.FriendlyName),
		})
	}

	return out
}

// PutDatasetList stores a project's dataset summaries directly into the
// in-memory dataset-list cache and, when configured, the persistent disk cache.
func (s *Store) PutDatasetList(project string, datasets []DatasetSummary) {
	if s == nil {
		return
	}

	proj := strings.TrimSpace(project)
	if proj == "" {
		return
	}

	clean := normalizeDatasetSummaries(proj, datasets)
	names := make([]string, 0, len(clean))
	for _, ds := range clean {
		names = append(names, ds.Ref.Dataset)
	}
	slices.Sort(names)

	key := strings.ToLower(proj)
	negKey := "list:datasets:" + key
	now := s.fetchStartTime()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()

		return
	}

	delete(s.negCache, negKey)
	s.putDatasetListLocked(key, names, clean, now, false)
	s.mu.Unlock()

	if s.disk != nil {
		s.disk.putDatasetListSummaries(proj, clean, false, now)
		s.healVPCBlockedIfNeeded(proj, now)
	}
}

func normalizeDatasetSummaries(project string, datasets []DatasetSummary) []DatasetSummary {
	if len(datasets) == 0 {
		return nil
	}

	out := make([]DatasetSummary, 0, len(datasets))
	seen := make(map[string]struct{}, len(datasets))
	for _, ds := range datasets {
		name := strings.TrimSpace(ds.Ref.Dataset)
		if name == "" {
			continue
		}

		lower := strings.ToLower(name)
		if _, dup := seen[lower]; dup {
			continue
		}
		seen[lower] = struct{}{}

		proj := strings.TrimSpace(ds.Ref.Project)
		if proj == "" {
			proj = project
		}

		out = append(out, DatasetSummary{
			Ref:          DatasetRef{Project: proj, Dataset: name},
			FriendlyName: strings.TrimSpace(ds.FriendlyName),
			Location:     strings.TrimSpace(ds.Location),
			Type:         strings.ToUpper(strings.TrimSpace(ds.Type)),
		})
	}

	return out
}

// SearchCached searches cached projects, datasets, tables, shard groups, and
// opportunistic in-memory routines and models using stale-while-revalidate
// semantics within RetentionTTL. It never waits on the network and returns
// SearchPhaseLocal.
func (s *Store) SearchCached(req SearchRequest) SearchUpdate {
	if s == nil {
		return SearchUpdate{Phase: SearchPhaseLocal}
	}

	now := s.now()
	cov := s.coverageSnapshot(now)

	parsed := parseSearchQuery(req.Query)
	if parsed.empty() {
		return SearchUpdate{
			Phase:    SearchPhaseLocal,
			Coverage: cov,
		}
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultSearchCachedLimit
	}
	capLimit := min(limit, maxSearchCachedTablesLimit)

	filter := buildSearchFilter(req, parsed, s.opts.DefaultProject)
	acc := s.newSearchAccumulator(filter, now)

	s.collectMemorySWRHits(acc, parsed, filter, now)

	sources := []SearchSource{SearchSourceMemory}
	if s.disk != nil && s.disk.canUseSWRIndex() {
		if s.collectDiskSWRHits(acc, parsed, filter, capLimit, now) {
			sources = append(sources, SearchSourceDiskCache)
		}
	}

	hits, truncated := acc.finalize(parsed, filter, capLimit)

	return SearchUpdate{
		Phase:          SearchPhaseLocal,
		Hits:           hits,
		SourcesQueried: sources,
		Coverage:       cov,
		Truncated:      truncated,
	}
}

func (c *diskCache) canUseSWRIndex() bool {
	return c.policy.maxTTL() > 0 || c.effectiveRetentionTTL() > 0
}

func (a *searchAccumulator) isHitStale(project, dataset string, fetchedAt, now time.Time) bool {
	if fetchedAt.IsZero() {
		return false
	}

	if a.store.isStaleFetch(fetchedAt) {
		return true
	}

	policyTTL := a.store.policy.ttlForProject(project)
	if policyTTL <= 0 {
		return false
	}

	var ttl time.Duration
	switch {
	case project != "" && dataset != "":
		projLower := strings.ToLower(strings.TrimSpace(project))
		dsLower := strings.ToLower(strings.TrimSpace(dataset))
		mv := a.snap.datasetMeta[datasetUsageKey{projectLower: projLower, datasetLower: dsLower}]
		ttl = a.store.effectiveDatasetTTLWithSnapshot(a.cfg, project, dataset, a.snap, mv.newestTableNS, mv.unchangedStreak, now)
	case project != "":
		warmTTL := a.cfg.WarmRefreshTTL
		if warmTTL <= 0 {
			warmTTL = defaultWarmRefreshTTL
		}
		ttl = max(warmTTL, policyTTL)
	default:
		ttl = policyTTL
	}

	return ttl > 0 && now.Sub(fetchedAt) > ttl
}

func (s *Store) coverageSnapshot(now time.Time) IndexCoverage {
	var (
		cov     IndexCoverage
		blocked map[string]struct{}
	)
	if s.disk != nil {
		cov, blocked = s.disk.cachedCoverageWithBlocked(now)
	}

	if s.indexer != nil {
		cov.BlockedProjects += s.indexer.countExtraExcludedProjects(blocked)
	}

	s.mu.RLock()
	memProjects := len(s.projects)
	memDatasets := 0
	for _, dl := range s.datasetLists {
		memDatasets += len(dl.datasets)
	}
	memIndexedDatasets := len(s.tableLists)
	memTables := len(s.mem)
	for _, tl := range s.tableLists {
		memTables += len(tl.tables)
	}
	s.mu.RUnlock()

	cov.KnownProjects = max(cov.KnownProjects, memProjects)
	cov.KnownDatasets = max(cov.KnownDatasets, memDatasets)
	cov.IndexedDatasets = max(cov.IndexedDatasets, memIndexedDatasets)
	cov.IndexedTables = max(cov.IndexedTables, memTables)

	return cov
}

type parsedSearchQuery struct {
	raw            string
	segments       []string // 1, 2, or 3 lowercased segments; last segment may be "" on trailing dot
	collapseShards bool
}

func (q parsedSearchQuery) empty() bool {
	return len(q.segments) == 0 || (len(q.segments) == 1 && q.segments[0] == "")
}

func (q parsedSearchQuery) lastSegment() string {
	if len(q.segments) == 0 {
		return ""
	}

	return q.segments[len(q.segments)-1]
}

func parseSearchQuery(raw string) parsedSearchQuery {
	cleaned := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(raw, "`", "")))
	if cleaned == "" {
		return parsedSearchQuery{}
	}

	segs := splitSearchSegments(cleaned)
	if len(segs) > 3 {
		segs = segs[len(segs)-3:]
	}

	return parsedSearchQuery{
		raw:            cleaned,
		segments:       segs,
		collapseShards: !queryTargetsShardDigits(segs[len(segs)-1]),
	}
}

// splitSearchSegments splits a lowercased search query on "." while preserving
// dots inside a domain-scoped GCP project prefix such as "example.com:proj.ds.tbl".
func splitSearchSegments(q string) []string {
	if colonIdx := strings.IndexByte(q, ':'); colonIdx > 0 {
		afterColon := q[colonIdx+1:]
		if dotRel := strings.IndexByte(afterColon, '.'); dotRel >= 0 {
			proj := q[:colonIdx+1+dotRel]
			rest := strings.Split(afterColon[dotRel+1:], ".")

			return append([]string{proj}, rest...)
		}

		return []string{q}
	}

	return strings.Split(q, ".")
}

// queryTargetsShardDigits reports whether term explicitly targets digits of a
// YYYYMMDD shard suffix (for example "events_2026", "20261205", "events_2",
// or separator-less "events20").
func queryTargetsShardDigits(term string) bool {
	if term == "" {
		return false
	}

	if hasConsecutiveDigits(term, 4) || hasSeparatedDigitTail(term) {
		return true
	}

	return hasTrailingYearPrefixDigits(term)
}

func hasConsecutiveDigits(s string, minRun int) bool {
	run := 0
	for i := range len(s) {
		if isASCIIDigit(s[i]) {
			run++
			if run >= minRun {
				return true
			}
		} else {
			run = 0
		}
	}

	return false
}

func hasSeparatedDigitTail(s string) bool {
	sep := strings.LastIndexAny(s, "_-")
	if sep < 0 || sep+1 >= len(s) {
		return false
	}

	for i := sep + 1; i < len(s); i++ {
		if !isASCIIDigit(s[i]) {
			return false
		}
	}

	return true
}

// hasTrailingYearPrefixDigits matches separator-less shard prefixes ending in
// a non-digit followed by a 19xx/20xx/21xx year prefix (e.g. "events20",
// "events202").
func hasTrailingYearPrefixDigits(s string) bool {
	i := len(s)
	for i > 0 && isASCIIDigit(s[i-1]) {
		i--
	}

	tail := s[i:]
	if i == 0 || len(tail) < 2 {
		return false
	}

	return strings.HasPrefix(tail, "19") || strings.HasPrefix(tail, "20") || strings.HasPrefix(tail, "21")
}

type searchFilter struct {
	allowedKinds     map[SearchObjectKind]struct{}
	allowedProjects  map[string]struct{}
	priorityProjects map[string]struct{}
	priorityDatasets map[string]struct{}
	collapseShards   bool
}

func buildSearchFilter(req SearchRequest, parsed parsedSearchQuery, defaultProject string) searchFilter {
	f := searchFilter{
		allowedProjects:  lowerStringSet(req.Projects),
		priorityProjects: lowerStringSet(req.PriorityProjects),
		priorityDatasets: lowerDatasetSet(req.PriorityDatasets),
	}

	if len(req.Kinds) > 0 {
		f.allowedKinds = make(map[SearchObjectKind]struct{}, len(req.Kinds))
		for _, k := range req.Kinds {
			f.allowedKinds[k] = struct{}{}
		}
	}

	f.collapseShards = !req.DisableShardCollapse && parsed.collapseShards && f.allowsKind(SearchKindShardGroup)

	if dp := strings.ToLower(strings.TrimSpace(defaultProject)); dp != "" {
		if f.priorityProjects == nil {
			f.priorityProjects = make(map[string]struct{}, 1)
		}
		f.priorityProjects[dp] = struct{}{}
	}

	return f
}

func lowerStringSet(vals []string) map[string]struct{} {
	if len(vals) == 0 {
		return nil
	}

	out := make(map[string]struct{}, len(vals))
	for _, v := range vals {
		if lv := strings.ToLower(strings.TrimSpace(v)); lv != "" {
			out[lv] = struct{}{}
		}
	}

	return out
}

func lowerDatasetSet(refs []DatasetRef) map[string]struct{} {
	if len(refs) == 0 {
		return nil
	}

	out := make(map[string]struct{}, len(refs))
	for _, d := range refs {
		lp := strings.ToLower(strings.TrimSpace(d.Project))
		ld := strings.ToLower(strings.TrimSpace(d.Dataset))
		if lp != "" && ld != "" {
			out[lp+"."+ld] = struct{}{}
		}
	}

	return out
}

func (f searchFilter) allowsKind(kind SearchObjectKind) bool {
	if len(f.allowedKinds) == 0 {
		return true
	}

	_, ok := f.allowedKinds[kind]

	return ok
}

func (f searchFilter) allowsProject(project string) bool {
	if len(f.allowedProjects) == 0 {
		return true
	}

	_, ok := f.allowedProjects[strings.ToLower(project)]

	return ok
}

func (f searchFilter) wantsTablesOrShards() bool {
	return f.allowsKind(SearchKindTable) || f.allowsKind(SearchKindShardGroup)
}

type searchHitKey struct {
	kind    SearchObjectKind
	project string
	dataset string
	name    string
}

type searchAccumulator struct {
	store  *Store
	cfg    IndexConfig
	snap   scheduleSnapshot
	filter searchFilter
	hits   map[searchHitKey]SearchHit
}

func (s *Store) newSearchAccumulator(filter searchFilter, now time.Time) *searchAccumulator {
	var snap scheduleSnapshot
	if s.disk != nil {
		snap = s.disk.cachedScheduleSnapshot(now)
	}

	return &searchAccumulator{
		store:  s,
		cfg:    s.currentIndexConfig(),
		snap:   snap,
		filter: filter,
		hits:   make(map[searchHitKey]SearchHit),
	}
}

func (a *searchAccumulator) add(hit SearchHit) {
	if !a.filter.allowsKind(hit.Kind) {
		return
	}

	if hit.Project != "" && !a.filter.allowsProject(hit.Project) {
		return
	}

	key := searchHitKey{
		kind:    hit.Kind,
		project: strings.ToLower(hit.Project),
		dataset: strings.ToLower(hit.Dataset),
		name:    strings.ToLower(hit.Name),
	}

	if existing, exists := a.hits[key]; exists {
		a.hits[key] = mergeSearchHits(existing, hit)

		return
	}

	a.hits[key] = hit
}

func mergeSearchHits(dst, src SearchHit) SearchHit {
	if dst.FriendlyName == "" && src.FriendlyName != "" {
		dst.FriendlyName = src.FriendlyName
	}

	if dst.Location == "" && src.Location != "" {
		dst.Location = src.Location
	}

	if dst.TableType == "" && src.TableType != "" {
		dst.TableType = src.TableType
	}

	if src.ShardCount > dst.ShardCount {
		dst.ShardCount = src.ShardCount
	}

	if src.NewestShard > dst.NewestShard {
		dst.NewestShard = src.NewestShard
	}

	if !src.Stale {
		dst.Stale = false
	}

	return dst
}

type shardBucketKey struct {
	project string
	dataset string
	base    string
}

func (a *searchAccumulator) reconcileShards(filter searchFilter) {
	if !filter.collapseShards {
		return
	}

	buckets := make(map[shardBucketKey][]searchHitKey)
	for k, h := range a.hits {
		if h.Kind != SearchKindTable {
			continue
		}

		base := shardBaseOf(h.Name, h.TableType)
		if base == "" {
			continue
		}

		bk := shardBucketKey{project: k.project, dataset: k.dataset, base: strings.ToLower(base)}
		if a.mergeRawShardIntoExistingGroup(k, h, bk) {
			continue
		}

		buckets[bk] = append(buckets[bk], k)
	}

	for bk, keys := range buckets {
		if len(keys) >= 2 {
			a.collapseRawShardBucket(bk, keys)
		}
	}
}

func (a *searchAccumulator) mergeRawShardIntoExistingGroup(k searchHitKey, h SearchHit, bk shardBucketKey) bool {
	gKey := searchHitKey{kind: SearchKindShardGroup, project: bk.project, dataset: bk.dataset, name: bk.base}
	grp, exists := a.hits[gKey]
	if !exists {
		return false
	}

	if h.Name > grp.NewestShard {
		grp.NewestShard = h.Name
	}
	if grp.FriendlyName == "" && h.FriendlyName != "" {
		grp.FriendlyName = h.FriendlyName
	}
	if !h.Stale {
		grp.Stale = false
	}
	a.hits[gKey] = grp
	delete(a.hits, k)

	return true
}

func (a *searchAccumulator) collapseRawShardBucket(bk shardBucketKey, keys []searchHitKey) {
	var merged SearchHit
	for i, k := range keys {
		h := a.hits[k]
		delete(a.hits, k)
		if i == 0 {
			merged = SearchHit{
				Kind:         SearchKindShardGroup,
				Project:      h.Project,
				Dataset:      h.Dataset,
				Name:         shardBaseOf(h.Name, h.TableType),
				NewestShard:  h.Name,
				TableType:    TableTypeTable,
				FriendlyName: h.FriendlyName,
				ShardCount:   1,
				Stale:        h.Stale,
				Source:       h.Source,
			}

			continue
		}

		merged.ShardCount++
		if h.Name > merged.NewestShard {
			merged.NewestShard = h.Name
		}
		if merged.FriendlyName == "" && h.FriendlyName != "" {
			merged.FriendlyName = h.FriendlyName
		}
		if !h.Stale {
			merged.Stale = false
		}
	}

	a.hits[searchHitKey{kind: SearchKindShardGroup, project: bk.project, dataset: bk.dataset, name: bk.base}] = merged
}

func (a *searchAccumulator) finalize(parsed parsedSearchQuery, filter searchFilter, capLimit int) ([]SearchHit, bool) {
	if len(a.hits) == 0 {
		return nil, false
	}

	a.reconcileShards(filter)

	type rankedHit struct {
		hit      SearchHit
		tier     int
		priority int // 0 = priority dataset, 1 = priority project, 2 = normal
		kindOrd  int
		nameLow  string
		projLow  string
		dsLow    string
	}

	term := parsed.lastSegment()
	items := make([]rankedHit, 0, len(a.hits))
	for _, h := range a.hits {
		projLow := strings.ToLower(h.Project)
		dsLow := strings.ToLower(h.Dataset)
		prio := 2
		if _, ok := filter.priorityDatasets[projLow+"."+dsLow]; ok && dsLow != "" {
			prio = 0
		} else if _, ok := filter.priorityProjects[projLow]; ok {
			prio = 1
		}

		items = append(items, rankedHit{
			hit:      h,
			tier:     searchHitRank(h, term),
			priority: prio,
			kindOrd:  searchKindOrder(h.Kind),
			nameLow:  strings.ToLower(h.Name),
			projLow:  projLow,
			dsLow:    dsLow,
		})
	}

	slices.SortFunc(items, func(x, y rankedHit) int {
		if c := cmp.Compare(x.tier, y.tier); c != 0 {
			return c
		}

		if c := cmp.Compare(x.priority, y.priority); c != 0 {
			return c
		}

		if c := cmp.Compare(x.kindOrd, y.kindOrd); c != 0 {
			return c
		}

		if c := strings.Compare(x.nameLow, y.nameLow); c != 0 {
			return c
		}

		if c := strings.Compare(x.projLow, y.projLow); c != 0 {
			return c
		}

		if c := strings.Compare(x.dsLow, y.dsLow); c != 0 {
			return c
		}

		return strings.Compare(x.hit.Name, y.hit.Name)
	})

	truncated := len(items) > capLimit
	n := min(capLimit, len(items))
	out := make([]SearchHit, n)
	for i := range n {
		out[i] = items[i].hit
	}

	return out, truncated
}

func searchHitRank(h SearchHit, term string) int {
	if term == "" {
		return 1
	}

	nameLower := strings.ToLower(h.Name)
	if nameLower == term {
		return 0
	}

	if strings.HasPrefix(nameLower, term) {
		return 1
	}

	if strings.Contains(nameLower, "_"+term) || strings.Contains(nameLower, "-"+term) {
		return 2
	}

	if strings.Contains(nameLower, term) {
		return 3
	}

	return 4
}

func searchKindOrder(k SearchObjectKind) int {
	switch k {
	case SearchKindTable:
		return 0
	case SearchKindShardGroup:
		return 1
	case SearchKindDataset:
		return 2
	case SearchKindProject:
		return 3
	case SearchKindRoutine:
		return 4
	case SearchKindModel:
		return 5
	default:
		return 6
	}
}

func matchesSearchTerm(name, friendlyName, term string, allowSubstring bool) bool {
	if term == "" {
		return true
	}

	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, term) {
		return true
	}

	if !allowSubstring {
		return false
	}

	if strings.Contains(lower, term) {
		return true
	}

	return friendlyName != "" && strings.Contains(strings.ToLower(friendlyName), term)
}

func (s *Store) collectMemorySWRHits(acc *searchAccumulator, parsed parsedSearchQuery, filter searchFilter, now time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if len(parsed.segments) == 1 && filter.allowsKind(SearchKindProject) {
		s.collectMemoryProjectHitsLocked(acc, parsed.segments[0], now)
	}

	if len(parsed.segments) <= 2 && filter.allowsKind(SearchKindDataset) {
		s.collectMemoryDatasetHitsLocked(acc, parsed, now)
	}

	if filter.wantsTablesOrShards() {
		s.collectMemoryTableHitsLocked(acc, parsed, filter, now)
	}

	if filter.allowsKind(SearchKindRoutine) {
		s.collectMemoryRoutineHitsLocked(acc, parsed, now)
	}

	if filter.allowsKind(SearchKindModel) {
		s.collectMemoryModelHitsLocked(acc, parsed, now)
	}
}

func (s *Store) collectMemoryProjectHitsLocked(acc *searchAccumulator, term string, now time.Time) {
	allowSub := len(term) >= minSubstringSearchLen
	for _, entry := range s.projects {
		if matchesSearchTerm(entry.summary.ID, entry.summary.FriendlyName, term, allowSub) {
			acc.add(SearchHit{
				Kind:         SearchKindProject,
				Project:      entry.summary.ID,
				Name:         entry.summary.ID,
				FriendlyName: entry.summary.FriendlyName,
				Stale:        acc.isHitStale(entry.summary.ID, "", entry.loadedAt, now),
				Source:       SearchSourceMemory,
			})
		}
	}

	if dp := strings.TrimSpace(s.opts.DefaultProject); dp != "" && matchesSearchTerm(dp, "", term, allowSub) {
		acc.add(SearchHit{
			Kind:    SearchKindProject,
			Project: dp,
			Name:    dp,
			Source:  SearchSourceMemory,
		})
	}
}

func (s *Store) collectMemoryDatasetHitsLocked(acc *searchAccumulator, parsed parsedSearchQuery, now time.Time) {
	var projFilter, dsTerm string
	if len(parsed.segments) == 1 {
		dsTerm = parsed.segments[0]
	} else {
		projFilter = parsed.segments[0]
		dsTerm = parsed.segments[1]
	}
	allowSub := len(dsTerm) >= minSubstringSearchLen

	for projLower, entry := range s.datasetLists {
		if projFilter != "" && projLower != projFilter {
			continue
		}

		s.collectDatasetEntryHits(acc, projLower, entry, dsTerm, allowSub, now)
	}
}

func (s *Store) collectDatasetEntryHits(
	acc *searchAccumulator,
	projLower string,
	entry datasetListCacheEntry,
	dsTerm string,
	allowSub bool,
	now time.Time,
) {
	if len(entry.summaries) > 0 {
		for _, ds := range entry.summaries {
			if isTempDataset(ds.Ref.Dataset) || !matchesSearchTerm(ds.Ref.Dataset, ds.FriendlyName, dsTerm, allowSub) {
				continue
			}

			acc.add(SearchHit{
				Kind:         SearchKindDataset,
				Project:      ds.Ref.Project,
				Dataset:      ds.Ref.Dataset,
				Name:         ds.Ref.Dataset,
				FriendlyName: ds.FriendlyName,
				Location:     ds.Location,
				Stale:        acc.isHitStale(ds.Ref.Project, ds.Ref.Dataset, entry.loadedAt, now),
				Source:       SearchSourceMemory,
			})
		}

		return
	}

	for _, ds := range entry.datasets {
		if isTempDataset(ds) || !matchesSearchTerm(ds, "", dsTerm, allowSub) {
			continue
		}

		acc.add(SearchHit{
			Kind:    SearchKindDataset,
			Project: projLower,
			Dataset: ds,
			Name:    ds,
			Stale:   acc.isHitStale(projLower, ds, entry.loadedAt, now),
			Source:  SearchSourceMemory,
		})
	}
}

type memShardGroup struct {
	project      string
	dataset      string
	baseName     string
	newestShard  string
	friendlyName string
	count        int
	latestFetch  time.Time
	hasStatic    bool
}

type memTableCollector struct {
	store      *Store
	acc        *searchAccumulator
	filter     searchFilter
	projFilter string
	dsFilter   string
	tblTerm    string
	allowSub   bool
	now        time.Time
	groups     map[string]*memShardGroup
	seenTables map[string]struct{}
}

func (s *Store) collectMemoryTableHitsLocked(acc *searchAccumulator, parsed parsedSearchQuery, filter searchFilter, now time.Time) {
	projFilter, dsFilter, tblTerm := qualifiedFilters(parsed)
	c := &memTableCollector{
		store:      s,
		acc:        acc,
		filter:     filter,
		projFilter: projFilter,
		dsFilter:   dsFilter,
		tblTerm:    tblTerm,
		allowSub:   len(tblTerm) >= minSubstringSearchLen,
		now:        now,
		groups:     make(map[string]*memShardGroup),
		seenTables: make(map[string]struct{}),
	}

	for _, entry := range s.mem {
		if entry.meta != nil {
			c.visit(entry.meta.Ref, entry.meta.Type, entry.meta.FriendlyName, entry.fetchedAt, entry.static)
		}
	}

	for _, entry := range s.tableLists {
		for _, ts := range entry.tables {
			c.visit(ts.Ref, ts.Type, ts.FriendlyName, entry.loadedAt, false)
		}
	}

	c.flushGroups()
}

func (c *memTableCollector) visit(ref TableRef, tblType TableType, friendly string, fetchedAt time.Time, static bool) {
	if !c.matchesScope(ref) {
		return
	}

	fullKey := strings.ToLower(ref.FullName())
	if _, dup := c.seenTables[fullKey]; dup {
		return
	}
	c.seenTables[fullKey] = struct{}{}

	if tblType == "" {
		tblType = TableTypeTable
	}

	if c.filter.collapseShards {
		if base := shardBaseOf(ref.Table, tblType); base != "" {
			c.addShard(ref, base, friendly, fetchedAt, static)

			return
		}
	}

	if !matchesSearchTerm(ref.Table, friendly, c.tblTerm, c.allowSub) {
		return
	}

	c.acc.add(SearchHit{
		Kind:         SearchKindTable,
		Project:      ref.Project,
		Dataset:      ref.Dataset,
		Name:         ref.Table,
		TableType:    tblType,
		FriendlyName: friendly,
		Stale:        !static && c.acc.isHitStale(ref.Project, ref.Dataset, fetchedAt, c.now),
		Source:       SearchSourceMemory,
	})
}

func (c *memTableCollector) matchesScope(ref TableRef) bool {
	if ref.Table == "" || isTempDataset(ref.Dataset) {
		return false
	}

	if c.projFilter != "" && !strings.EqualFold(ref.Project, c.projFilter) {
		return false
	}

	return c.dsFilter == "" || strings.EqualFold(ref.Dataset, c.dsFilter)
}

func (c *memTableCollector) addShard(ref TableRef, base, friendly string, fetchedAt time.Time, static bool) {
	if !matchesSearchTerm(base, friendly, c.tblTerm, c.allowSub) {
		return
	}

	gKey := strings.ToLower(ref.Project) + "\x00" + strings.ToLower(ref.Dataset) + "\x00" + strings.ToLower(base)
	g, ok := c.groups[gKey]
	if !ok {
		g = &memShardGroup{
			project:      ref.Project,
			dataset:      ref.Dataset,
			baseName:     base,
			newestShard:  ref.Table,
			friendlyName: friendly,
			latestFetch:  fetchedAt,
			hasStatic:    static,
		}
		c.groups[gKey] = g
	}

	g.count++
	if ref.Table > g.newestShard {
		g.newestShard = ref.Table
	}
	if fetchedAt.After(g.latestFetch) {
		g.latestFetch = fetchedAt
	}
	if static {
		g.hasStatic = true
	}
}

func (c *memTableCollector) flushGroups() {
	for _, g := range c.groups {
		stale := !g.hasStatic && c.acc.isHitStale(g.project, g.dataset, g.latestFetch, c.now)
		if g.count > 1 && c.filter.allowsKind(SearchKindShardGroup) {
			c.acc.add(SearchHit{
				Kind:         SearchKindShardGroup,
				Project:      g.project,
				Dataset:      g.dataset,
				Name:         g.baseName,
				NewestShard:  g.newestShard,
				TableType:    TableTypeTable,
				FriendlyName: g.friendlyName,
				ShardCount:   g.count,
				Stale:        stale,
				Source:       SearchSourceMemory,
			})

			continue
		}

		c.acc.add(SearchHit{
			Kind:         SearchKindTable,
			Project:      g.project,
			Dataset:      g.dataset,
			Name:         g.newestShard,
			TableType:    TableTypeTable,
			FriendlyName: g.friendlyName,
			Stale:        stale,
			Source:       SearchSourceMemory,
		})
	}
}

func (s *Store) collectMemoryRoutineHitsLocked(acc *searchAccumulator, parsed parsedSearchQuery, now time.Time) {
	projFilter, dsFilter, term := qualifiedFilters(parsed)
	allowSub := len(term) >= minSubstringSearchLen

	for _, entry := range s.routines.entries {
		if entry.meta == nil {
			continue
		}

		ref := entry.meta.Ref
		if ref.Table == "" || isTempDataset(ref.Dataset) {
			continue
		}

		if projFilter != "" && !strings.EqualFold(ref.Project, projFilter) {
			continue
		}

		if dsFilter != "" && !strings.EqualFold(ref.Dataset, dsFilter) {
			continue
		}

		if !matchesSearchTerm(ref.Table, "", term, allowSub) {
			continue
		}

		acc.add(SearchHit{
			Kind:        SearchKindRoutine,
			Project:     ref.Project,
			Dataset:     ref.Dataset,
			Name:        ref.Table,
			RoutineType: entry.meta.RoutineType,
			Stale:       acc.isHitStale(ref.Project, ref.Dataset, entry.fetchedAt, now),
			Source:      SearchSourceMemory,
		})
	}
}

func (s *Store) collectMemoryModelHitsLocked(acc *searchAccumulator, parsed parsedSearchQuery, now time.Time) {
	projFilter, dsFilter, term := qualifiedFilters(parsed)
	allowSub := len(term) >= minSubstringSearchLen

	for _, entry := range s.models.entries {
		if entry.meta == nil {
			continue
		}

		ref := entry.meta.Ref
		if ref.Table == "" || isTempDataset(ref.Dataset) {
			continue
		}

		if projFilter != "" && !strings.EqualFold(ref.Project, projFilter) {
			continue
		}

		if dsFilter != "" && !strings.EqualFold(ref.Dataset, dsFilter) {
			continue
		}

		if !matchesSearchTerm(ref.Table, "", term, allowSub) {
			continue
		}

		acc.add(SearchHit{
			Kind:      SearchKindModel,
			Project:   ref.Project,
			Dataset:   ref.Dataset,
			Name:      ref.Table,
			ModelType: entry.meta.ModelType,
			Stale:     acc.isHitStale(ref.Project, ref.Dataset, entry.fetchedAt, now),
			Source:    SearchSourceMemory,
		})
	}
}

func qualifiedFilters(parsed parsedSearchQuery) (projFilter, dsFilter, term string) {
	switch len(parsed.segments) {
	case 1:
		return "", "", parsed.segments[0]
	case 2:
		return "", parsed.segments[0], parsed.segments[1]
	default:
		return parsed.segments[0], parsed.segments[1], parsed.segments[2]
	}
}

func projectFilterSQL(filter searchFilter, disallowIndex bool) (string, []any) {
	n := len(filter.allowedProjects)
	if n == 0 || n > maxSQLProjectInFilter {
		return "", nil
	}

	projs := make([]string, 0, n)
	for p := range filter.allowedProjects {
		projs = append(projs, p)
	}
	slices.Sort(projs)

	args := make([]any, len(projs))
	for i, p := range projs {
		args[i] = p
	}

	col := "project_lower"
	if disallowIndex {
		col = "+project_lower"
	}

	return ` AND ` + col + ` IN (` + sqlPlaceholders(len(projs)) + `)`, args
}

func appendSQLArgs(head, mid []any, tail ...any) []any {
	out := make([]any, 0, len(head)+len(mid)+len(tail))
	out = append(out, head...)
	out = append(out, mid...)
	out = append(out, tail...)

	return out
}

func (s *Store) collectDiskSWRHits(
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	filter searchFilter,
	capLimit int,
	now time.Time,
) bool {
	retention := max(s.disk.policy.maxTTL(), s.disk.effectiveRetentionTTL())
	if retention <= 0 {
		return false
	}

	db, release, err := s.disk.acquireDB(false)
	if err != nil {
		return false
	}

	ctx := diskReadContext()
	cutoff := now.Add(-retention).UnixNano()
	sqlLimit := min(max(capLimit*4, 256), maxDiskSearchRows)
	projClauseIdx, projArgs := projectFilterSQL(filter, false)
	projClauseNoIdx, _ := projectFilterSQL(filter, true)

	var queryErr error
	if len(parsed.segments) == 1 && filter.allowsKind(SearchKindProject) {
		queryErr = s.queryDiskProjectsSWR(ctx, db, acc, parsed.segments[0], projClauseIdx, projArgs, cutoff, sqlLimit, now)
	}

	if queryErr == nil && len(parsed.segments) <= 2 && filter.allowsKind(SearchKindDataset) {
		queryErr = s.queryDiskDatasetsSWR(ctx, db, acc, parsed, projClauseNoIdx, projArgs, cutoff, sqlLimit, now)
	}

	if queryErr == nil && filter.wantsTablesOrShards() {
		queryErr = s.queryDiskTablesSWR(ctx, db, acc, parsed, filter, projClauseNoIdx, projArgs, cutoff, sqlLimit, capLimit, now)
	}

	release()
	if queryErr != nil {
		s.disk.resetIfCorrupt(db, queryErr)

		return false
	}

	return true
}

func (s *Store) queryDiskProjectsSWR(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	term, projClause string,
	projArgs []any,
	cutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	upper, hasUpper := prefixUpperBound(term)
	if hasUpper {
		q := `SELECT project, friendly_name, fetched_at
			    FROM project_cache
			   WHERE project_lower >= ? AND project_lower < ?
			     AND +fetched_at >= ?` + projClause + `
			   ORDER BY project_lower ASC
			   LIMIT ?`
		if err := s.scanProjectHits(ctx, db, acc, q, appendSQLArgs([]any{term, upper, cutoff}, projArgs, sqlLimit), now); err != nil {
			return err
		}
	}

	if len(term) >= minSubstringSearchLen {
		q := `SELECT project, friendly_name, fetched_at
			    FROM project_cache
			   WHERE (instr(project_lower, ?) > 1 OR instr(LOWER(friendly_name), ?) > 0)
			     AND +fetched_at >= ?` + projClause + `
			   LIMIT ?`

		return s.scanProjectHits(ctx, db, acc, q, appendSQLArgs([]any{term, term, cutoff}, projArgs, sqlLimit), now)
	}

	return nil
}

func (s *Store) scanProjectHits(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	query string,
	args []any,
	now time.Time,
) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			proj, friendly string
			fetchedAt      int64
		)
		if scanErr := rows.Scan(&proj, &friendly, &fetchedAt); scanErr != nil || proj == "" {
			continue
		}

		acc.add(SearchHit{
			Kind:         SearchKindProject,
			Project:      proj,
			Name:         proj,
			FriendlyName: friendly,
			Stale:        acc.isHitStale(proj, "", time.Unix(0, fetchedAt), now),
			Source:       SearchSourceDiskCache,
		})
	}

	return rows.Err()
}

func (s *Store) queryDiskDatasetsSWR(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	projClause string,
	projArgs []any,
	cutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	if len(parsed.segments) == 2 {
		return s.queryDiskDatasetsQualifiedSWR(ctx, db, acc, parsed.segments[0], parsed.segments[1], cutoff, sqlLimit, now)
	}

	term := parsed.segments[0]
	upper, hasUpper := prefixUpperBound(term)
	if hasUpper {
		q := `SELECT project, dataset, friendly_name, location, fetched_at
			    FROM dataset_list_entry_cache
			   WHERE dataset_lower >= ? AND dataset_lower < ?
			     AND +fetched_at >= ?
			     AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
			   ORDER BY dataset_lower ASC
			   LIMIT ?`
		if err := s.scanDatasetHits(ctx, db, acc, q, appendSQLArgs([]any{term, upper, cutoff}, projArgs, sqlLimit), now); err != nil {
			return err
		}
	}

	if len(term) >= minSubstringSearchLen {
		q := `SELECT project, dataset, friendly_name, location, fetched_at
			    FROM dataset_list_entry_cache
			   WHERE (instr(dataset_lower, ?) > 1 OR instr(LOWER(friendly_name), ?) > 0)
			     AND +fetched_at >= ?
			     AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
			   LIMIT ?`

		return s.scanDatasetHits(ctx, db, acc, q, appendSQLArgs([]any{term, term, cutoff}, projArgs, sqlLimit), now)
	}

	return nil
}

func (s *Store) queryDiskDatasetsQualifiedSWR(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	projLower, dsTerm string,
	cutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	if dsTerm == "" {
		return s.scanDatasetHits(
			ctx, db, acc,
			`SELECT project, dataset, friendly_name, location, fetched_at
			   FROM dataset_list_entry_cache
			  WHERE project_lower = ?
			    AND +fetched_at >= ?
			    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
			  ORDER BY dataset_lower ASC
			  LIMIT ?`,
			[]any{projLower, cutoff, sqlLimit},
			now,
		)
	}

	upper, hasUpper := prefixUpperBound(dsTerm)
	if hasUpper {
		if err := s.scanDatasetHits(
			ctx, db, acc,
			`SELECT project, dataset, friendly_name, location, fetched_at
			   FROM dataset_list_entry_cache
			  WHERE project_lower = ?
			    AND dataset_lower >= ? AND dataset_lower < ?
			    AND +fetched_at >= ?
			    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
			  ORDER BY dataset_lower ASC
			  LIMIT ?`,
			[]any{projLower, dsTerm, upper, cutoff, sqlLimit},
			now,
		); err != nil {
			return err
		}
	}

	if len(dsTerm) >= minSubstringSearchLen {
		return s.scanDatasetHits(
			ctx, db, acc,
			`SELECT project, dataset, friendly_name, location, fetched_at
			   FROM dataset_list_entry_cache
			  WHERE project_lower = ?
			    AND instr(dataset_lower, ?) > 1
			    AND +fetched_at >= ?
			    AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
			  LIMIT ?`,
			[]any{projLower, dsTerm, cutoff, sqlLimit},
			now,
		)
	}

	return nil
}

func (s *Store) scanDatasetHits(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	query string,
	args []any,
	now time.Time,
) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			proj, ds, friendly, loc string
			fetchedAt               int64
		)
		if scanErr := rows.Scan(&proj, &ds, &friendly, &loc, &fetchedAt); scanErr != nil || proj == "" || ds == "" || isTempDataset(ds) {
			continue
		}

		acc.add(SearchHit{
			Kind:         SearchKindDataset,
			Project:      proj,
			Dataset:      ds,
			Name:         ds,
			FriendlyName: friendly,
			Location:     loc,
			Stale:        acc.isHitStale(proj, ds, time.Unix(0, fetchedAt), now),
			Source:       SearchSourceDiskCache,
		})
	}

	return rows.Err()
}

func (s *Store) queryDiskTablesSWR(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	filter searchFilter,
	projClause string,
	projArgs []any,
	cutoff int64,
	sqlLimit, capLimit int,
	now time.Time,
) error {
	switch len(parsed.segments) {
	case 3:
		if err := s.queryDiskTables3Seg(ctx, db, acc, parsed.segments[0], parsed.segments[1], parsed.segments[2], filter, cutoff, sqlLimit, now); err != nil {
			return err
		}

		return s.queryTableCache3Seg(ctx, db, acc, parsed.segments[0], parsed.segments[1], parsed.segments[2], cutoff, sqlLimit, now)
	case 2:
		if err := s.queryDiskTables2Seg(ctx, db, acc, parsed.segments[0], parsed.segments[1], filter, projClause, projArgs, cutoff, sqlLimit, now); err != nil {
			return err
		}

		return s.queryTableCache2Seg(ctx, db, acc, parsed.segments[0], parsed.segments[1], projClause, projArgs, cutoff, sqlLimit, now)
	default:
		return s.queryDiskTables1Seg(ctx, db, acc, parsed.segments[0], filter, projClause, projArgs, cutoff, sqlLimit, capLimit, now)
	}
}

func (s *Store) queryDiskTables1Seg(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	term string,
	filter searchFilter,
	projClause string,
	projArgs []any,
	cutoff int64,
	sqlLimit, capLimit int,
	now time.Time,
) error {
	upper, hasUpper := prefixUpperBound(term)
	allowSub := len(term) >= minSubstringSearchLen

	var err error
	if filter.collapseShards {
		err = s.queryDiskTables1SegCollapsed(ctx, db, acc, term, upper, hasUpper, allowSub, filter, projClause, projArgs, cutoff, sqlLimit, capLimit, now)
	} else {
		err = s.queryDiskTables1SegFlat(ctx, db, acc, term, upper, hasUpper, allowSub, projClause, projArgs, cutoff, sqlLimit, capLimit, now)
	}
	if err != nil {
		return err
	}

	return s.queryTableCache1Seg(ctx, db, acc, term, upper, hasUpper, allowSub, projClause, projArgs, cutoff, sqlLimit, capLimit, now)
}

func (s *Store) queryDiskTables1SegCollapsed(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	term, upper string,
	hasUpper, allowSub bool,
	filter searchFilter,
	projClause string,
	projArgs []any,
	cutoff int64,
	sqlLimit, capLimit int,
	now time.Time,
) error {
	if hasUpper {
		qShard := `SELECT project, dataset, shard_base_lower, MAX(table_name), MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
			         FROM table_list_entry_cache
			        WHERE shard_base_lower != ''
			          AND shard_base_lower >= ? AND shard_base_lower < ?
			          AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
			        GROUP BY shard_base_lower, project_lower, dataset_lower
			       HAVING MAX(fetched_at) >= ?
			        LIMIT ?`
		if err := s.scanShardGroupHits(ctx, db, acc, filter, qShard, appendSQLArgs([]any{term, upper}, projArgs, cutoff, sqlLimit), now); err != nil {
			return err
		}

		qPlain := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			         FROM table_list_entry_cache
			        WHERE table_lower >= ? AND table_lower < ?
			          AND +shard_base_lower = ''
			          AND +fetched_at >= ?
			          AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
			        ORDER BY table_lower ASC
			        LIMIT ?`
		if err := s.scanPlainTableHits(ctx, db, acc, qPlain, appendSQLArgs([]any{term, upper, cutoff}, projArgs, sqlLimit), now); err != nil {
			return err
		}
	}

	if !allowSub || len(acc.hits) >= capLimit {
		return nil
	}

	qShardSub := `SELECT project, dataset, shard_base_lower, MAX(table_name), MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
		            FROM table_list_entry_cache
		           WHERE shard_base_lower != ''
		             AND instr(shard_base_lower, ?) > 1
		             AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
		           GROUP BY shard_base_lower, project_lower, dataset_lower
		          HAVING MAX(fetched_at) >= ?
		           LIMIT ?`
	if err := s.scanShardGroupHits(ctx, db, acc, filter, qShardSub, appendSQLArgs([]any{term}, projArgs, cutoff, sqlLimit), now); err != nil {
		return err
	}

	qPlainSub := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		            FROM table_list_entry_cache
		           WHERE +shard_base_lower = ''
		             AND instr(table_lower, ?) > 1
		             AND +fetched_at >= ?
		             AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
		           LIMIT ?`

	return s.scanPlainTableHits(ctx, db, acc, qPlainSub, appendSQLArgs([]any{term, cutoff}, projArgs, sqlLimit), now)
}

func (s *Store) queryDiskTables1SegFlat(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	term, upper string,
	hasUpper, allowSub bool,
	projClause string,
	projArgs []any,
	cutoff int64,
	sqlLimit, capLimit int,
	now time.Time,
) error {
	if hasUpper {
		q := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			    FROM table_list_entry_cache
			   WHERE table_lower >= ? AND table_lower < ?
			     AND +fetched_at >= ?
			     AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
			   ORDER BY table_lower ASC
			   LIMIT ?`
		if err := s.scanPlainTableHits(ctx, db, acc, q, appendSQLArgs([]any{term, upper, cutoff}, projArgs, sqlLimit), now); err != nil {
			return err
		}
	}

	if !allowSub || len(acc.hits) >= capLimit {
		return nil
	}

	qSub := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		       FROM table_list_entry_cache
		      WHERE instr(table_lower, ?) > 1
		        AND +fetched_at >= ?
		        AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
		      LIMIT ?`

	return s.scanPlainTableHits(ctx, db, acc, qSub, appendSQLArgs([]any{term, cutoff}, projArgs, sqlLimit), now)
}

func (s *Store) queryTableCache1Seg(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	term, upper string,
	hasUpper, allowSub bool,
	projClause string,
	projArgs []any,
	cutoff int64,
	sqlLimit, capLimit int,
	now time.Time,
) error {
	if hasUpper {
		q := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			    FROM table_cache
			   WHERE table_lower >= ? AND table_lower < ?
			     AND +fetched_at >= ?
			     AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
			   ORDER BY table_lower ASC
			   LIMIT ?`
		if err := s.scanPlainTableHits(ctx, db, acc, q, appendSQLArgs([]any{term, upper, cutoff}, projArgs, sqlLimit), now); err != nil {
			return err
		}
	}

	if !allowSub || len(acc.hits) >= capLimit {
		return nil
	}

	qSub := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		       FROM table_cache
		      WHERE instr(table_lower, ?) > 1
		        AND +fetched_at >= ?
		        AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
		      LIMIT ?`

	return s.scanPlainTableHits(ctx, db, acc, qSub, appendSQLArgs([]any{term, cutoff}, projArgs, sqlLimit), now)
}

func (s *Store) queryTableCache2Seg(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	dsLower, tblTerm, projClause string,
	projArgs []any,
	cutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	if isTempDataset(dsLower) {
		return nil
	}

	if tblTerm == "" {
		q := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			    FROM table_cache
			   WHERE dataset_lower = ?
			     AND +fetched_at >= ?` + projClause + `
			   ORDER BY table_lower ASC
			   LIMIT ?`

		return s.scanPlainTableHits(ctx, db, acc, q, appendSQLArgs([]any{dsLower, cutoff}, projArgs, sqlLimit), now)
	}

	upper, hasUpper := prefixUpperBound(tblTerm)
	if hasUpper {
		q := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			    FROM table_cache
			   WHERE dataset_lower = ?
			     AND table_lower >= ? AND table_lower < ?
			     AND +fetched_at >= ?` + projClause + `
			   ORDER BY table_lower ASC
			   LIMIT ?`
		if err := s.scanPlainTableHits(ctx, db, acc, q, appendSQLArgs([]any{dsLower, tblTerm, upper, cutoff}, projArgs, sqlLimit), now); err != nil {
			return err
		}
	}

	if len(tblTerm) >= minSubstringSearchLen {
		qSub := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			       FROM table_cache
			      WHERE dataset_lower = ?
			        AND instr(table_lower, ?) > 1
			        AND +fetched_at >= ?` + projClause + `
			      LIMIT ?`

		return s.scanPlainTableHits(ctx, db, acc, qSub, appendSQLArgs([]any{dsLower, tblTerm, cutoff}, projArgs, sqlLimit), now)
	}

	return nil
}

func (s *Store) queryTableCache3Seg(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	projLower, dsLower, tblTerm string,
	cutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	if isTempDataset(dsLower) {
		return nil
	}

	if tblTerm == "" {
		return s.scanPlainTableHits(
			ctx, db, acc,
			`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			   FROM table_cache
			  WHERE project_lower = ? AND dataset_lower = ?
			    AND +fetched_at >= ?
			  ORDER BY table_lower ASC
			  LIMIT ?`,
			[]any{projLower, dsLower, cutoff, sqlLimit},
			now,
		)
	}

	upper, hasUpper := prefixUpperBound(tblTerm)
	if hasUpper {
		if err := s.scanPlainTableHits(
			ctx, db, acc,
			`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			   FROM table_cache
			  WHERE project_lower = ? AND dataset_lower = ?
			    AND table_lower >= ? AND table_lower < ?
			    AND +fetched_at >= ?
			  ORDER BY table_lower ASC
			  LIMIT ?`,
			[]any{projLower, dsLower, tblTerm, upper, cutoff, sqlLimit},
			now,
		); err != nil {
			return err
		}
	}

	if len(tblTerm) >= minSubstringSearchLen {
		return s.scanPlainTableHits(
			ctx, db, acc,
			`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			   FROM table_cache
			  WHERE project_lower = ? AND dataset_lower = ?
			    AND instr(table_lower, ?) > 1
			    AND +fetched_at >= ?
			  LIMIT ?`,
			[]any{projLower, dsLower, tblTerm, cutoff, sqlLimit},
			now,
		)
	}

	return nil
}

func (s *Store) queryDiskTables2Seg(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	dsLower, tblTerm string,
	filter searchFilter,
	projClause string,
	projArgs []any,
	cutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	if isTempDataset(dsLower) {
		return nil
	}

	if filter.collapseShards {
		return s.queryDiskTables2SegCollapsed(ctx, db, acc, dsLower, tblTerm, filter, projClause, projArgs, cutoff, sqlLimit, now)
	}

	return s.queryDiskTables2SegFlat(ctx, db, acc, dsLower, tblTerm, projClause, projArgs, cutoff, sqlLimit, now)
}

func (s *Store) queryDiskTables2SegCollapsed(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	dsLower, tblTerm string,
	filter searchFilter,
	projClause string,
	projArgs []any,
	cutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	if tblTerm == "" {
		q := `SELECT project, dataset, shard_base_lower, MAX(table_name), MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
			    FROM table_list_entry_cache
			   WHERE dataset_lower = ?
			     AND +fetched_at >= ?` + projClause + `
			   GROUP BY project_lower, dataset_lower, shard_base_lower,
			            CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
			   LIMIT ?`

		return s.scanShardGroupHits(ctx, db, acc, filter, q, appendSQLArgs([]any{dsLower, cutoff}, projArgs, sqlLimit), now)
	}

	upper, hasUpper := prefixUpperBound(tblTerm)
	if hasUpper {
		q := `SELECT project, dataset, shard_base_lower, MAX(table_name), MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
			    FROM table_list_entry_cache
			   WHERE dataset_lower = ?
			     AND table_lower >= ? AND table_lower < ?
			     AND (shard_base_lower = '' OR (shard_base_lower >= ? AND shard_base_lower < ?))
			     AND +fetched_at >= ?` + projClause + `
			   GROUP BY project_lower, dataset_lower, shard_base_lower,
			            CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
			   LIMIT ?`
		if err := s.scanShardGroupHits(ctx, db, acc, filter, q, appendSQLArgs([]any{dsLower, tblTerm, upper, tblTerm, upper, cutoff}, projArgs, sqlLimit), now); err != nil {
			return err
		}
	}

	if len(tblTerm) >= minSubstringSearchLen {
		qSub := `SELECT project, dataset, shard_base_lower, MAX(table_name), MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
			       FROM table_list_entry_cache
			      WHERE dataset_lower = ?
			        AND instr(CASE WHEN shard_base_lower != '' THEN shard_base_lower ELSE table_lower END, ?) > 1
			        AND +fetched_at >= ?` + projClause + `
			      GROUP BY project_lower, dataset_lower, shard_base_lower,
			               CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
			      LIMIT ?`

		return s.scanShardGroupHits(ctx, db, acc, filter, qSub, appendSQLArgs([]any{dsLower, tblTerm, cutoff}, projArgs, sqlLimit), now)
	}

	return nil
}

func (s *Store) queryDiskTables2SegFlat(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	dsLower, tblTerm, projClause string,
	projArgs []any,
	cutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	if tblTerm == "" {
		q := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			    FROM table_list_entry_cache
			   WHERE dataset_lower = ?
			     AND +fetched_at >= ?` + projClause + `
			   ORDER BY table_lower ASC
			   LIMIT ?`

		return s.scanPlainTableHits(ctx, db, acc, q, appendSQLArgs([]any{dsLower, cutoff}, projArgs, sqlLimit), now)
	}

	upper, hasUpper := prefixUpperBound(tblTerm)
	if hasUpper {
		q := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			    FROM table_list_entry_cache
			   WHERE dataset_lower = ?
			     AND table_lower >= ? AND table_lower < ?
			     AND +fetched_at >= ?` + projClause + `
			   ORDER BY table_lower ASC
			   LIMIT ?`
		if err := s.scanPlainTableHits(ctx, db, acc, q, appendSQLArgs([]any{dsLower, tblTerm, upper, cutoff}, projArgs, sqlLimit), now); err != nil {
			return err
		}
	}

	if len(tblTerm) >= minSubstringSearchLen {
		qSub := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			       FROM table_list_entry_cache
			      WHERE dataset_lower = ?
			        AND instr(table_lower, ?) > 1
			        AND +fetched_at >= ?` + projClause + `
			      LIMIT ?`

		return s.scanPlainTableHits(ctx, db, acc, qSub, appendSQLArgs([]any{dsLower, tblTerm, cutoff}, projArgs, sqlLimit), now)
	}

	return nil
}

func (s *Store) queryDiskTables3Seg(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	projLower, dsLower, tblTerm string,
	filter searchFilter,
	cutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	if isTempDataset(dsLower) {
		return nil
	}

	if filter.collapseShards {
		return s.queryDiskTables3SegCollapsed(ctx, db, acc, projLower, dsLower, tblTerm, filter, cutoff, sqlLimit, now)
	}

	return s.queryDiskTables3SegFlat(ctx, db, acc, projLower, dsLower, tblTerm, cutoff, sqlLimit, now)
}

func (s *Store) queryDiskTables3SegCollapsed(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	projLower, dsLower, tblTerm string,
	filter searchFilter,
	cutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	if tblTerm == "" {
		return s.scanShardGroupHits(
			ctx, db, acc, filter,
			`SELECT project, dataset, shard_base_lower, MAX(table_name), MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
			   FROM table_list_entry_cache
			  WHERE project_lower = ? AND dataset_lower = ?
			    AND +fetched_at >= ?
			  GROUP BY project_lower, dataset_lower, shard_base_lower,
			           CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
			  LIMIT ?`,
			[]any{projLower, dsLower, cutoff, sqlLimit},
			now,
		)
	}

	upper, hasUpper := prefixUpperBound(tblTerm)
	if hasUpper {
		if err := s.scanShardGroupHits(
			ctx, db, acc, filter,
			`SELECT project, dataset, shard_base_lower, MAX(table_name), MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
			   FROM table_list_entry_cache
			  WHERE project_lower = ? AND dataset_lower = ?
			    AND table_lower >= ? AND table_lower < ?
			    AND (shard_base_lower = '' OR (shard_base_lower >= ? AND shard_base_lower < ?))
			    AND +fetched_at >= ?
			  GROUP BY project_lower, dataset_lower, shard_base_lower,
			           CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
			  LIMIT ?`,
			[]any{projLower, dsLower, tblTerm, upper, tblTerm, upper, cutoff, sqlLimit},
			now,
		); err != nil {
			return err
		}
	}

	if len(tblTerm) >= minSubstringSearchLen {
		return s.scanShardGroupHits(
			ctx, db, acc, filter,
			`SELECT project, dataset, shard_base_lower, MAX(table_name), MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
			   FROM table_list_entry_cache
			  WHERE project_lower = ? AND dataset_lower = ?
			    AND instr(CASE WHEN shard_base_lower != '' THEN shard_base_lower ELSE table_lower END, ?) > 1
			    AND +fetched_at >= ?
			  GROUP BY project_lower, dataset_lower, shard_base_lower,
			           CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
			  LIMIT ?`,
			[]any{projLower, dsLower, tblTerm, cutoff, sqlLimit},
			now,
		)
	}

	return nil
}

func (s *Store) queryDiskTables3SegFlat(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	projLower, dsLower, tblTerm string,
	cutoff int64,
	sqlLimit int,
	now time.Time,
) error {
	if tblTerm == "" {
		return s.scanPlainTableHits(
			ctx, db, acc,
			`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			   FROM table_list_entry_cache
			  WHERE project_lower = ? AND dataset_lower = ?
			    AND +fetched_at >= ?
			  ORDER BY table_lower ASC
			  LIMIT ?`,
			[]any{projLower, dsLower, cutoff, sqlLimit},
			now,
		)
	}

	upper, hasUpper := prefixUpperBound(tblTerm)
	if hasUpper {
		if err := s.scanPlainTableHits(
			ctx, db, acc,
			`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			   FROM table_list_entry_cache
			  WHERE project_lower = ? AND dataset_lower = ?
			    AND table_lower >= ? AND table_lower < ?
			    AND +fetched_at >= ?
			  ORDER BY table_lower ASC
			  LIMIT ?`,
			[]any{projLower, dsLower, tblTerm, upper, cutoff, sqlLimit},
			now,
		); err != nil {
			return err
		}
	}

	if len(tblTerm) >= minSubstringSearchLen {
		return s.scanPlainTableHits(
			ctx, db, acc,
			`SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			   FROM table_list_entry_cache
			  WHERE project_lower = ? AND dataset_lower = ?
			    AND instr(table_lower, ?) > 1
			    AND +fetched_at >= ?
			  LIMIT ?`,
			[]any{projLower, dsLower, tblTerm, cutoff, sqlLimit},
			now,
		)
	}

	return nil
}

func (s *Store) scanShardGroupHits(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	filter searchFilter,
	query string,
	args []any,
	now time.Time,
) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			proj, ds, shardBase, newestTbl, typ, friendly string
			count                                         int
			fetchedAt                                     int64
		)
		if scanErr := rows.Scan(&proj, &ds, &shardBase, &newestTbl, &typ, &friendly, &count, &fetchedAt); scanErr != nil {
			continue
		}

		if proj == "" || ds == "" || newestTbl == "" || isTempDataset(ds) {
			continue
		}

		tblType := TableType(typ)
		if tblType == "" {
			tblType = TableTypeTable
		}

		stale := acc.isHitStale(proj, ds, time.Unix(0, fetchedAt), now)
		if shardBase != "" && count > 1 && filter.allowsKind(SearchKindShardGroup) && len(newestTbl) > 8 {
			acc.add(SearchHit{
				Kind:         SearchKindShardGroup,
				Project:      proj,
				Dataset:      ds,
				Name:         newestTbl[:len(newestTbl)-8],
				NewestShard:  newestTbl,
				TableType:    tblType,
				FriendlyName: friendly,
				ShardCount:   count,
				Stale:        stale,
				Source:       SearchSourceDiskCache,
			})

			continue
		}

		acc.add(SearchHit{
			Kind:         SearchKindTable,
			Project:      proj,
			Dataset:      ds,
			Name:         newestTbl,
			TableType:    tblType,
			FriendlyName: friendly,
			Stale:        stale,
			Source:       SearchSourceDiskCache,
		})
	}

	return rows.Err()
}

func (s *Store) scanPlainTableHits(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	query string,
	args []any,
	now time.Time,
) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}

		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			proj, ds, tbl, typ, friendly string
			fetchedAt                    int64
		)
		if scanErr := rows.Scan(&proj, &ds, &tbl, &typ, &friendly, &fetchedAt); scanErr != nil {
			continue
		}

		if proj == "" || ds == "" || tbl == "" || isTempDataset(ds) {
			continue
		}

		tblType := TableType(typ)
		if tblType == "" {
			tblType = TableTypeTable
		}

		acc.add(SearchHit{
			Kind:         SearchKindTable,
			Project:      proj,
			Dataset:      ds,
			Name:         tbl,
			TableType:    tblType,
			FriendlyName: friendly,
			Stale:        acc.isHitStale(proj, ds, time.Unix(0, fetchedAt), now),
			Source:       SearchSourceDiskCache,
		})
	}

	return rows.Err()
}
