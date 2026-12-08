package catalog

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

const (
	maxLiveSearchRequests       = 6
	maxLiveProjectFills         = 2
	maxLiveDatasetFills         = 4
	liveSearchRateLimitCooldown = 30 * time.Second
)

// Search runs local SWR search synchronously (emitting SearchPhaseLocal to
// onUpdate if non-nil), then performs bounded targeted BigQuery REST .list
// fills when BigQueryAPIEnabled is true and req.LocalOnly is false. Remote
// results are written into cache.db before SearchPhaseDone is emitted and
// returned. Routine and model listings are caller-seeded via PutRoutineList
// and PutModelList rather than fetched by live search.
func (s *Store) Search(ctx context.Context, req SearchRequest, onUpdate func(SearchUpdate)) SearchUpdate {
	if s == nil {
		return SearchUpdate{Phase: SearchPhaseDone}
	}

	local := s.SearchCached(req)
	if onUpdate != nil {
		onUpdate(local)
	}

	parsed := parseSearchQuery(req.Query)
	pred := compileSearchPredicate(req.Predicate)
	if req.LocalOnly || !s.opts.BigQueryAPIEnabled || s.rest == nil || (parsed.empty() && !pred.hasPositiveTextTerm()) || ctx.Err() != nil || s.isLiveSearchRateLimited() {
		done := local
		done.Phase = SearchPhaseDone
		if onUpdate != nil {
			onUpdate(done)
		}

		return done
	}

	res := s.runLiveSearchFills(ctx, req, parsed, pred)
	if !res.madeRemoteCall {
		done := local
		done.Phase = SearchPhaseDone
		done.Err = res.err
		if onUpdate != nil {
			onUpdate(done)
		}

		return done
	}

	final := s.SearchCached(req)
	final.Phase = SearchPhaseDone
	final.Err = res.err
	if res.anySucceeded && !slices.Contains(final.SourcesQueried, SearchSourceBigQueryList) {
		final.SourcesQueried = append(final.SourcesQueried, SearchSourceBigQueryList)
	}
	if onUpdate != nil {
		onUpdate(final)
	}

	return final
}

type liveSearchFillResult struct {
	madeRemoteCall bool
	anySucceeded   bool
	err            error
}

type liveSearchBudget struct {
	totalUsed   int
	projectUsed int
	datasetUsed int
	rateLimited bool
	result      liveSearchFillResult
}

func (b *liveSearchBudget) canCall() bool {
	return !b.rateLimited && b.totalUsed < maxLiveSearchRequests
}

func (s *Store) isLiveSearchRateLimited() bool {
	now := s.now()

	s.mu.RLock()
	until := s.liveSearchRateLimitUntil
	s.mu.RUnlock()

	return !until.IsZero() && now.Before(until)
}

func (s *Store) tripLiveSearchRateLimit() {
	now := s.now()

	s.mu.Lock()
	s.liveSearchRateLimitUntil = now.Add(liveSearchRateLimitCooldown)
	s.mu.Unlock()
}

func (s *Store) isProjectVPCBlocked(project string) bool {
	return s.disk != nil && s.disk.isVPCBlocked(project, s.now())
}

func (s *Store) runLiveSearchFills(ctx context.Context, req SearchRequest, parsed parsedSearchQuery, pred compiledSearchPredicate) liveSearchFillResult {
	var budget liveSearchBudget
	filter := buildSearchFilter(req, parsed, pred, s.opts.DefaultProject)
	if filter.impossible {
		return budget.result
	}

	// Step A: Unlisted qualified target (at most 1 remote call).
	if !parsed.empty() {
		s.fillUnlistedQualifiedTarget(ctx, parsed, filter, &budget)
	}

	// For 3-segment queries (proj.ds.tbl), all matching hits live inside (proj, ds),
	// so Steps B and C must not fetch unrelated projects or datasets.
	if len(parsed.segments) == 3 {
		return budget.result
	}

	// Step B: Uncached matching projects (at most maxLiveProjectFills calls).
	if budget.canCall() && ctx.Err() == nil {
		s.fillUncachedProjects(ctx, req, parsed, filter, &budget)
	}

	// Step C: Uncached matching datasets / PriorityDatasets (at most maxLiveDatasetFills calls).
	if budget.canCall() && ctx.Err() == nil && filter.wantsTablesOrShards() {
		s.fillUncachedDatasets(ctx, req, parsed, filter, &budget)
	}

	return budget.result
}

