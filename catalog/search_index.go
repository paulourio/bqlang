package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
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
			Labels:       normalizeLabels(ds.Labels),
			CreationTime: truncTime(ds.CreationTime),
			ModifiedTime: truncTime(ds.ModifiedTime),
		})
	}

	return out
}

// SearchCached searches cached projects, datasets, tables, shard groups,
// routines and models using stale-while-revalidate semantics within RetentionTTL.
// Ordinary name and friendly-name matches take precedence. Remaining slots
// admit ordered abbreviations of 2–64 runes in the final identifier. SQLite
// supplies bounded candidate sets, so broad abbreviations can omit matches.
// SearchCached never waits on the network and returns SearchPhaseLocal.
func (s *Store) SearchCached(req SearchRequest) SearchUpdate {
	if s == nil {
		return SearchUpdate{Phase: SearchPhaseLocal}
	}

	now := s.now()
	cov := s.coverageSnapshot(now)

	parsed := parseSearchQuery(req.Query)
	pred := compileSearchPredicate(req.Predicate)
	if parsed.empty() && pred.empty() {
		return SearchUpdate{
			Phase:     SearchPhaseLocal,
			Coverage:  cov,
			Truncated: pred.truncated,
		}
	}

	limit := req.Limit
	if limit <= 0 {
		limit = defaultSearchCachedLimit
	}
	capLimit := min(limit, maxSearchCachedTablesLimit)

	filter := buildSearchFilter(req, parsed, pred, s.opts.DefaultProject)
	if filter.impossible {
		return SearchUpdate{
			Phase:          SearchPhaseLocal,
			SourcesQueried: []SearchSource{SearchSourceMemory},
			Coverage:       cov,
			Truncated:      pred.truncated,
		}
	}

	acc := s.newSearchAccumulator(filter, capLimit)

	sources := []SearchSource{SearchSourceMemory}
	var diskOK, hasObjectLabels bool
	if s.disk != nil && s.disk.canUseSWRIndex() {
		s.mu.RLock()
		s.collectMemorySWRHitsLocked(acc, parsed, filter, capLimit, now)
		s.mu.RUnlock()
		var extra *searchAccumulator
		extra, diskOK, hasObjectLabels = s.collectDiskSWRHits(acc, parsed, filter, capLimit, now)
		if extra != nil {
			s.mu.RLock()
			s.collectMemorySWRHitsLocked(extra, parsed, filter, capLimit, now)
			s.mu.RUnlock()
			acc.mergeFuzzyHits(extra)
		}
	} else {
		s.mu.RLock()
		s.collectMemorySWRHitsLocked(acc, parsed, filter, capLimit, now)
		extra := acc.fuzzyFallback(parsed, capLimit)
		if extra != nil {
			s.collectMemorySWRHitsLocked(extra, parsed, filter, capLimit, now)
		}
		s.mu.RUnlock()
		if extra != nil {
			acc.mergeFuzzyHits(extra)
		}
	}

	var release func()
	acc.timesCheck, release = s.windowTimesCheck(filter.pred.window)
	hits, metas, truncated := acc.finalize(parsed, filter, capLimit)
	release()
	s.populateSearchHitStaleness(hits, metas, now)
	if hasObjectLabels && s.disk != nil {
		s.populateDiskSearchHitLabels(hits)
	}
	hits = s.finishSearchHitTimes(hits, filter.pred.window)

	if diskOK || slices.ContainsFunc(hits, func(h SearchHit) bool { return h.Source == SearchSourceDiskCache }) {
		sources = append(sources, SearchSourceDiskCache)
	}

	return SearchUpdate{
		Phase:          SearchPhaseLocal,
		Hits:           hits,
		SourcesQueried: sources,
		Coverage:       cov,
		Truncated:      truncated,
	}
}

func (s *Store) populateDiskSearchHitLabels(hits []SearchHit) {
	if s.disk == nil || len(hits) == 0 {
		return
	}

	db, release, err := s.disk.acquireDB(false)
	if err != nil {
		return
	}
	hydrateSearchHitLabels(diskReadContext(), db, hits)
	release()
}

// windowTimesCheck returns the accumulator check of a windowed search
// (windowCheck) on a cache.db read connection, and the release of that
// connection. Unwindowed searches get no check.
func (s *Store) windowTimesCheck(w compiledTimeWindow) (check func([]SearchHit) []bool, release func()) {
	release = func() {}
	if !w.set {
		return nil, release
	}

	if s.disk != nil {
		if db, rel, err := s.disk.acquireDB(false); err == nil {
			return windowCheck(diskReadContext(), db, w), rel
		}
	}

	return windowCheck(diskReadContext(), nil, w), release
}

// finishSearchHitTimes completes hit times from cache.db (finishHitTimes):
// hydration for windowed searches, base tables' times for views, and the
// final window check. Unwindowed searches without view hits read nothing.
func (s *Store) finishSearchHitTimes(hits []SearchHit, w compiledTimeWindow) []SearchHit {
	hasView := slices.ContainsFunc(hits, func(h SearchHit) bool { return h.TableType == TableTypeView })
	if len(hits) == 0 || w.set || !hasView || s.disk == nil {
		return hits
	}

	db, release, err := s.disk.acquireDB(false)
	if err != nil {
		return hits
	}
	defer release()

	return viewHitTimes(diskReadContext(), db, hits, w)
}

func (c *diskCache) canUseSWRIndex() bool {
	return c.policy.maxTTL() > 0 || c.effectiveRetentionTTL() > 0
}

// populateSearchHitStaleness evaluates Stale only for the <= capLimit hits
// returned by SearchCached, reusing a warm verified scheduleSnapshot when
// available or fetching only the distinct returned datasets by primary key so
// cold searches never load 70k rows or spike heap (P1-1).
func (s *Store) populateSearchHitStaleness(hits []SearchHit, metas []searchHitMeta, now time.Time) {
	if len(hits) == 0 {
		return
	}

	cfg := s.currentIndexConfig()
	needDatasetKeys := s.collectStaleDatasetKeys(hits, metas)

	var snap scheduleSnapshot
	if len(needDatasetKeys) > 0 && s.disk != nil {
		if warm, ok := s.disk.tryGetFreshScheduleSnapshot(now); ok {
			snap = warm
		} else {
			snap = s.disk.queryDatasetScheduleBatch(needDatasetKeys)
		}
	}

	for i := range hits {
		hits[i].Stale = s.isSearchHitStale(cfg, hits[i].Project, hits[i].Dataset, metas[i], snap, now)
	}
}

