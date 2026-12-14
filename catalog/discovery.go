package catalog

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"
)

const liveListRecheckCooldown = 5 * time.Second

type projectCacheEntry struct {
	summary  ProjectSummary
	loadedAt time.Time
}

type datasetListCacheEntry struct {
	datasets  []string
	summaries []DatasetSummary
	loadedAt  time.Time
	empty     bool
	partial   bool
}

type tableListCacheEntry struct {
	tables   []TableSummary
	loadedAt time.Time
	empty    bool
	partial  bool
}

// ListProjects returns distinct sorted GCP project IDs known to the store from
// default_project, configured project_cache_ttl_seconds, in-memory cached tables
// and project listings, and non-expired persistent disk cache entries.
func (s *Store) ListProjects() []string {
	now := s.now()
	byLower := make(map[string]string)

	addProject := func(proj string) {
		trimmed := strings.TrimSpace(proj)
		if trimmed == "" {
			return
		}

		lower := strings.ToLower(trimmed)
		if _, exists := byLower[lower]; !exists {
			byLower[lower] = trimmed
		}
	}

	addProject(s.opts.DefaultProject)

	s.mu.RLock()
	for _, entry := range s.mem {
		if !s.isMemEntryExpiredLocked(entry, now) && entry.meta != nil {
			addProject(entry.meta.Ref.Project)
		}
	}
	for _, entry := range s.projects {
		ttl := s.policy.ttlForProject(entry.summary.ID)
		projRetention := max(ttl, s.indexCfg.RetentionTTL)
		if ttl <= 0 || projRetention <= 0 || now.Sub(entry.loadedAt) <= projRetention {
			addProject(entry.summary.ID)
		}
	}
	s.mu.RUnlock()

	if s.disk != nil {
		for _, proj := range s.disk.listProjects(now) {
			addProject(proj)
		}
	}

	for proj := range s.opts.ProjectCacheTTLSeconds {
		addProject(proj)
	}

	out := make([]string, 0, len(byLower))
	for _, p := range byLower {
		out = append(out, p)
	}

	slices.Sort(out)

	return out
}

// DiscoverDatasets returns sorted dataset IDs for project from in-memory tables,
// disk cache, cached dataset listings, and (when BigQueryAPIEnabled is true)
// a bounded live BigQuery REST v2 datasets.list call.
func (s *Store) DiscoverDatasets(ctx context.Context, project string, maxWait time.Duration) (datasets []string, isIncomplete bool) {
	return s.DiscoverDatasetsMatching(ctx, project, "", maxWait)
}

// DiscoverDatasetsMatching behaves like DiscoverDatasets, using cached listings
// for positive matches while re-querying BigQuery externally whenever prefix is
// non-empty and has no positive match in the cache.
func (s *Store) DiscoverDatasetsMatching(
	ctx context.Context,
	project, prefix string,
	maxWait time.Duration,
) (datasets []string, isIncomplete bool) {
	if project == "" {
		return nil, false
	}

	seen := make(map[string]struct{})
	for _, ds := range s.ListDatasets(project) {
		seen[ds] = struct{}{}
	}

	for _, ds := range s.diskCachedDatasets(project) {
		seen[ds] = struct{}{}
	}

	cached, hadCached := s.getCachedDatasetList(project)
	for _, ds := range cached {
		seen[ds] = struct{}{}
	}

	if hadCached && (prefix == "" || hasDatasetPrefixMatch(seen, prefix)) {
		return sortedKeys(seen), false
	}

	if s.opts.BigQueryAPIEnabled && maxWait > 0 && (!hadCached || s.allowLiveListRecheck("ds:"+strings.ToLower(project))) {
		fetched, incomplete := s.fetchDatasetList(ctx, project, maxWait)
		isIncomplete = incomplete
		for _, ds := range fetched {
			seen[ds] = struct{}{}
		}
	}

	return sortedKeys(seen), isIncomplete
}

// DiscoverTables returns sorted TableSummary items for (project, dataset) from
// in-memory tables, disk cache, cached table listings, and (when BigQueryAPIEnabled
// is true) a bounded live BigQuery REST v2 tables.list call.
func (s *Store) DiscoverTables(ctx context.Context, project, dataset string, maxWait time.Duration) (tables []TableSummary, isIncomplete bool) {
	return s.DiscoverTablesMatching(ctx, project, dataset, "", maxWait)
}