func (s *Store) fillUnlistedQualifiedTarget(
	ctx context.Context,
	parsed parsedSearchQuery,
	filter searchFilter,
	budget *liveSearchBudget,
) {
	if !budget.canCall() || ctx.Err() != nil {
		return
	}

	switch len(parsed.segments) {
	case 3:
		if !filter.wantsTablesOrShards() {
			return
		}

		proj, ds := parsed.segments[0], parsed.segments[1]
		if proj == "" || ds == "" || isTempDataset(ds) || !filter.allowsProject(proj) ||
			!filter.pred.allowsProjectForLiveFill(proj) || !filter.pred.allowsDatasetForLiveFill(ds) {
			return
		}

		if s.TableListCached(proj, ds) || s.isProjectVPCBlocked(proj) {
			return
		}

		s.liveFetchTableList(ctx, proj, ds, budget)
	case 2:
		if !filter.allowsKind(SearchKindDataset) {
			return
		}

		seg0 := parsed.segments[0]
		if seg0 == "" || !filter.allowsProject(seg0) || !filter.pred.allowsProjectForLiveFill(seg0) {
			return
		}

		// Only probe seg0 as an unlisted project if it isn't already cached
		// as a project and doesn't already match a known dataset name.
		if s.DatasetListCached(seg0) || s.isProjectVPCBlocked(seg0) || s.hasKnownDatasetNamed(seg0) {
			return
		}

		s.liveFetchDatasetList(ctx, seg0, budget)
	}
}

func (s *Store) fillUncachedProjects(
	ctx context.Context,
	req SearchRequest,
	parsed parsedSearchQuery,
	filter searchFilter,
	budget *liveSearchBudget,
) {
	candidates := s.candidateProjectsForLiveFill(req, parsed, filter)
	for _, proj := range candidates {
		if !budget.canCall() || budget.projectUsed >= maxLiveProjectFills || ctx.Err() != nil {
			return
		}

		if s.DatasetListCached(proj) || s.isProjectVPCBlocked(proj) {
			continue
		}

		s.liveFetchDatasetList(ctx, proj, budget)
	}
}

func (s *Store) candidateProjectsForLiveFill(req SearchRequest, parsed parsedSearchQuery, filter searchFilter) []string {
	var out []string
	seen := make(map[string]struct{})
	pred := filter.pred
	add := func(proj string) {
		p := strings.TrimSpace(proj)
		if p == "" || !filter.allowsProject(p) || !pred.allowsProjectForLiveFill(p) {
			return
		}

		low := strings.ToLower(p)
		if _, dup := seen[low]; dup {
			return
		}

		seen[low] = struct{}{}
		out = append(out, p)
	}

	known := s.ListProjects()
	if len(parsed.segments) == 2 {
		// On 2-segment queries (seg0.seg1), only treat seg0 as a project if it
		// is already a known project (never probe a dataset name as a GCP project).
		seg0 := parsed.segments[0]
		for _, p := range known {
			if strings.EqualFold(p, seg0) {
				add(p)
			}
		}

		return out
	}

	for _, p := range req.Projects {
		add(p)
	}

	for _, p := range req.PriorityProjects {
		add(p)
	}

	add(s.opts.DefaultProject)

	if len(parsed.segments) == 1 {
		addMatchingProjects(known, parsed.segments[0], add)
	} else if term, idx := selectLongestTerm(pred.any.must); idx >= 0 {
		addMatchingProjects(known, term, add)
	}

	// For 1-segment or predicate queries, also allow filling remaining uncached
	// known projects that satisfy Predicate.Project up to maxLiveProjectFills.
	for _, p := range known {
		add(p)
	}

	return out
}