func (s *Store) collectStaleDatasetKeys(hits []SearchHit, metas []searchHitMeta) []datasetUsageKey {
	var (
		keys []datasetUsageKey
		seen map[datasetUsageKey]struct{}
	)

	for i := range hits {
		m := metas[i]
		if m.isStatic || m.fetchedAt.IsZero() || hits[i].Project == "" || hits[i].Dataset == "" {
			continue
		}

		if s.isStaleFetch(m.fetchedAt) || s.policy.ttlForProject(hits[i].Project) <= 0 {
			continue
		}

		key := datasetUsageKey{
			projectLower: strings.ToLower(strings.TrimSpace(hits[i].Project)),
			datasetLower: strings.ToLower(strings.TrimSpace(hits[i].Dataset)),
		}
		if key.projectLower == "" || key.datasetLower == "" {
			continue
		}

		if seen == nil {
			seen = make(map[datasetUsageKey]struct{}, min(len(hits), 32))
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}

	return keys
}

func (s *Store) isSearchHitStale(
	cfg IndexConfig,
	project, dataset string,
	meta searchHitMeta,
	snap scheduleSnapshot,
	now time.Time,
) bool {
	if meta.isStatic || meta.fetchedAt.IsZero() {
		return false
	}

	if s.isStaleFetch(meta.fetchedAt) {
		return true
	}

	policyTTL := s.policy.ttlForProject(project)
	if policyTTL <= 0 {
		return false
	}

	var ttl time.Duration
	switch {
	case project != "" && dataset != "":
		projLower := strings.ToLower(strings.TrimSpace(project))
		dsLower := strings.ToLower(strings.TrimSpace(dataset))
		mv := snap.lookupDatasetMeta(datasetUsageKey{projectLower: projLower, datasetLower: dsLower})
		ttl = s.effectiveDatasetTTLWithSnapshot(cfg, project, dataset, snap, mv.newestTableNS, mv.unchangedStreak, now)
	case project != "":
		warmTTL := cfg.WarmRefreshTTL
		if warmTTL <= 0 {
			warmTTL = defaultWarmRefreshTTL
		}
		ttl = max(warmTTL, policyTTL)
	default:
		ttl = policyTTL
	}

	return ttl > 0 && now.Sub(meta.fetchedAt) > ttl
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
	hasKindFilter    bool
	impossible       bool
	allowedProjects  map[string]struct{}
	priorityProjects map[string]struct{}
	priorityDatasets map[datasetUsageKey]struct{}
	collapseShards   bool
	pred             compiledSearchPredicate
}

func buildSearchFilter(req SearchRequest, parsed parsedSearchQuery, pred compiledSearchPredicate, defaultProject string) searchFilter {
	f := searchFilter{
		allowedProjects:  lowerStringSet(req.Projects),
		priorityProjects: lowerStringSet(req.PriorityProjects),
		priorityDatasets: lowerDatasetSet(req.PriorityDatasets),
		pred:             pred,
	}

	if len(req.Kinds) > 0 {
		f.hasKindFilter = true
		f.allowedKinds = make(map[SearchObjectKind]struct{}, len(req.Kinds))
		for _, k := range req.Kinds {
			f.allowedKinds[k] = struct{}{}
		}
	}

	if len(pred.leaf.must) > 0 {
		f = f.withRestrictedKinds(SearchKindsLeaf()...)
	} else if len(pred.dataset.must) > 0 {
		f = f.withRestrictedKinds(SearchKindDataset, SearchKindTable, SearchKindShardGroup, SearchKindRoutine, SearchKindModel)
	}
	if pred.hasPosLabel {
		f = f.withRestrictedKinds(SearchKindDataset, SearchKindTable, SearchKindShardGroup)
	}
	if pred.window.set {
		// Projects have no times.
		f = f.withRestrictedKinds(SearchKindDataset, SearchKindTable, SearchKindShardGroup, SearchKindRoutine, SearchKindModel)
		if pred.window.inverted() {
			f.impossible = true
		}
	}

	parsedCollapse := parsed.empty() || parsed.collapseShards
	f.collapseShards = !req.DisableShardCollapse && parsedCollapse && pred.collapseShards && f.allowsKind(SearchKindShardGroup)

	if dp := strings.ToLower(strings.TrimSpace(defaultProject)); dp != "" {
		if f.priorityProjects == nil {
			f.priorityProjects = make(map[string]struct{}, 1)
		}
		f.priorityProjects[dp] = struct{}{}
	}

	return f
}

func (f searchFilter) withRestrictedKinds(allowed ...SearchObjectKind) searchFilter {
	if f.impossible {
		return f
	}
	if !f.hasKindFilter {
		f.hasKindFilter = true
		f.allowedKinds = make(map[SearchObjectKind]struct{}, len(allowed))
		for _, k := range allowed {
			f.allowedKinds[k] = struct{}{}
		}

		return f
	}

	next := make(map[SearchObjectKind]struct{}, len(allowed))
	for _, k := range allowed {
		if _, ok := f.allowedKinds[k]; ok {
			next[k] = struct{}{}
		}
	}
	f.allowedKinds = next
	if len(f.allowedKinds) == 0 {
		f.impossible = true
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

func lowerDatasetSet(refs []DatasetRef) map[datasetUsageKey]struct{} {
	if len(refs) == 0 {
		return nil
	}

	out := make(map[datasetUsageKey]struct{}, len(refs))
	for _, d := range refs {
		lp := strings.ToLower(strings.TrimSpace(d.Project))
		ld := strings.ToLower(strings.TrimSpace(d.Dataset))
		if lp != "" && ld != "" {
			out[datasetUsageKey{projectLower: lp, datasetLower: ld}] = struct{}{}
		}
	}

	return out
}

func (f searchFilter) allowsKind(kind SearchObjectKind) bool {
	if !f.hasKindFilter {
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

func (f searchFilter) allowsProjectLower(projLower string) bool {
	if len(f.allowedProjects) == 0 {
		return true
	}

	_, ok := f.allowedProjects[projLower]

	return ok
}

func (f searchFilter) priorityOf(projLow, dsLow string) int {
	if dsLow != "" && len(f.priorityDatasets) > 0 {
		if _, ok := f.priorityDatasets[datasetUsageKey{projectLower: projLow, datasetLower: dsLow}]; ok {
			return 0
		}
	}

	if len(f.priorityProjects) > 0 {
		if _, ok := f.priorityProjects[projLow]; ok {
			return 1
		}
	}

	return 2
}

func (f searchFilter) hasPriority() bool {
	return len(f.priorityProjects) > 0 || len(f.priorityDatasets) > 0
}

func (f searchFilter) wantsTablesOrShards() bool {
	return f.allowsKind(SearchKindTable) || f.allowsKind(SearchKindShardGroup)
}

func (a *searchAccumulator) hasEnoughTopTierHits(term string, capLimit int) bool {
	if capLimit <= 0 || len(a.hits) < capLimit {
		return false
	}

	requirePriority := a.filter.hasPriority()
	count := 0
	for k, e := range a.hits {
		if !a.filter.allowsKind(e.hit.Kind) {
			continue
		}
		if requirePriority && a.filter.priorityOf(k.project, k.dataset) >= 2 {
			continue
		}
		if k.name == term || strings.HasPrefix(k.name, term) {
			count++
			if count >= capLimit {
				return true
			}
		}
	}

	return false
}

type searchHitKey struct {
	kind    SearchObjectKind
	project string
	dataset string
	name    string
}

type searchHitMeta struct {
	fetchedAt time.Time
	fuzzyTier int16 // zero for ordinary hits
	isStatic  bool
}

func mergeSearchHitMeta(dst, src searchHitMeta) searchHitMeta {
	dst.fuzzyTier = min(dst.fuzzyTier, src.fuzzyTier)
	if src.isStatic {
		dst.isStatic = true
	}

	if src.fetchedAt.After(dst.fetchedAt) {
		dst.fetchedAt = src.fetchedAt
	}

	return dst
}

type searchAccEntry struct {
	hit  SearchHit
	meta searchHitMeta
}

type searchAccumulator struct {
	fuzzy      *fuzzyCandidates
	store      *Store
	filter     searchFilter
	hits       map[searchHitKey]searchAccEntry
	truncated  bool
	reconciled bool
	// timesCheck, set for windowed searches, completes the candidates'
	// times and reports which to keep; finalize applies it before LIMIT.
	timesCheck func(hits []SearchHit) []bool
}

func (s *Store) newSearchAccumulator(filter searchFilter, capLimit int) *searchAccumulator {
	initCap := min(max(capLimit*2, 64), 256)

	return &searchAccumulator{
		store:     s,
		filter:    filter,
		hits:      make(map[searchHitKey]searchAccEntry, initCap),
		truncated: filter.pred.truncated,
	}
}

func (a *searchAccumulator) allowsCandidateHit(hit SearchHit) bool {
	if a.filter.allowsKind(hit.Kind) {
		return true
	}

	// Admit sharded tables when Kinds omits SearchKindTable (e.g.
	// [SearchKindShardGroup]) so reconcileShards can collapse them;
	// uncollapsed singletons are pruned at the end of reconcileShards.
	return a.filter.collapseShards && hit.Kind == SearchKindTable && shardBaseOf(hit.Name, hit.TableType) != ""
}

func (a *searchAccumulator) add(hit SearchHit, meta searchHitMeta) {
	if !a.allowsCandidateHit(hit) {
		return
	}

	projLow := strings.ToLower(hit.Project)
	if projLow != "" && !a.filter.allowsProjectLower(projLow) {
		return
	}

	dsLow := strings.ToLower(hit.Dataset)
	if a.fuzzy != nil && !a.fuzzy.needsShardMerge(hit) {
		a.fuzzy.offer(projLow, dsLow, hit, meta)

		return
	}

	key := searchHitKey{
		kind:    hit.Kind,
		project: projLow,
		dataset: dsLow,
		name:    strings.ToLower(hit.Name),
	}

	a.addWithKey(key, hit, meta)
}

func (a *searchAccumulator) addWithKey(key searchHitKey, hit SearchHit, meta searchHitMeta) {
	if !a.allowsCandidateHit(hit) {
		return
	}

	if key.project != "" && !a.filter.allowsProjectLower(key.project) {
		return
	}

	if a.fuzzy != nil && !a.fuzzy.needsShardMerge(hit) {
		a.fuzzy.offer(key.project, key.dataset, hit, meta)

		return
	}

	a.reconciled = false
	if existing, exists := a.hits[key]; exists {
		a.hits[key] = searchAccEntry{
			hit:  mergeSearchHits(existing.hit, hit),
			meta: mergeSearchHitMeta(existing.meta, meta),
		}

		return
	}

	a.hits[key] = searchAccEntry{hit: hit, meta: meta}
}

func mergeSearchHits(dst, src SearchHit) SearchHit {
	if src.Source == SearchSourceMemory && dst.Source == SearchSourceDiskCache {
		dst, src = src, dst
	}

	dst.FriendlyName = cmp.Or(dst.FriendlyName, src.FriendlyName)
	dst.Location = cmp.Or(dst.Location, src.Location)
	dst.TableType = cmp.Or(dst.TableType, src.TableType)
	dst.RoutineType = cmp.Or(dst.RoutineType, src.RoutineType)
	dst.ModelType = cmp.Or(dst.ModelType, src.ModelType)
	if len(dst.Labels) == 0 && len(src.Labels) > 0 {
		dst.Labels = cloneLabels(src.Labels)
	}
	dst.ShardCount = max(dst.ShardCount, src.ShardCount)
	if dst.NewestShard == src.NewestShard {
		// Same object (or same newest shard) from two sources.
		setHitTimes(&dst, mergeHitTimes(hitTimes(&dst), hitTimes(&src)))
	}
	mergeShardNewest(&dst, src)

	return dst
}

func mergeShardNewest(dst *SearchHit, src SearchHit) {
	if compareShardNameRecency(src.NewestShard, dst.NewestShard) <= 0 {
		return
	}
	dst.NewestShard = src.NewestShard
	dst.CreationTime, dst.ModifiedTime = src.CreationTime, src.ModifiedTime
	if len(src.Labels) > 0 {
		dst.Labels = cloneLabels(src.Labels)
	}
	if dst.Kind == SearchKindShardGroup {
		if base := shardBaseOf(src.NewestShard, dst.TableType); base != "" {
			dst.Name = base
		}
	}
}

type shardBucketKey struct {
	project string
	dataset string
	base    string
}

func (a *searchAccumulator) reconcileShards(filter searchFilter) {
	if a.reconciled {
		return
	}
	a.reconciled = true
	if !filter.collapseShards {
		return
	}

	buckets := make(map[shardBucketKey][]searchHitKey)
	for k, e := range a.hits {
		if e.hit.Kind != SearchKindTable {
			continue
		}

		base := shardBaseOf(e.hit.Name, e.hit.TableType)
		if base == "" {
			continue
		}

		bk := shardBucketKey{project: k.project, dataset: k.dataset, base: strings.ToLower(base)}
		if a.mergeRawShardIntoExistingGroup(k, e, bk) {
			continue
		}

		buckets[bk] = append(buckets[bk], k)
	}

	for bk, keys := range buckets {
		if len(keys) >= 2 {
			a.collapseRawShardBucket(bk, keys)
		}
	}

	if !filter.allowsKind(SearchKindTable) {
		for k, e := range a.hits {
			if e.hit.Kind == SearchKindTable {
				delete(a.hits, k)
			}
		}
	}
}

func (a *searchAccumulator) mergeRawShardIntoExistingGroup(k searchHitKey, e searchAccEntry, bk shardBucketKey) bool {
	gKey := searchHitKey{kind: SearchKindShardGroup, project: bk.project, dataset: bk.dataset, name: bk.base}
	grp, exists := a.hits[gKey]
	if !exists {
		return false
	}

	switch recency := compareShardNameRecency(e.hit.Name, grp.hit.NewestShard); {
	case recency > 0:
		grp.hit.NewestShard = e.hit.Name
		grp.hit.CreationTime, grp.hit.ModifiedTime = e.hit.CreationTime, e.hit.ModifiedTime
		if len(e.hit.Labels) > 0 {
			grp.hit.Labels = cloneLabels(e.hit.Labels)
		}
		if base := shardBaseOf(e.hit.Name, e.hit.TableType); base != "" {
			grp.hit.Name = base
		}
	default:
		if recency == 0 {
			setHitTimes(&grp.hit, mergeHitTimes(hitTimes(&grp.hit), hitTimes(&e.hit)))
		}
		if len(grp.hit.Labels) == 0 && len(e.hit.Labels) > 0 {
			grp.hit.Labels = cloneLabels(e.hit.Labels)
		}
	}
	if e.hit.Source == SearchSourceMemory {
		grp.hit.Source = SearchSourceMemory
	}
	if grp.hit.FriendlyName == "" && e.hit.FriendlyName != "" {
		grp.hit.FriendlyName = e.hit.FriendlyName
	}
	grp.meta = mergeSearchHitMeta(grp.meta, e.meta)
	a.hits[gKey] = grp
	delete(a.hits, k)

	return true
}

func (a *searchAccumulator) collapseRawShardBucket(bk shardBucketKey, keys []searchHitKey) {
	slices.SortFunc(keys, func(x, y searchHitKey) int {
		return cmp.Compare(x.name, y.name)
	})

	var merged searchAccEntry
	for i, k := range keys {
		e := a.hits[k]
		delete(a.hits, k)
		if i == 0 {
			merged = searchAccEntry{
				hit: SearchHit{
					Kind:         SearchKindShardGroup,
					Project:      e.hit.Project,
					Dataset:      e.hit.Dataset,
					Name:         shardBaseOf(e.hit.Name, e.hit.TableType),
					NewestShard:  e.hit.Name,
					TableType:    TableTypeTable,
					FriendlyName: e.hit.FriendlyName,
					Labels:       cloneLabels(e.hit.Labels),
					ShardCount:   1,
					Source:       e.hit.Source,
					CreationTime: e.hit.CreationTime,
					ModifiedTime: e.hit.ModifiedTime,
				},
				meta: e.meta,
			}

			continue
		}

		merged.hit.ShardCount++
		if compareShardNameRecency(e.hit.Name, merged.hit.NewestShard) > 0 {
			merged.hit.NewestShard = e.hit.Name
			merged.hit.CreationTime, merged.hit.ModifiedTime = e.hit.CreationTime, e.hit.ModifiedTime
			if len(e.hit.Labels) > 0 {
				merged.hit.Labels = cloneLabels(e.hit.Labels)
			}
			if base := shardBaseOf(e.hit.Name, e.hit.TableType); base != "" {
				merged.hit.Name = base
			}
		} else if len(merged.hit.Labels) == 0 && len(e.hit.Labels) > 0 {
			merged.hit.Labels = cloneLabels(e.hit.Labels)
		}
		if e.hit.Source == SearchSourceMemory {
			merged.hit.Source = SearchSourceMemory
		}
		if merged.hit.FriendlyName == "" && e.hit.FriendlyName != "" {
			merged.hit.FriendlyName = e.hit.FriendlyName
		}
		merged.meta = mergeSearchHitMeta(merged.meta, e.meta)
	}

	a.hits[searchHitKey{kind: SearchKindShardGroup, project: bk.project, dataset: bk.dataset, name: bk.base}] = merged
}

func (a *searchAccumulator) finalize(parsed parsedSearchQuery, filter searchFilter, capLimit int) ([]SearchHit, []searchHitMeta, bool) {
	a.reconcileShards(filter)
	a.applyTimesCheck()
	if len(a.hits) == 0 {
		return nil, nil, a.truncated
	}

	// Only move ranking fields and keys during the sort. Fetch the full
	// hit and its metadata together after applying the result limit.
	type rankedHit struct {
		key      searchHitKey
		name     string
		tier     int
		priority int // 0 = priority dataset, 1 = priority project, 2 = normal
		kindOrd  int
	}

	term := parsed.lastSegment()
	usePredRank := term == "" && !filter.pred.empty()
	var underTerm, dashTerm string
	if term != "" {
		underTerm = "_" + term
		dashTerm = "-" + term
	}

	items := make([]rankedHit, 0, len(a.hits))
	for k, e := range a.hits {
		items = append(items, rankedHit{
			key:      k,
			name:     e.hit.Name,
			tier:     computeHitRankTier(e, k.name, term, underTerm, dashTerm, usePredRank, filter.pred),
			priority: filter.priorityOf(k.project, k.dataset),
			kindOrd:  searchKindOrder(e.hit.Kind),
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

		if c := strings.Compare(x.key.name, y.key.name); c != 0 {
			return c
		}

		if c := strings.Compare(x.key.project, y.key.project); c != 0 {
			return c
		}

		if c := strings.Compare(x.key.dataset, y.key.dataset); c != 0 {
			return c
		}

		return strings.Compare(x.name, y.name)
	})

	truncated := a.truncated || len(items) > capLimit
	n := min(capLimit, len(items))
	out := make([]SearchHit, n)
	metas := make([]searchHitMeta, n)
	for i := range n {
		e := a.hits[items[i].key]
		out[i] = e.hit
		out[i].Labels = cloneLabels(e.hit.Labels)
		metas[i] = e.meta
	}

	return out, metas, truncated
}

// applyTimesCheck runs timesCheck over every candidate, keeps the completed
// times of those it keeps and drops the others.
func (a *searchAccumulator) applyTimesCheck() {
	if a.timesCheck == nil || len(a.hits) == 0 {
		return
	}

	keys := make([]searchHitKey, 0, len(a.hits))
	hits := make([]SearchHit, 0, len(a.hits))
	for k, e := range a.hits {
		keys = append(keys, k)
		hits = append(hits, e.hit)
	}

	keep := a.timesCheck(hits)
	for i, k := range keys {
		if !keep[i] {
			delete(a.hits, k)

			continue
		}

		e := a.hits[k]
		e.hit.CreationTime, e.hit.ModifiedTime = hits[i].CreationTime, hits[i].ModifiedTime
		a.hits[k] = e
	}
}

func computeHitRankTier(e searchAccEntry, nameLow, term, underTerm, dashTerm string, usePredRank bool, pred compiledSearchPredicate) int {
	if e.meta.fuzzyTier != 0 {
		return int(e.meta.fuzzyTier)
	}
	if usePredRank {
		return pred.rankTierForHit(e.hit.Kind, nameLow)
	}

	return searchHitRankLower(nameLow, term, underTerm, dashTerm)
}

func searchHitRankLower(nameLower, term, underTerm, dashTerm string) int {
	if term == "" {
		return 1
	}

	if nameLower == term {
		return 0
	}

	if strings.HasPrefix(nameLower, term) {
		return 1
	}

	if strings.Contains(nameLower, underTerm) || strings.Contains(nameLower, dashTerm) {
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

	if hasPrefixFoldLower(name, term) {
		return true
	}

	if !allowSubstring {
		return false
	}

	if containsFoldLower(name, term) {
		return true
	}

	return friendlyName != "" && containsFoldLower(friendlyName, term)
}

func (s *Store) collectMemorySWRHitsLocked(acc *searchAccumulator, parsed parsedSearchQuery, filter searchFilter, capLimit int, now time.Time) {
	if len(parsed.segments) <= 1 && filter.allowsKind(SearchKindProject) {
		var projTerm string
		if len(parsed.segments) == 1 {
			projTerm = parsed.segments[0]
		}
		s.collectMemoryProjectHitsLocked(acc, projTerm)
	}

	if len(parsed.segments) <= 2 && filter.allowsKind(SearchKindDataset) {
		s.collectMemoryDatasetHitsLocked(acc, parsed)
	}

	if filter.wantsTablesOrShards() {
		s.collectMemoryTableHitsLocked(acc, parsed, filter, capLimit)
	}

	if filter.allowsKind(SearchKindRoutine) {
		s.collectMemoryRoutineHitsLocked(acc, parsed, now)
	}

	if filter.allowsKind(SearchKindModel) {
		s.collectMemoryModelHitsLocked(acc, parsed, now)
	}

	s.collectMemoryObjectListsLocked(acc, parsed, now)
}

func (s *Store) collectMemoryProjectHitsLocked(acc *searchAccumulator, term string) {
	pred := acc.filter.pred
	hasPred := !pred.empty()
	allowSub := len(term) >= minSubstringSearchLen
	matchProject := func(id, friendly string) bool {
		if acc.fuzzy != nil {
			if !acc.fuzzy.matcher.matches(id) {
				return false
			}

			return !hasPred || pred.matchesProject(id, friendly, true)
		}
		if term != "" && !matchesSearchTerm(id, friendly, term, allowSub) {
			return false
		}

		return !hasPred || pred.matchesProject(id, friendly, false)
	}

	for _, entry := range s.projects {
		if matchProject(entry.summary.ID, entry.summary.FriendlyName) {
			acc.add(SearchHit{
				Kind:         SearchKindProject,
				Project:      entry.summary.ID,
				Name:         entry.summary.ID,
				FriendlyName: entry.summary.FriendlyName,
				Source:       SearchSourceMemory,
			}, searchHitMeta{fetchedAt: entry.loadedAt})
		}
	}

	if dp := strings.TrimSpace(s.opts.DefaultProject); dp != "" {
		if _, exists := s.projects[strings.ToLower(dp)]; !exists && matchProject(dp, "") {
			acc.add(SearchHit{
				Kind:    SearchKindProject,
				Project: dp,
				Name:    dp,
				Source:  SearchSourceMemory,
			}, searchHitMeta{isStatic: true})
		}
	}
}

func (s *Store) collectMemoryDatasetHitsLocked(acc *searchAccumulator, parsed parsedSearchQuery) {
	var projFilter, dsTerm string
	switch len(parsed.segments) {
	case 1:
		dsTerm = parsed.segments[0]
	case 2:
		projFilter = parsed.segments[0]
		dsTerm = parsed.segments[1]
	}
	allowSub := len(dsTerm) >= minSubstringSearchLen

	for projLower, entry := range s.datasetLists {
		if projFilter != "" && projLower != projFilter {
			continue
		}

		if !acc.filter.allowsProjectLower(projLower) {
			continue
		}

		s.collectDatasetEntryHits(acc, projLower, entry, dsTerm, allowSub)
	}
}

func matchMemoryDataset(
	acc *searchAccumulator, proj, ds, friendly string, labels map[string]string, times objectTimes, dsTerm string, allowSub bool,
) bool {
	pred := acc.filter.pred
	hasPred := !pred.empty()
	if acc.fuzzy != nil {
		return acc.fuzzy.matcher.matches(ds) && (!hasPred || pred.matchesDataset(proj, ds, friendly, labels, times, true))
	}
	if dsTerm != "" && !matchesSearchTerm(ds, friendly, dsTerm, allowSub) {
		return false
	}

	return !hasPred || pred.matchesDataset(proj, ds, friendly, labels, times, false)
}

func (s *Store) collectDatasetEntryHits(
	acc *searchAccumulator,
	projLower string,
	entry datasetListCacheEntry,
	dsTerm string,
	allowSub bool,
) {
	meta := searchHitMeta{fetchedAt: entry.loadedAt}
	if len(entry.summaries) > 0 {
		for _, ds := range entry.summaries {
			times := timesOf(ds.CreationTime, ds.ModifiedTime)
			if isTempDataset(ds.Ref.Dataset) ||
				!matchMemoryDataset(acc, ds.Ref.Project, ds.Ref.Dataset, ds.FriendlyName, ds.Labels, times, dsTerm, allowSub) {
				continue
			}

			acc.add(SearchHit{
				Kind:         SearchKindDataset,
				Project:      ds.Ref.Project,
				Dataset:      ds.Ref.Dataset,
				Name:         ds.Ref.Dataset,
				FriendlyName: ds.FriendlyName,
				Location:     ds.Location,
				Labels:       cloneLabels(ds.Labels),
				Source:       SearchSourceMemory,
				CreationTime: ds.CreationTime,
				ModifiedTime: ds.ModifiedTime,
			}, meta)
		}

		return
	}

	if s.disk != nil && s.disk.canUseSWRIndex() && datasetNamesLackMetadataForPredicate(acc.filter.pred) {
		// entry.datasets has only bare dataset IDs (hydrated from dataset_list_cache)
		// without friendly names or labels; defer to disk's authoritative
		// dataset_list_entry_cache + object_label_cache so negated filters never leak.
		return
	}

	for _, ds := range entry.datasets {
		if isTempDataset(ds) || !matchMemoryDataset(acc, projLower, ds, "", nil, objectTimes{}, dsTerm, allowSub) {
			continue
		}

		acc.add(SearchHit{
			Kind:    SearchKindDataset,
			Project: projLower,
			Dataset: ds,
			Name:    ds,
			Source:  SearchSourceMemory,
		}, meta)
	}
}

func datasetNamesLackMetadataForPredicate(pred compiledSearchPredicate) bool {
	if pred.empty() {
		return false
	}

	return len(pred.labels) > 0 || len(pred.dataset.mustNot) > 0 || len(pred.any.mustNot) > 0 || pred.window.set
}

func (s *Store) matchesMemoryLeafObject(
	acc *searchAccumulator,
	ref TableRef,
	fetchedAt time.Time,
	isStatic bool,
	projFilter, dsFilter, term string,
	allowSub bool,
	now time.Time,
) bool {
	if ref.Table == "" || isTempDataset(ref.Dataset) {
		return false
	}
	if !isStatic && s.objectListFieldsExpiredLocked(ref.Project, fetchedAt, now) {
		return false
	}
	if projFilter != "" && !strings.EqualFold(ref.Project, projFilter) {
		return false
	}
	if dsFilter != "" && !strings.EqualFold(ref.Dataset, dsFilter) {
		return false
	}

	pred := acc.filter.pred
	hasPred := !pred.empty()
	if acc.fuzzy != nil {
		// Routines and models fetched with .get carry no times here; the
		// same object seeded through PutRoutineList or PutModelList does.
		return acc.fuzzy.matcher.matches(ref.Table) && (!hasPred || pred.matchesLeaf(ref.Project, ref.Dataset, ref.Table, "", nil, objectTimes{}, true))
	}
	if term != "" && !matchesSearchTerm(ref.Table, "", term, allowSub) {
		return false
	}

	return !hasPred || pred.matchesLeaf(ref.Project, ref.Dataset, ref.Table, "", nil, objectTimes{}, false)
}

func (s *Store) collectMemoryRoutineHitsLocked(acc *searchAccumulator, parsed parsedSearchQuery, now time.Time) {
	projFilter, dsFilter, term := qualifiedFilters(parsed)
	allowSub := len(term) >= minSubstringSearchLen

	for _, entry := range s.routines.entries {
		if entry.meta == nil || !s.matchesMemoryLeafObject(acc, entry.meta.Ref, entry.fetchedAt, entry.static, projFilter, dsFilter, term, allowSub, now) {
			continue
		}

		ref := entry.meta.Ref
		acc.add(SearchHit{
			Kind:        SearchKindRoutine,
			Project:     ref.Project,
			Dataset:     ref.Dataset,
			Name:        ref.Table,
			RoutineType: entry.meta.RoutineType,
			Source:      SearchSourceMemory,
		}, searchHitMeta{fetchedAt: entry.fetchedAt, isStatic: entry.static})
	}
}

func (s *Store) collectMemoryModelHitsLocked(acc *searchAccumulator, parsed parsedSearchQuery, now time.Time) {
	projFilter, dsFilter, term := qualifiedFilters(parsed)
	allowSub := len(term) >= minSubstringSearchLen

	for _, entry := range s.models.entries {
		if entry.meta == nil || !s.matchesMemoryLeafObject(acc, entry.meta.Ref, entry.fetchedAt, entry.static, projFilter, dsFilter, term, allowSub, now) {
			continue
		}

		ref := entry.meta.Ref
		acc.add(SearchHit{
			Kind:      SearchKindModel,
			Project:   ref.Project,
			Dataset:   ref.Dataset,
			Name:      ref.Table,
			ModelType: entry.meta.ModelType,
			Source:    SearchSourceMemory,
		}, searchHitMeta{fetchedAt: entry.fetchedAt, isStatic: entry.static})
	}
}

func qualifiedFilters(parsed parsedSearchQuery) (projFilter, dsFilter, term string) {
	switch len(parsed.segments) {
	case 0:
		return "", "", ""
	case 1:
		return "", "", parsed.segments[0]
	case 2:
		return "", parsed.segments[0], parsed.segments[1]
	default:
		return parsed.segments[0], parsed.segments[1], parsed.segments[2]
	}
}

func projectFilterSQL(filter searchFilter, preventIndex bool) (string, []any) {
	return projectFilterSQLCol(filter, "project_lower", preventIndex)
}

func projectFilterSQLCol(filter searchFilter, col string, preventIndex bool) (string, []any) {
	n := len(filter.allowedProjects)
	if n == 0 {
		return "", nil
	}

	if preventIndex {
		col = "+" + col
	}

	projs := make([]string, 0, n)
	for p := range filter.allowedProjects {
		projs = append(projs, p)
	}
	slices.Sort(projs)

	if n > maxSQLProjectInFilter {
		encoded, err := json.Marshal(projs)
		if err != nil {
			return "", nil
		}

		return ` AND ` + col + ` IN (SELECT value FROM json_each(?))`, []any{string(encoded)}
	}

	args := make([]any, len(projs))
	for i, p := range projs {
		args[i] = p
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
) (*searchAccumulator, bool, bool) {
	indexTTL := s.disk.effectiveRetentionTTL()
	retention := max(s.disk.policy.maxTTL(), indexTTL)
	if retention <= 0 {
		return acc.fuzzyFallback(parsed, capLimit), false, false
	}
	db, release, err := s.disk.acquireDB(false)
	if err != nil {
		return acc.fuzzyFallback(parsed, capLimit), false, false
	}
	extra, hasObjectLabels, queryErr := s.collectSearchSnapshot(diskReadContext(), db, acc, parsed, filter, capLimit, now, retention, indexTTL)
	release()
	if queryErr != nil {
		s.disk.resetIfCorrupt(db, queryErr)

		return acc.fuzzyFallback(parsed, capLimit), false, false
	}

	return extra, true, hasObjectLabels
}

// collectSearchSnapshot runs both name passes on the caller's database handle.
func (s *Store) collectSearchSnapshot(
	ctx context.Context,
	db *sql.DB,
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	filter searchFilter,
	capLimit int,
	now time.Time,
	retention, indexTTL time.Duration,
) (*searchAccumulator, bool, error) {
	var (
		extra           *searchAccumulator
		hasObjectLabels bool
	)
	queryErr := withSearchSnapshot(ctx, db, func(conn *sql.Conn) error {
		hasTableCache := false
		hasObjectLists := false
		if filter.allowsKind(SearchKindRoutine) || filter.allowsKind(SearchKindModel) {
			// A table-only index is common. Check object_list_cache once per
			// snapshot so both ordinary and fuzzy passes skip empty joins.
			if err := conn.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM object_list_cache)").Scan(&hasObjectLists); err != nil {
				return err
			}
		}

		if err := conn.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM object_label_cache)").Scan(&hasObjectLabels); err != nil {
			return err
		}

		cutoff := now.Add(-retention).UnixNano()
		if filter.pred.empty() {
			if err := s.queryOrdinaryCatalog(ctx, conn, acc, parsed, filter, cutoff, capLimit, now, indexTTL, &hasTableCache, hasObjectLists); err != nil {
				return err
			}
			extra = acc.fuzzyFallback(parsed, capLimit)
			if extra == nil {
				return nil
			}

			return s.queryFuzzyCatalog(ctx, conn, extra, parsed, cutoff, now, indexTTL, hasTableCache, hasObjectLists)
		}

		if err := s.queryPredicateCatalog(ctx, conn, acc, parsed, filter, cutoff, capLimit, now, indexTTL, &hasTableCache, hasObjectLists, hasObjectLabels); err != nil {
			return err
		}
		extra = acc.fuzzyFallback(parsed, capLimit)
		if extra == nil {
			return nil
		}

		return s.queryFuzzyPredicateCatalog(ctx, conn, extra, cutoff, now, indexTTL, hasTableCache, hasObjectLists, hasObjectLabels)
	})

	return extra, hasObjectLabels, queryErr
}

// Pin both passes to one WAL snapshot. BEGIN on the reserved connection avoids
// the per-transaction goroutine database/sql starts for cancellation.
func withSearchSnapshot(ctx context.Context, db *sql.DB, search func(*sql.Conn) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err = conn.ExecContext(ctx, "BEGIN"); err != nil {
		return err
	}
	defer func() {
		if _, rollbackErr := conn.ExecContext(diskReadContext(), "ROLLBACK"); rollbackErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()

	return search(conn)
}

func (s *Store) queryOrdinaryCatalog(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	filter searchFilter,
	cutoff int64,
	capLimit int,
	now time.Time,
	indexTTL time.Duration,
	hasTableCache *bool,
	hasObjectLists bool,
) error {
	sqlLimit := min(max(capLimit*4, 256), maxDiskSearchRows)
	if len(filter.priorityProjects) == 0 && len(filter.priorityDatasets) == 0 && len(filter.allowedProjects) <= maxSQLProjectInFilter {
		sqlLimit = min(max(capLimit*2, 64), maxDiskSearchRows)
	}
	projClauseIdx, projArgs := projectFilterSQL(filter, false)
	projClauseNoIdx, _ := projectFilterSQL(filter, true)
	retClause, retArgs := s.policy.projectRetentionPredicate("", now, indexTTL, cutoff)

	var queryErr error
	if len(parsed.segments) == 1 && filter.allowsKind(SearchKindProject) {
		queryErr = s.queryDiskProjectsSWR(ctx, db, acc, parsed.segments[0], projClauseIdx, projArgs, retClause, retArgs, sqlLimit)
	}

	if queryErr == nil && len(parsed.segments) <= 2 && filter.allowsKind(SearchKindDataset) {
		queryErr = s.queryDiskDatasetsSWR(ctx, db, acc, parsed, projClauseNoIdx, projArgs, retClause, retArgs, sqlLimit)
	}

	if queryErr == nil && filter.wantsTablesOrShards() {
		queryErr = s.queryDiskTablesSWR(ctx, db, acc, parsed, filter, projClauseNoIdx, projArgs, retClause, retArgs, sqlLimit, capLimit, hasTableCache)
	}

	if queryErr != nil {
		return queryErr
	}
	if !hasObjectLists {
		return nil
	}

	return s.queryObjectLists(ctx, db, acc, parsed, cutoff, sqlLimit, now, indexTTL)
}

func (s *Store) queryObjectLists(ctx context.Context, db *sql.Conn, acc *searchAccumulator, parsed parsedSearchQuery, cutoff int64, limit int, now time.Time, indexTTL time.Duration) error {
	for _, kind := range []SearchObjectKind{SearchKindRoutine, SearchKindModel} {
		if acc.filter.allowsKind(kind) {
			if err := s.queryDiskObjectList(ctx, db, acc, parsed, kind, cutoff, limit, now, indexTTL); err != nil {
				return err
			}
		}
	}

	return nil
}

func (s *Store) queryDiskProjectsSWR(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	term, projClause string,
	projArgs []any,
	retClause string,
	retArgs []any,
	sqlLimit int,
) error {
	upper, hasUpper := prefixUpperBound(term)
	if hasUpper {
		q := `SELECT project, friendly_name, fetched_at
			    FROM project_cache
			   WHERE project_lower >= ? AND project_lower < ?
			     AND ` + retClause + projClause + `
			   ORDER BY project_lower ASC
			   LIMIT ?`
		args := appendSQLArgs(appendSQLArgs([]any{term, upper}, retArgs), projArgs, sqlLimit)
		if err := s.scanProjectHits(ctx, db, acc, q, args, 0); err != nil {
			return err
		}
	}

	if len(term) >= minSubstringSearchLen {
		q := `SELECT project, friendly_name, fetched_at
			    FROM project_cache
			   WHERE (instr(project_lower, ?) > 1 OR instr(friendly_lower, ?) > 0)
			     AND ` + retClause + projClause + `
			   LIMIT ?`
		args := appendSQLArgs(appendSQLArgs([]any{term, term}, retArgs), projArgs, sqlLimit)

		return s.scanProjectHits(ctx, db, acc, q, args, 0)
	}

	return nil
}

func (s *Store) scanProjectHits(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	query string,
	args []any,
	maxRows int,
) error {
	_, err := s.scanProjectHitsCount(ctx, db, acc, query, args, maxRows)

	return err
}

func (s *Store) scanProjectHitsCount(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	query string,
	args []any,
	maxRows int,
) (int, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}

		return 0, err
	}
	defer func() { _ = rows.Close() }()

	var (
		proj, friendly string
		fetchedAt      int64
		seen           int
	)
	for rows.Next() {
		if maxRows > 0 && seen >= maxRows {
			acc.truncated = true

			break
		}
		seen++

		if scanErr := rows.Scan(&proj, &friendly, &fetchedAt); scanErr != nil || proj == "" {
			continue
		}

		if !acc.filter.pred.empty() && (!acc.filter.pred.project.matchesWithFriendly(proj, friendly) || !acc.filter.pred.any.matchesAnyFields(proj, "", "", friendly, acc.fuzzy != nil)) {
			continue
		}

		acc.add(SearchHit{
			Kind:         SearchKindProject,
			Project:      proj,
			Name:         proj,
			FriendlyName: friendly,
			Source:       SearchSourceDiskCache,
		}, searchHitMeta{fetchedAt: time.Unix(0, fetchedAt)})
	}

	return seen, rows.Err()
}

func (s *Store) queryDiskDatasetsSWR(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	projClause string,
	projArgs []any,
	retClause string,
	retArgs []any,
	sqlLimit int,
) error {
	if len(parsed.segments) == 2 {
		return s.queryDiskDatasetsQualifiedSWR(ctx, db, acc, parsed.segments[0], parsed.segments[1], retClause, retArgs, sqlLimit)
	}

	term := parsed.segments[0]
	upper, hasUpper := prefixUpperBound(term)
	if hasUpper {
		q := `SELECT project, dataset, friendly_name, location, fetched_at
			    FROM dataset_list_entry_cache
			   WHERE dataset_lower >= ? AND dataset_lower < ?
			     AND ` + retClause + `
			     AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
			   ORDER BY dataset_lower ASC
			   LIMIT ?`
		args := appendSQLArgs(appendSQLArgs([]any{term, upper}, retArgs), projArgs, sqlLimit)
		if err := s.scanDatasetHits(ctx, db, acc, q, args, 0); err != nil {
			return err
		}
	}

	if len(term) >= minSubstringSearchLen {
		q := `SELECT project, dataset, friendly_name, location, fetched_at
			    FROM dataset_list_entry_cache
			   WHERE (instr(dataset_lower, ?) > 1 OR instr(friendly_lower, ?) > 0)
			     AND ` + retClause + `
			     AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
			   LIMIT ?`
		args := appendSQLArgs(appendSQLArgs([]any{term, term}, retArgs), projArgs, sqlLimit)

		return s.scanDatasetHits(ctx, db, acc, q, args, 0)
	}

	return nil
}

func (s *Store) queryDiskDatasetsQualifiedSWR(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	projLower, dsTerm, retClause string,
	retArgs []any,
	sqlLimit int,
) error {
	if dsTerm == "" {
		q := `SELECT project, dataset, friendly_name, location, fetched_at
			    FROM dataset_list_entry_cache
			   WHERE project_lower = ?
			     AND ` + retClause + `
			     AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
			   ORDER BY dataset_lower ASC
			   LIMIT ?`

		return s.scanDatasetHits(ctx, db, acc, q, appendSQLArgs([]any{projLower}, retArgs, sqlLimit), 0)
	}

	upper, hasUpper := prefixUpperBound(dsTerm)
	if hasUpper {
		q := `SELECT project, dataset, friendly_name, location, fetched_at
			    FROM dataset_list_entry_cache
			   WHERE project_lower = ?
			     AND dataset_lower >= ? AND dataset_lower < ?
			     AND ` + retClause + `
			     AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
			   ORDER BY dataset_lower ASC
			   LIMIT ?`
		if err := s.scanDatasetHits(ctx, db, acc, q, appendSQLArgs([]any{projLower, dsTerm, upper}, retArgs, sqlLimit), 0); err != nil {
			return err
		}
	}

	if len(dsTerm) >= minSubstringSearchLen {
		q := `SELECT project, dataset, friendly_name, location, fetched_at
			    FROM dataset_list_entry_cache
			   WHERE project_lower = ?
			     AND (instr(dataset_lower, ?) > 1 OR instr(friendly_lower, ?) > 0)
			     AND ` + retClause + `
			     AND dataset_lower NOT LIKE '\_%' ESCAPE '\'
			   LIMIT ?`

		return s.scanDatasetHits(ctx, db, acc, q, appendSQLArgs([]any{projLower, dsTerm, dsTerm}, retArgs, sqlLimit), 0)
	}

	return nil
}

func (s *Store) scanDatasetHits(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	query string,
	args []any,
	maxRows int,
) error {
	_, err := s.scanDatasetHitsCount(ctx, db, acc, query, args, maxRows)

	return err
}

func (s *Store) scanDatasetHitsCount(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	query string,
	args []any,
	maxRows int,
) (int, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}

		return 0, err
	}
	defer func() { _ = rows.Close() }()

	var (
		proj, ds, friendly, loc string
		fetchedAt               int64
		seen                    int
	)
	for rows.Next() {
		if maxRows > 0 && seen >= maxRows {
			acc.truncated = true

			break
		}
		seen++

		if scanErr := rows.Scan(&proj, &ds, &friendly, &loc, &fetchedAt); scanErr != nil || proj == "" || ds == "" || isTempDataset(ds) {
			continue
		}

		if !acc.filter.pred.empty() && (!acc.filter.pred.project.matchesSingle(proj) || !acc.filter.pred.dataset.matchesWithFriendly(ds, friendly) || !acc.filter.pred.any.matchesAnyFields(proj, ds, "", friendly, acc.fuzzy != nil)) {
			continue
		}

		acc.add(SearchHit{
			Kind:         SearchKindDataset,
			Project:      proj,
			Dataset:      ds,
			Name:         ds,
			FriendlyName: friendly,
			Location:     loc,
			Source:       SearchSourceDiskCache,
		}, searchHitMeta{fetchedAt: time.Unix(0, fetchedAt)})
	}

	return seen, rows.Err()
}

func (s *Store) queryDiskTablesSWR(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	filter searchFilter,
	projClause string,
	projArgs []any,
	retClause string,
	retArgs []any,
	sqlLimit, capLimit int,
	hasTableCache *bool,
) error {
	for _, table := range [2]string{"table_list_entry_cache", "table_cache"} {
		if table == "table_cache" {
			var exists bool
			if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM table_cache)").Scan(&exists); err != nil {
				return err
			}
			if hasTableCache != nil {
				*hasTableCache = exists
			}
			if !exists {
				continue
			}
		}
		var err error
		switch len(parsed.segments) {
		case 3:
			err = s.queryDiskTables3Seg(ctx, db, acc, table, parsed.segments[0], parsed.segments[1], parsed.segments[2], filter, retClause, retArgs, sqlLimit)
		case 2:
			err = s.queryDiskTables2Seg(ctx, db, acc, table, parsed.segments[0], parsed.segments[1], filter, projClause, projArgs, retClause, retArgs, sqlLimit)
		default:
			err = s.queryDiskTables1Seg(ctx, db, acc, table, parsed.segments[0], filter, projClause, projArgs, retClause, retArgs, sqlLimit, capLimit)
		}
		if err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) queryDiskTables1Seg(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, term string,
	filter searchFilter,
	projClause string,
	projArgs []any,
	retClause string,
	retArgs []any,
	sqlLimit, capLimit int,
) error {
	upper, hasUpper := prefixUpperBound(term)
	allowSub := len(term) >= minSubstringSearchLen

	if filter.collapseShards {
		return s.queryDiskTables1SegCollapsed(ctx, db, acc, table, term, upper, hasUpper, allowSub, filter, projClause, projArgs, retClause, retArgs, sqlLimit, capLimit)
	}

	return s.queryDiskTables1SegFlat(ctx, db, acc, table, term, upper, hasUpper, allowSub, projClause, projArgs, retClause, retArgs, sqlLimit, capLimit)
}