// DiscoverTablesMatching behaves like DiscoverTables, using cached listings for
// positive matches while re-querying BigQuery externally whenever prefix is
// non-empty and has no positive match in the cache.
func (s *Store) DiscoverTablesMatching(
	ctx context.Context,
	project, dataset, prefix string,
	maxWait time.Duration,
) (tables []TableSummary, isIncomplete bool) {
	if project == "" || dataset == "" {
		return nil, false
	}

	byName := make(map[string]TableSummary)
	for _, meta := range s.ListTables(project, dataset) {
		if meta == nil || meta.Ref.Table == "" {
			continue
		}

		times := timesFromMeta(meta)
		byName[strings.ToLower(meta.Ref.Table)] = TableSummary{
			Ref:          meta.Ref,
			Type:         meta.Type,
			FriendlyName: meta.FriendlyName,
			CreationTime: times.createdTime(),
			ModifiedTime: times.modifiedTime(),
		}
	}

	hasDiskTables := false
	if s.disk != nil {
		diskTables := s.disk.listTableSummaries(project, dataset, s.now())
		hasDiskTables = len(diskTables) > 0
		mergeTableSummaries(byName, diskTables)
	}

	cached, hadCached := s.getCachedTableList(project, dataset)
	if hadCached || hasDiskTables || s.hasNonStaticMemTable(project, dataset) {
		s.recordCoalescedDatasetHit(project, dataset)
	}
	if hadCached {
		mergeTableSummaries(byName, cached)
		if prefix == "" || hasTablePrefixMatch(byName, prefix) {
			return s.withViewTimes(sortedTableSummaries(byName)), false
		}
	}

	recheckKey := "tbl:" + strings.ToLower(project+"."+dataset)
	if s.opts.BigQueryAPIEnabled && maxWait > 0 && (!hadCached || s.allowLiveListRecheck(recheckKey)) {
		fetched, incomplete := s.fetchTableList(ctx, project, dataset, maxWait)
		isIncomplete = incomplete
		mergeTableSummaries(byName, fetched)
	}

	return s.withViewTimes(sortedTableSummaries(byName)), isIncomplete
}

func hasDatasetPrefixMatch(seen map[string]struct{}, prefix string) bool {
	lowerPrefix := strings.ToLower(prefix)
	for ds := range seen {
		if strings.HasPrefix(strings.ToLower(ds), lowerPrefix) {
			return true
		}
	}

	return false
}

func hasTablePrefixMatch(byName map[string]TableSummary, prefix string) bool {
	lowerPrefix := strings.ToLower(prefix)
	for lowerTbl := range byName {
		if strings.HasPrefix(lowerTbl, lowerPrefix) {
			return true
		}
	}

	return false
}

func (s *Store) allowLiveListRecheck(key string) bool {
	now := s.now()

	s.mu.Lock()
	defer s.mu.Unlock()

	if last, ok := s.liveRecheckAt[key]; ok && now.Sub(last) < liveListRecheckCooldown {
		return false
	}

	if _, exists := s.liveRecheckAt[key]; !exists && len(s.liveRecheckAt) >= maxNegCacheEntries {
		for k, checkedAt := range s.liveRecheckAt {
			if now.Sub(checkedAt) >= liveListRecheckCooldown {
				delete(s.liveRecheckAt, k)
			}
		}

		if len(s.liveRecheckAt) >= maxNegCacheEntries {
			evictOldestTimestamp(s.liveRecheckAt)
		}
	}

	s.liveRecheckAt[key] = now

	return true
}

func evictOldestTimestamp(m map[string]time.Time) {
	var (
		victimKey string
		victimAt  time.Time
		hasVictim bool
	)

	for k, at := range m {
		if !hasVictim || at.Before(victimAt) || (at.Equal(victimAt) && k < victimKey) {
			victimKey = k
			victimAt = at
			hasVictim = true
		}
	}

	if hasVictim {
		delete(m, victimKey)
	}
}

func (s *Store) putDatasetListLocked(key string, datasets []string, summaries []DatasetSummary, loadedAt time.Time, partial bool) {
	if _, exists := s.datasetLists[key]; !exists && len(s.datasetLists) >= maxListCacheEntries {
		s.evictDatasetListLocked(s.now())
	}

	s.datasetLists[key] = datasetListCacheEntry{
		datasets:  datasets,
		summaries: summaries,
		loadedAt:  loadedAt,
		empty:     len(datasets) == 0 && !partial,
		partial:   partial,
	}
}

func (s *Store) evictDatasetListLocked(now time.Time) {
	for projLower, entry := range s.datasetLists {
		ttl := s.policy.ttlForProject(projLower)
		if ttl > 0 && now.Sub(entry.loadedAt) > ttl {
			delete(s.datasetLists, projLower)
		}
	}

	if len(s.datasetLists) < maxListCacheEntries {
		return
	}

	var (
		victimKey string
		victimAt  time.Time
		hasVictim bool
	)

	for k, e := range s.datasetLists {
		if !hasVictim || e.loadedAt.Before(victimAt) || (e.loadedAt.Equal(victimAt) && k < victimKey) {
			victimKey = k
			victimAt = e.loadedAt
			hasVictim = true
		}
	}

	if hasVictim {
		delete(s.datasetLists, victimKey)
	}
}