func addMatchingProjects(known []string, term string, add func(string)) {
	allowSub := len(term) >= minSubstringSearchLen
	for _, p := range known {
		if matchesSearchTerm(p, "", term, allowSub) {
			add(p)
		}
	}

	if matcher := newFuzzyMatcher(term); matcher != nil {
		for _, p := range known {
			if matcher.matches(p) {
				add(p)
			}
		}
	}
}

func (s *Store) fillUncachedDatasets(
	ctx context.Context,
	req SearchRequest,
	parsed parsedSearchQuery,
	filter searchFilter,
	budget *liveSearchBudget,
) {
	candidates := s.candidateDatasetsForLiveFill(req, parsed, filter)
	for _, ds := range candidates {
		if !budget.canCall() || budget.datasetUsed >= maxLiveDatasetFills || ctx.Err() != nil {
			return
		}

		if ds.Project == "" || ds.Dataset == "" || isTempDataset(ds.Dataset) {
			continue
		}

		if !filter.allowsProject(ds.Project) || s.TableListCached(ds.Project, ds.Dataset) || s.isProjectVPCBlocked(ds.Project) {
			continue
		}

		s.liveFetchTableList(ctx, ds.Project, ds.Dataset, budget)
	}
}

func (s *Store) candidateDatasetsForLiveFill(req SearchRequest, parsed parsedSearchQuery, filter searchFilter) []DatasetRef {
	var out []DatasetRef
	seen := make(map[string]struct{})
	pred := filter.pred
	add := func(ref DatasetRef) {
		p := strings.TrimSpace(ref.Project)
		d := strings.TrimSpace(ref.Dataset)
		if p == "" || d == "" || isTempDataset(d) || !filter.allowsProject(p) ||
			!pred.allowsProjectForLiveFill(p) || !pred.allowsDatasetForLiveFill(d) {
			return
		}

		key := strings.ToLower(p) + "." + strings.ToLower(d)
		if _, dup := seen[key]; dup {
			return
		}

		seen[key] = struct{}{}
		out = append(out, DatasetRef{Project: p, Dataset: d})
	}

	for _, ref := range req.PriorityDatasets {
		if len(parsed.segments) == 2 && !strings.EqualFold(ref.Dataset, parsed.segments[0]) {
			continue
		}
		add(ref)
	}

	known := s.knownDatasetsForLiveFill(req, parsed, filter)
	for _, ref := range known {
		add(ref)
	}

	return out
}

func (s *Store) knownDatasetsForLiveFill(req SearchRequest, parsed parsedSearchQuery, filter searchFilter) []DatasetRef {
	var ordinaryMatched, fuzzyMatched, fallback []DatasetRef
	var matcher *fuzzyMatcher
	if len(parsed.segments) == 1 {
		matcher = newFuzzyMatcher(parsed.segments[0])
	} else if parsed.empty() {
		if term, ok := filter.pred.fuzzyTerm(); ok {
			matcher = newFuzzyMatcher(term)
		}
	}

	consider := func(proj, ds string) {
		switch matchDatasetForLiveFill(proj, ds, req, parsed, filter.pred, s.opts.DefaultProject, matcher) {
		case 3:
			ordinaryMatched = append(ordinaryMatched, DatasetRef{Project: proj, Dataset: ds})
		case 2:
			fuzzyMatched = append(fuzzyMatched, DatasetRef{Project: proj, Dataset: ds})
		case 1:
			fallback = append(fallback, DatasetRef{Project: proj, Dataset: ds})
		}
	}

	s.forEachMemoryDataset(consider)

	if s.disk != nil {
		var refs []DatasetRef
		if filter.pred.empty() {
			refs = s.disk.listKnownDatasetRefs(maxLiveDatasetFills * 8)
		} else {
			refs = s.disk.listKnownDatasetRefsMatching(filter.pred, maxLiveDatasetFills*8)
		}
		for _, ref := range refs {
			consider(ref.Project, ref.Dataset)
		}
	}

	out := make([]DatasetRef, 0, len(ordinaryMatched)+len(fuzzyMatched)+len(fallback))
	out = append(out, ordinaryMatched...)
	out = append(out, fuzzyMatched...)

	return append(out, fallback...)
}