func (s *Store) queryDiskTables1SegCollapsed(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, term, upper string,
	hasUpper, allowSub bool,
	filter searchFilter,
	projClause string,
	projArgs []any,
	retClause string,
	retArgs []any,
	sqlLimit, capLimit int,
) error {
	if hasUpper {
		qShard := `SELECT project, dataset, shard_base_lower,
			              SUBSTR(MAX(SUBSTR(table_name, -8) || table_name), 9),
			              MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
			         FROM ` + table + `
			        WHERE shard_base_lower != ''
			          AND shard_base_lower >= ? AND shard_base_lower < ?
			          AND ` + retClause + `
			          AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
			        GROUP BY shard_base_lower, project_lower, dataset_lower
			        LIMIT ?`
		argsShard := appendSQLArgs(appendSQLArgs([]any{term, upper}, retArgs), projArgs, sqlLimit)
		if err := s.scanShardGroupHits(ctx, db, acc, filter, qShard, argsShard, 0); err != nil {
			return err
		}

		qPlain := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			         FROM ` + table + `
			        WHERE table_lower >= ? AND table_lower < ?
			          AND +shard_base_lower = ''
			          AND ` + retClause + `
			          AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
			        ORDER BY table_lower ASC
			        LIMIT ?`
		argsPlain := appendSQLArgs(appendSQLArgs([]any{term, upper}, retArgs), projArgs, sqlLimit)
		if err := s.scanPlainTableHits(ctx, db, acc, qPlain, argsPlain, 0); err != nil {
			return err
		}
	}

	if !allowSub || acc.hasEnoughTopTierHits(term, capLimit) {
		return nil
	}

	qShardSub := `SELECT project, dataset, shard_base_lower,
		                 SUBSTR(MAX(SUBSTR(table_name, -8) || table_name), 9),
		                 MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)
		            FROM ` + table + `
		           WHERE shard_base_lower != ''
		             AND instr(shard_base_lower, ?) > 1
		             AND ` + retClause + `
		             AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
		           GROUP BY shard_base_lower, project_lower, dataset_lower
		           LIMIT ?`
	argsShardSub := appendSQLArgs(appendSQLArgs([]any{term}, retArgs), projArgs, sqlLimit)
	if err := s.scanShardGroupHits(ctx, db, acc, filter, qShardSub, argsShardSub, 0); err != nil {
		return err
	}

	qPlainSub := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		            FROM ` + table + `
		           WHERE instr(table_lower, ?) > 1
		             AND +shard_base_lower = ''
		             AND ` + retClause + `
		             AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
		           LIMIT ?`
	argsPlainSub := appendSQLArgs(appendSQLArgs([]any{term}, retArgs), projArgs, sqlLimit)
	if err := s.scanPlainTableHits(ctx, db, acc, qPlainSub, argsPlainSub, 0); err != nil {
		return err
	}

	qFriendlySub := `SELECT ` + collapsedMixedSelectCols + `
		               FROM ` + table + `
		              WHERE rowid IN (SELECT rowid FROM ` + table + ` WHERE friendly_lower != '' AND instr(friendly_lower, ?) > 0)
		                AND (shard_base_lower = '' OR instr(shard_base_lower, ?) = 0)
		                AND ` + retClause + `
		                AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
		              GROUP BY project_lower, dataset_lower, shard_base_lower,
		                       CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
		              LIMIT ?`
	argsFriendlySub := appendSQLArgs(appendSQLArgs([]any{term, term}, retArgs), projArgs, sqlLimit)

	return s.scanShardGroupHits(ctx, db, acc, filter, qFriendlySub, argsFriendlySub, 0)
}