func (s *Store) putTableListLocked(key string, tables []TableSummary, loadedAt time.Time, partial bool) {
	if _, exists := s.tableLists[key]; !exists && len(s.tableLists) >= maxListCacheEntries {
		s.evictTableListLocked(s.now())
	}

	s.tableLists[key] = tableListCacheEntry{
		tables:   tables,
		loadedAt: loadedAt,
		empty:    len(tables) == 0 && !partial,
		partial:  partial,
	}
}

func (s *Store) evictTableListLocked(now time.Time) {
	for k, entry := range s.tableLists {
		projLower := tableListProjectLower(k)
		ttl := s.policy.ttlForProject(projLower)
		if ttl > 0 && now.Sub(entry.loadedAt) > ttl {
			delete(s.tableLists, k)
		}
	}

	if len(s.tableLists) < maxListCacheEntries {
		return
	}

	var (
		victimKey string
		victimAt  time.Time
		hasVictim bool
	)

	for k, e := range s.tableLists {
		if !hasVictim || e.loadedAt.Before(victimAt) || (e.loadedAt.Equal(victimAt) && k < victimKey) {
			victimKey = k
			victimAt = e.loadedAt
			hasVictim = true
		}
	}

	if hasVictim {
		delete(s.tableLists, victimKey)
	}
}

func (s *Store) diskCachedDatasets(project string) []string {
	if s.disk == nil || project == "" {
		return nil
	}

	return s.disk.listDatasets(project, s.now())
}

// DatasetListCached reports whether the store holds a fresh listing of
// the datasets in project, so the datasets it knows are all of them.
func (s *Store) DatasetListCached(project string) bool {
	_, ok := s.getCachedDatasetList(project)

	return ok
}

// TableListCached reports whether the store holds a fresh listing of the
// tables in project.dataset, so the tables it knows there are all of them.
func (s *Store) TableListCached(project, dataset string) bool {
	_, ok := s.getCachedTableList(project, dataset)

	return ok
}

func (s *Store) getCachedDatasetList(project string) ([]string, bool) {
	key := strings.ToLower(project)
	ttl := s.ttlForProject(project)
	now := s.now()

	s.mu.RLock()
	entry, ok := s.datasetLists[key]
	s.mu.RUnlock()

	if ok && !entry.partial && (len(entry.datasets) > 0 || entry.empty) && (ttl <= 0 || now.Sub(entry.loadedAt) <= ttl) {
		return slices.Clone(entry.datasets), true
	}

	if s.disk != nil {
		if datasets, fetchedAt, loaded := s.disk.getDatasetList(project, now); loaded && !s.isStaleFetch(fetchedAt) {
			s.mu.Lock()
			s.putDatasetListLocked(key, datasets, nil, fetchedAt, false)
			s.mu.Unlock()

			return slices.Clone(datasets), true
		}
	}

	return nil, false
}

func (s *Store) getCachedTableList(project, dataset string) ([]TableSummary, bool) {
	key := strings.ToLower(project + "." + dataset)
	ttl := s.ttlForProject(project)
	now := s.now()

	s.mu.RLock()
	entry, ok := s.tableLists[key]
	s.mu.RUnlock()

	if ok && !entry.partial && (len(entry.tables) > 0 || entry.empty) && (ttl <= 0 || now.Sub(entry.loadedAt) <= ttl) {
		return slices.Clone(entry.tables), true
	}

	if s.disk != nil {
		if tables, fetchedAt, loaded := s.disk.getTableList(project, dataset, now); loaded && !s.isStaleFetch(fetchedAt) {
			s.mu.Lock()
			s.putTableListLocked(key, tables, fetchedAt, false)
			s.mu.Unlock()

			return slices.Clone(tables), true
		}
	}

	return nil, false
}

func (s *Store) fetchDatasetList(ctx context.Context, project string, maxWait time.Duration) (datasets []string, isIncomplete bool) {
	negKey := "list:datasets:" + strings.ToLower(project)
	if s.isInNegativeBackoff(negKey) {
		return nil, false
	}

	if s.disk != nil && s.disk.isVPCBlocked(project, s.now()) {
		return nil, false
	}

	fetchStarted := s.fetchStartTime()

	reqCtx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()

	page, err := s.rest.ListDatasetSummaries(reqCtx, project)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, true
		}

		if !errors.Is(err, context.Canceled) {
			s.logger.WarnContext(ctx, "bigquery datasets.list failed", slog.String("project", project), slog.Any("error", err))
			s.recordListFetchError(negKey, project, err)
		}

		return nil, false
	}

	out := make([]string, 0, len(page.Datasets))
	for _, ds := range page.Datasets {
		if ds.Ref.Dataset != "" {
			out = append(out, ds.Ref.Dataset)
		}
	}
	slices.Sort(out)

	partial := len(page.Unreachable) > 0 || page.Truncated
	key := strings.ToLower(project)

	s.mu.Lock()
	delete(s.negCache, negKey)
	s.putDatasetListLocked(key, out, page.Datasets, fetchStarted, partial)
	s.mu.Unlock()

	if s.disk != nil {
		s.disk.putDatasetListSummaries(project, page.Datasets, partial, fetchStarted)
		s.healVPCBlockedIfNeeded(project, fetchStarted)
	}

	return slices.Clone(out), partial
}