func (s *Store) forEachMemoryDataset(fn func(proj, ds string)) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	for projLower, entry := range s.datasetLists {
		if len(entry.summaries) > 0 {
			for _, ds := range entry.summaries {
				fn(ds.Ref.Project, ds.Ref.Dataset)
			}

			continue
		}

		for _, ds := range entry.datasets {
			fn(projLower, ds)
		}
	}
}

func matchDatasetForLiveFill(proj, ds string, req SearchRequest, parsed parsedSearchQuery, pred compiledSearchPredicate, defaultProject string, matcher *fuzzyMatcher) int {
	if proj == "" || ds == "" || isTempDataset(ds) ||
		!pred.allowsProjectForLiveFill(proj) || !pred.allowsDatasetForLiveFill(ds) {
		return 0
	}

	switch len(parsed.segments) {
	case 3:
		if strings.EqualFold(proj, parsed.segments[0]) && strings.EqualFold(ds, parsed.segments[1]) {
			return 3
		}
	case 2:
		if strings.EqualFold(ds, parsed.segments[0]) {
			return 3
		}
	case 1:
		return matchDatasetForSingleTermLiveFill(proj, ds, parsed.segments[0], req, defaultProject, matcher)
	default:
		return matchDatasetForPredicateLiveFill(proj, ds, req, pred, defaultProject, matcher)
	}

	return 0
}

func matchDatasetForSingleTermLiveFill(proj, ds, term string, req SearchRequest, defaultProject string, matcher *fuzzyMatcher) int {
	if matchesSearchTerm(ds, "", term, len(term) >= minSubstringSearchLen) {
		return 3
	}
	if matcher != nil && matcher.matches(ds) {
		return 2
	}
	if isPreferredLiveProject(proj, req, defaultProject) {
		return 1
	}

	return 0
}

func matchDatasetForPredicateLiveFill(proj, ds string, req SearchRequest, pred compiledSearchPredicate, defaultProject string, matcher *fuzzyMatcher) int {
	if len(pred.dataset.must) > 0 {
		return 3
	}
	for _, term := range pred.any.must {
		if containsFoldLower(ds, term) {
			return 3
		}
	}
	if matcher != nil && matcher.matches(ds) {
		return 2
	}
	if len(pred.project.must) > 0 || isPreferredLiveProject(proj, req, defaultProject) {
		return 1
	}

	return 0
}

func isPreferredLiveProject(project string, req SearchRequest, defaultProject string) bool {
	if defaultProject != "" && strings.EqualFold(project, defaultProject) {
		return true
	}

	for _, p := range req.Projects {
		if strings.EqualFold(project, p) {
			return true
		}
	}

	for _, p := range req.PriorityProjects {
		if strings.EqualFold(project, p) {
			return true
		}
	}

	return false
}

func (s *Store) hasKnownDatasetNamed(dataset string) bool {
	lower := strings.ToLower(dataset)

	s.mu.RLock()
	for _, entry := range s.datasetLists {
		for _, ds := range entry.datasets {
			if strings.ToLower(ds) == lower {
				s.mu.RUnlock()

				return true
			}
		}
	}
	s.mu.RUnlock()

	if s.disk != nil {
		return s.disk.hasDatasetNamed(lower)
	}

	return false
}