func (s *Store) queryDiskTables1SegFlat(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, term, upper string,
	hasUpper, allowSub bool,
	projClause string,
	projArgs []any,
	retClause string,
	retArgs []any,
	sqlLimit, capLimit int,
) error {
	if hasUpper {
		q := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			    FROM ` + table + `
			   WHERE table_lower >= ? AND table_lower < ?
			     AND ` + retClause + `
			     AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
			   ORDER BY table_lower ASC
			   LIMIT ?`
		args := appendSQLArgs(appendSQLArgs([]any{term, upper}, retArgs), projArgs, sqlLimit)
		if err := s.scanPlainTableHits(ctx, db, acc, q, args, 0); err != nil {
			return err
		}
	}

	if !allowSub || acc.hasEnoughTopTierHits(term, capLimit) {
		return nil
	}

	qSub := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		       FROM ` + table + `
		      WHERE instr(table_lower, ?) > 1
		        AND ` + retClause + `
		        AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
		      LIMIT ?`
	argsSub := appendSQLArgs(appendSQLArgs([]any{term}, retArgs), projArgs, sqlLimit)
	if err := s.scanPlainTableHits(ctx, db, acc, qSub, argsSub, 0); err != nil {
		return err
	}

	qFriendlySub := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
		               FROM ` + table + `
		              WHERE rowid IN (SELECT rowid FROM ` + table + ` WHERE friendly_lower != '' AND instr(friendly_lower, ?) > 0)
		                AND ` + retClause + `
		                AND dataset_lower NOT LIKE '\_%' ESCAPE '\'` + projClause + `
		              LIMIT ?`
	argsFriendlySub := appendSQLArgs(appendSQLArgs([]any{term}, retArgs), projArgs, sqlLimit)

	return s.scanPlainTableHits(ctx, db, acc, qFriendlySub, argsFriendlySub, 0)
}

func (s *Store) queryDiskTables2Seg(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, dsLower, tblTerm string,
	filter searchFilter,
	projClause string,
	projArgs []any,
	retClause string,
	retArgs []any,
	sqlLimit int,
) error {
	if isTempDataset(dsLower) {
		return nil
	}

	if filter.collapseShards {
		return s.queryDiskTables2SegCollapsed(ctx, db, acc, table, dsLower, tblTerm, filter, projClause, projArgs, retClause, retArgs, sqlLimit)
	}

	return s.queryDiskTables2SegFlat(ctx, db, acc, table, dsLower, tblTerm, projClause, projArgs, retClause, retArgs, sqlLimit)
}

const collapsedMixedSelectCols = `project, dataset, shard_base_lower,
	CASE WHEN shard_base_lower != '' THEN SUBSTR(MAX(SUBSTR(table_name, -8) || table_name), 9) ELSE MAX(table_name) END,
	MAX(table_type), MAX(friendly_name), COUNT(*), MAX(fetched_at)`

func (s *Store) queryDiskTables2SegCollapsed(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, dsLower, tblTerm string,
	filter searchFilter,
	projClause string,
	projArgs []any,
	retClause string,
	retArgs []any,
	sqlLimit int,
) error {
	const groupBy = ` GROUP BY project_lower, dataset_lower, shard_base_lower,
		CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
		LIMIT ?`

	if tblTerm == "" {
		q := `SELECT ` + collapsedMixedSelectCols + `
			    FROM ` + table + `
			   WHERE dataset_lower = ?
			     AND ` + retClause + projClause + groupBy
		args := appendSQLArgs(appendSQLArgs([]any{dsLower}, retArgs), projArgs, sqlLimit)

		return s.scanShardGroupHits(ctx, db, acc, filter, q, args, 0)
	}

	upper, hasUpper := prefixUpperBound(tblTerm)
	if hasUpper {
		q := `SELECT ` + collapsedMixedSelectCols + `
			    FROM ` + table + `
			   WHERE dataset_lower = ?
			     AND table_lower >= ? AND table_lower < ?
			     AND (shard_base_lower = '' OR (shard_base_lower >= ? AND shard_base_lower < ?))
			     AND ` + retClause + projClause + groupBy
		args := appendSQLArgs(appendSQLArgs([]any{dsLower, tblTerm, upper, tblTerm, upper}, retArgs), projArgs, sqlLimit)
		if err := s.scanShardGroupHits(ctx, db, acc, filter, q, args, 0); err != nil {
			return err
		}
	}

	if len(tblTerm) >= minSubstringSearchLen {
		qSub := `SELECT ` + collapsedMixedSelectCols + `
			       FROM ` + table + `
			      WHERE dataset_lower = ?
			        AND instr(table_lower, ?) > 1
			        AND (shard_base_lower = '' OR instr(shard_base_lower, ?) > 1)
			        AND ` + retClause + projClause + groupBy
		argsSub := appendSQLArgs(appendSQLArgs([]any{dsLower, tblTerm, tblTerm}, retArgs), projArgs, sqlLimit)
		if err := s.scanShardGroupHits(ctx, db, acc, filter, qSub, argsSub, 0); err != nil {
			return err
		}

		qFriendlySub := `SELECT ` + collapsedMixedSelectCols + `
			               FROM ` + table + `
			              WHERE dataset_lower = ?
			                AND friendly_lower != ''
			                AND friendly_lower > ''
			                AND instr(friendly_lower, ?) > 0
			                AND (shard_base_lower = '' OR instr(shard_base_lower, ?) = 0)
			                AND ` + retClause + projClause + groupBy
		argsFriendlySub := appendSQLArgs(appendSQLArgs([]any{dsLower, tblTerm, tblTerm}, retArgs), projArgs, sqlLimit)

		return s.scanShardGroupHits(ctx, db, acc, filter, qFriendlySub, argsFriendlySub, 0)
	}

	return nil
}

func (s *Store) queryDiskTables2SegFlat(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, dsLower, tblTerm, projClause string,
	projArgs []any,
	retClause string,
	retArgs []any,
	sqlLimit int,
) error {
	if tblTerm == "" {
		q := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			    FROM ` + table + `
			   WHERE dataset_lower = ?
			     AND ` + retClause + projClause + `
			   ORDER BY table_lower ASC
			   LIMIT ?`
		args := appendSQLArgs(appendSQLArgs([]any{dsLower}, retArgs), projArgs, sqlLimit)

		return s.scanPlainTableHits(ctx, db, acc, q, args, 0)
	}

	upper, hasUpper := prefixUpperBound(tblTerm)
	if hasUpper {
		q := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			    FROM ` + table + `
			   WHERE dataset_lower = ?
			     AND table_lower >= ? AND table_lower < ?
			     AND ` + retClause + projClause + `
			   ORDER BY table_lower ASC
			   LIMIT ?`
		args := appendSQLArgs(appendSQLArgs([]any{dsLower, tblTerm, upper}, retArgs), projArgs, sqlLimit)
		if err := s.scanPlainTableHits(ctx, db, acc, q, args, 0); err != nil {
			return err
		}
	}

	if len(tblTerm) >= minSubstringSearchLen {
		qSub := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			       FROM ` + table + `
			      WHERE dataset_lower = ?
			        AND instr(table_lower, ?) > 1
			        AND ` + retClause + projClause + `
			      LIMIT ?`
		argsSub := appendSQLArgs(appendSQLArgs([]any{dsLower, tblTerm}, retArgs), projArgs, sqlLimit)
		if err := s.scanPlainTableHits(ctx, db, acc, qSub, argsSub, 0); err != nil {
			return err
		}

		qFriendlySub := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			               FROM ` + table + `
			              WHERE dataset_lower = ?
			                AND friendly_lower != ''
			                AND friendly_lower > ''
			                AND instr(friendly_lower, ?) > 0
			                AND ` + retClause + projClause + `
			              LIMIT ?`
		argsFriendlySub := appendSQLArgs(appendSQLArgs([]any{dsLower, tblTerm}, retArgs), projArgs, sqlLimit)

		return s.scanPlainTableHits(ctx, db, acc, qFriendlySub, argsFriendlySub, 0)
	}

	return nil
}

func (s *Store) queryDiskTables3Seg(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, projLower, dsLower, tblTerm string,
	filter searchFilter,
	retClause string,
	retArgs []any,
	sqlLimit int,
) error {
	if isTempDataset(dsLower) {
		return nil
	}

	if filter.collapseShards {
		return s.queryDiskTables3SegCollapsed(ctx, db, acc, table, projLower, dsLower, tblTerm, filter, retClause, retArgs, sqlLimit)
	}

	return s.queryDiskTables3SegFlat(ctx, db, acc, table, projLower, dsLower, tblTerm, retClause, retArgs, sqlLimit)
}

func (s *Store) queryDiskTables3SegCollapsed(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, projLower, dsLower, tblTerm string,
	filter searchFilter,
	retClause string,
	retArgs []any,
	sqlLimit int,
) error {
	const groupBy = ` GROUP BY project_lower, dataset_lower, shard_base_lower,
		CASE WHEN shard_base_lower != '' THEN '' ELSE table_lower END
		LIMIT ?`

	if tblTerm == "" {
		q := `SELECT ` + collapsedMixedSelectCols + `
			    FROM ` + table + `
			   WHERE project_lower = ? AND dataset_lower = ?
			     AND ` + retClause + groupBy

		return s.scanShardGroupHits(ctx, db, acc, filter, q, appendSQLArgs([]any{projLower, dsLower}, retArgs, sqlLimit), 0)
	}

	upper, hasUpper := prefixUpperBound(tblTerm)
	if hasUpper {
		q := `SELECT ` + collapsedMixedSelectCols + `
			    FROM ` + table + `
			   WHERE project_lower = ? AND dataset_lower = ?
			     AND table_lower >= ? AND table_lower < ?
			     AND (shard_base_lower = '' OR (shard_base_lower >= ? AND shard_base_lower < ?))
			     AND ` + retClause + groupBy
		args := appendSQLArgs([]any{projLower, dsLower, tblTerm, upper, tblTerm, upper}, retArgs, sqlLimit)
		if err := s.scanShardGroupHits(ctx, db, acc, filter, q, args, 0); err != nil {
			return err
		}
	}

	if len(tblTerm) >= minSubstringSearchLen {
		qSub := `SELECT ` + collapsedMixedSelectCols + `
			       FROM ` + table + `
			      WHERE project_lower = ? AND dataset_lower = ?
			        AND instr(table_lower, ?) > 1
			        AND (shard_base_lower = '' OR instr(shard_base_lower, ?) > 1)
			        AND ` + retClause + groupBy
		if err := s.scanShardGroupHits(ctx, db, acc, filter, qSub, appendSQLArgs([]any{projLower, dsLower, tblTerm, tblTerm}, retArgs, sqlLimit), 0); err != nil {
			return err
		}

		qFriendlySub := `SELECT ` + collapsedMixedSelectCols + `
			               FROM ` + table + `
			              WHERE rowid IN (SELECT rowid FROM ` + table + ` WHERE dataset_lower = ? AND project_lower = ? AND friendly_lower != '' AND friendly_lower > '' AND instr(friendly_lower, ?) > 0)
			                AND (shard_base_lower = '' OR instr(shard_base_lower, ?) = 0)
			                AND ` + retClause + groupBy

		return s.scanShardGroupHits(ctx, db, acc, filter, qFriendlySub, appendSQLArgs([]any{dsLower, projLower, tblTerm, tblTerm}, retArgs, sqlLimit), 0)
	}

	return nil
}

func (s *Store) queryDiskTables3SegFlat(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	table, projLower, dsLower, tblTerm, retClause string,
	retArgs []any,
	sqlLimit int,
) error {
	if tblTerm == "" {
		q := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			    FROM ` + table + `
			   WHERE project_lower = ? AND dataset_lower = ?
			     AND ` + retClause + `
			   ORDER BY table_lower ASC
			   LIMIT ?`

		return s.scanPlainTableHits(ctx, db, acc, q, appendSQLArgs([]any{projLower, dsLower}, retArgs, sqlLimit), 0)
	}

	upper, hasUpper := prefixUpperBound(tblTerm)
	if hasUpper {
		q := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			    FROM ` + table + `
			   WHERE project_lower = ? AND dataset_lower = ?
			     AND table_lower >= ? AND table_lower < ?
			     AND ` + retClause + `
			   ORDER BY table_lower ASC
			   LIMIT ?`
		if err := s.scanPlainTableHits(ctx, db, acc, q, appendSQLArgs([]any{projLower, dsLower, tblTerm, upper}, retArgs, sqlLimit), 0); err != nil {
			return err
		}
	}

	if len(tblTerm) >= minSubstringSearchLen {
		qSub := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			       FROM ` + table + `
			      WHERE project_lower = ? AND dataset_lower = ?
			        AND instr(table_lower, ?) > 1
			        AND ` + retClause + `
			      LIMIT ?`
		if err := s.scanPlainTableHits(ctx, db, acc, qSub, appendSQLArgs([]any{projLower, dsLower, tblTerm}, retArgs, sqlLimit), 0); err != nil {
			return err
		}

		qFriendlySub := `SELECT project, dataset, table_name, table_type, friendly_name, fetched_at
			               FROM ` + table + `
			              WHERE rowid IN (SELECT rowid FROM ` + table + ` WHERE dataset_lower = ? AND project_lower = ? AND friendly_lower != '' AND friendly_lower > '' AND instr(friendly_lower, ?) > 0)
			                AND ` + retClause + `
			              LIMIT ?`

		return s.scanPlainTableHits(ctx, db, acc, qFriendlySub, appendSQLArgs([]any{dsLower, projLower, tblTerm}, retArgs, sqlLimit), 0)
	}

	return nil
}