func (s *Store) fetchTableList(ctx context.Context, project, dataset string, maxWait time.Duration) (tables []TableSummary, isIncomplete bool) {
	negKey := "list:tables:" + strings.ToLower(project+"."+dataset)
	if s.isInNegativeBackoff(negKey) {
		return nil, false
	}

	if s.disk != nil && s.disk.isVPCBlocked(project, s.now()) {
		return nil, false
	}

	fetchStarted := s.fetchStartTime()

	reqCtx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()

	page, err := s.rest.listTablesPage(reqCtx, project, dataset)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, true
		}

		if !errors.Is(err, context.Canceled) {
			s.logger.WarnContext(ctx, "bigquery tables.list failed", slog.String("project", project), slog.String("dataset", dataset), slog.Any("error", err))
			s.recordListFetchError(negKey, project, err)
		}

		return nil, false
	}

	key := strings.ToLower(project + "." + dataset)

	s.mu.Lock()
	delete(s.negCache, negKey)
	s.putTableListLocked(key, page.Tables, fetchStarted, page.Truncated)
	s.mu.Unlock()

	if s.disk != nil {
		s.disk.putTableListWithFlags(project, dataset, page.Tables, page.Truncated, fetchStarted)
		if newestNS := tableSummariesNewestTableNS(page.Tables); newestNS > 0 {
			s.disk.updateDatasetNewestTableNS(project, dataset, newestNS, fetchStarted)
		}
		s.healVPCBlockedIfNeeded(project, fetchStarted)
	}

	s.recordCoalescedDatasetHit(project, dataset)

	return slices.Clone(page.Tables), page.Truncated
}

func (s *Store) hasNonStaticMemTable(project, dataset string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for _, entry := range s.mem {
		if !entry.static && entry.meta != nil &&
			strings.EqualFold(entry.meta.Ref.Project, project) &&
			strings.EqualFold(entry.meta.Ref.Dataset, dataset) {
			return true
		}
	}

	return false
}

func (s *Store) healVPCBlockedIfNeeded(project string, now time.Time) {
	if s.disk == nil || project == "" {
		return
	}

	s.disk.clearVPCBlockedIfProjectWasBlocked(project, now)
}

func (s *Store) recordListFetchError(negKey, project string, err error) {
	now := s.now()

	s.mu.Lock()
	s.recordNegativeLocked(negKey)
	s.mu.Unlock()

	if s.disk != nil && errors.Is(err, ErrVPCServiceControls) {
		s.disk.markVPCBlocked(project, err.Error(), now)
	}
}

func (s *Store) isInNegativeBackoff(key string) bool {
	now := s.now()

	s.mu.RLock()
	neg, ok := s.negCache[key]
	s.mu.RUnlock()

	return ok && now.Before(neg.retryAt)
}

func sortedKeys(seen map[string]struct{}) []string {
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}

	slices.Sort(out)

	return out
}

func mergeTableSummaries(byName map[string]TableSummary, list []TableSummary) {
	for _, ts := range list {
		if ts.Ref.Table == "" {
			continue
		}

		k := strings.ToLower(ts.Ref.Table)
		if existing, exists := byName[k]; exists {
			if existing.Type == "" && ts.Type != "" {
				existing.Type = ts.Type
			}
			if existing.FriendlyName == "" && ts.FriendlyName != "" {
				existing.FriendlyName = ts.FriendlyName
			}
			merged := mergeHitTimes(timesOf(existing.CreationTime, existing.ModifiedTime), timesOf(ts.CreationTime, ts.ModifiedTime))
			existing.CreationTime, existing.ModifiedTime = merged.createdTime(), merged.modifiedTime()
			byName[k] = existing
			continue
		}

		byName[k] = ts
	}
}

func sortedTableSummaries(byName map[string]TableSummary) []TableSummary {
	out := make([]TableSummary, 0, len(byName))
	for _, ts := range byName {
		ts.Labels = cloneLabels(ts.Labels)
		out = append(out, ts)
	}

	slices.SortFunc(out, func(a, b TableSummary) int {
		return strings.Compare(a.Ref.Table, b.Ref.Table)
	})

	return out
}