func (s *Store) liveFetchDatasetList(ctx context.Context, project string, budget *liveSearchBudget) {
	negKey := "list:datasets:" + strings.ToLower(project)
	if s.isInNegativeBackoff(negKey) {
		return
	}

	budget.totalUsed++
	budget.projectUsed++
	budget.result.madeRemoteCall = true

	fetchStarted := s.fetchStartTime()
	page, err := s.rest.ListDatasetSummaries(ctx, project)
	if err != nil {
		s.handleLiveSearchError(negKey, project, err, budget)

		return
	}

	names := make([]string, 0, len(page.Datasets))
	for _, ds := range page.Datasets {
		if ds.Ref.Dataset != "" {
			names = append(names, ds.Ref.Dataset)
		}
	}
	slices.Sort(names)

	partial := len(page.Unreachable) > 0 || page.Truncated
	key := strings.ToLower(project)

	s.mu.Lock()
	delete(s.negCache, negKey)
	s.putDatasetListLocked(key, names, page.Datasets, fetchStarted, partial)
	s.mu.Unlock()

	if s.disk != nil {
		s.disk.putDatasetListSummaries(project, page.Datasets, partial, fetchStarted)
		s.healVPCBlockedIfNeeded(project, fetchStarted)
	}

	budget.result.anySucceeded = true
}

func (s *Store) liveFetchTableList(ctx context.Context, project, dataset string, budget *liveSearchBudget) {
	negKey := "list:tables:" + strings.ToLower(project+"."+dataset)
	if s.isInNegativeBackoff(negKey) {
		return
	}

	budget.totalUsed++
	budget.datasetUsed++
	budget.result.madeRemoteCall = true

	fetchStarted := s.fetchStartTime()
	page, err := s.rest.listTablesPage(ctx, project, dataset)
	if err != nil {
		s.handleLiveSearchError(negKey, project, err, budget)

		return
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

	budget.result.anySucceeded = true
}

func (s *Store) handleLiveSearchError(negKey, project string, err error, budget *liveSearchBudget) {
	if budget.result.err == nil && !errors.Is(err, context.Canceled) {
		budget.result.err = err
	}

	if errors.Is(err, ErrRateLimited) {
		budget.rateLimited = true
		s.tripLiveSearchRateLimit()

		return
	}

	if !errors.Is(err, context.Canceled) {
		s.recordListFetchError(negKey, project, err)
	}
}

func (c *diskCache) listKnownDatasetRefs(limit int) []DatasetRef {
	return c.listKnownDatasetRefsMatching(compiledSearchPredicate{}, limit)
}

func (c *diskCache) listKnownDatasetRefsMatching(pred compiledSearchPredicate, limit int) []DatasetRef {
	if limit <= 0 {
		return nil
	}

	db, release, err := c.acquireDB(false)
	if err != nil {
		return nil
	}
	defer release()

	var (
		b    strings.Builder
		args []any
	)
	b.WriteString(`SELECT project, dataset FROM dataset_list_entry_cache WHERE dataset_lower NOT LIKE '\_%' ESCAPE '\'`)
	appendTextFilterSQL(&b, &args, pred.project, "project_lower", "", -1)
	appendTextFilterSQL(&b, &args, pred.dataset, "dataset_lower", "", -1)
	for _, term := range pred.any.mustNot {
		b.WriteString(` AND instr(project_lower, ?) = 0 AND instr(dataset_lower, ?) = 0`)
		args = append(args, term, term)
	}
	b.WriteString(` ORDER BY fetched_at DESC LIMIT ?`)
	args = append(args, limit)

	ctx := diskReadContext()
	rows, err := db.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()

	var out []DatasetRef
	for rows.Next() {
		var proj, ds string
		if scanErr := rows.Scan(&proj, &ds); scanErr == nil && proj != "" && ds != "" {
			out = append(out, DatasetRef{Project: proj, Dataset: ds})
		}
	}

	if rows.Err() != nil {
		return nil
	}

	return out
}

func (c *diskCache) hasDatasetNamed(datasetLower string) bool {
	db, release, err := c.acquireDB(false)
	if err != nil {
		return false
	}
	defer release()

	var one int
	err = db.QueryRowContext(
		diskReadContext(),
		`SELECT 1 FROM dataset_list_entry_cache WHERE dataset_lower = ? LIMIT 1`,
		datasetLower,
	).Scan(&one)

	return err == nil
}