func (s *Store) scanShardGroupHits(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	filter searchFilter,
	query string,
	args []any,
	maxRows int,
) error {
	_, err := s.scanShardGroupHitsCount(ctx, db, acc, filter, query, args, maxRows)

	return err
}

func (s *Store) scanShardGroupHitsCount(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	filter searchFilter,
	query string,
	args []any,
	maxRows int,
) (int, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}

		return 0, err
	}
	defer func() { _ = rows.Close() }()

	var (
		proj, ds, shardBase, newestTbl, typ, friendly string
		count, seen                                   int
		fetchedAt                                     int64
	)
	for rows.Next() {
		if maxRows > 0 && seen >= maxRows {
			acc.truncated = true

			break
		}
		seen++

		if scanErr := rows.Scan(&proj, &ds, &shardBase, &newestTbl, &typ, &friendly, &count, &fetchedAt); scanErr != nil {
			continue
		}

		addShardGroupRow(acc, filter, proj, ds, shardBase, newestTbl, typ, friendly, count, fetchedAt)
	}

	return seen, rows.Err()
}

func addShardGroupRow(
	acc *searchAccumulator,
	filter searchFilter,
	proj, ds, shardBase, newestTbl, typ, friendly string,
	count int,
	fetchedAt int64,
) {
	if proj == "" || ds == "" || newestTbl == "" || isTempDataset(ds) {
		return
	}

	tblType := TableType(typ)
	if tblType == "" {
		tblType = TableTypeTable
	}

	meta := searchHitMeta{fetchedAt: time.Unix(0, fetchedAt)}
	if shardBase != "" && count > 1 && filter.allowsKind(SearchKindShardGroup) && len(newestTbl) > 8 {
		groupName := newestTbl[:len(newestTbl)-8]
		if !acc.filter.pred.empty() && !acc.filter.pred.any.matchesAnyFields(proj, ds, groupName, friendly, acc.fuzzy != nil) {
			return
		}
		acc.add(SearchHit{
			Kind:         SearchKindShardGroup,
			Project:      proj,
			Dataset:      ds,
			Name:         groupName,
			NewestShard:  newestTbl,
			TableType:    tblType,
			FriendlyName: friendly,
			ShardCount:   count,
			Source:       SearchSourceDiskCache,
		}, meta)

		return
	}

	if !acc.filter.pred.empty() && !acc.filter.pred.any.matchesAnyFields(proj, ds, newestTbl, friendly, acc.fuzzy != nil) {
		return
	}

	acc.add(SearchHit{
		Kind:         SearchKindTable,
		Project:      proj,
		Dataset:      ds,
		Name:         newestTbl,
		TableType:    tblType,
		FriendlyName: friendly,
		Source:       SearchSourceDiskCache,
	}, meta)
}

func (s *Store) scanPlainTableHits(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	query string,
	args []any,
	maxRows int,
) error {
	_, err := s.scanPlainTableHitsCount(ctx, db, acc, query, args, maxRows)

	return err
}

func (s *Store) scanPlainTableHitsCount(
	ctx context.Context,
	db *sql.Conn,
	acc *searchAccumulator,
	query string,
	args []any,
	maxRows int,
) (int, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}

		return 0, err
	}
	defer func() { _ = rows.Close() }()

	var (
		proj, ds, tbl, typ, friendly string
		fetchedAt                    int64
		seen                         int
	)
	for rows.Next() {
		if maxRows > 0 && seen >= maxRows {
			acc.truncated = true

			break
		}
		seen++

		if scanErr := rows.Scan(&proj, &ds, &tbl, &typ, &friendly, &fetchedAt); scanErr != nil {
			continue
		}

		if proj == "" || ds == "" || tbl == "" || isTempDataset(ds) {
			continue
		}

		if !acc.filter.pred.empty() && (!acc.filter.pred.project.matchesSingle(proj) || !acc.filter.pred.dataset.matchesSingle(ds) ||
			!acc.filter.pred.leaf.matchesSingleMustNotOnly(tbl) || !acc.filter.pred.any.matchesAnyFields(proj, ds, tbl, friendly, acc.fuzzy != nil)) {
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
			Source:       SearchSourceDiskCache,
		}, searchHitMeta{fetchedAt: time.Unix(0, fetchedAt)})
	}

	return seen, rows.Err()
}
