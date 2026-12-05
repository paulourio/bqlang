package catalog

import (
	"cmp"
	"strings"
	"time"
	"unicode/utf8"
)

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}

	return b
}

func asciiEqualFoldLower(s, lowerTarget string) bool {
	if len(s) != len(lowerTarget) {
		return false
	}

	for i := range len(s) {
		if asciiLowerByte(s[i]) != lowerTarget[i] {
			return false
		}
	}

	return true
}

func hasPrefixFoldLower(s, lowerPrefix string) bool {
	n := len(lowerPrefix)
	if n == 0 {
		return true
	}

	if len(s) >= n {
		allASCII := true
		for i := range n {
			sb := s[i]
			pb := lowerPrefix[i]
			if sb >= utf8.RuneSelf || pb >= utf8.RuneSelf {
				allASCII = false

				break
			}

			if asciiLowerByte(sb) != pb {
				return false
			}
		}

		if allASCII {
			return true
		}
	} else if isASCII(s) && isASCII(lowerPrefix) {
		return false
	}

	return strings.HasPrefix(strings.ToLower(s), lowerPrefix)
}

func equalFoldLower(s, lowerTarget string) bool {
	if len(s) == len(lowerTarget) && isASCII(s) && isASCII(lowerTarget) {
		return asciiEqualFoldLower(s, lowerTarget)
	}

	if isASCII(s) && isASCII(lowerTarget) {
		return false
	}

	return strings.ToLower(s) == lowerTarget
}

func containsFoldLower(s, lowerSub string) bool {
	n := len(lowerSub)
	if n == 0 {
		return true
	}

	if !isASCII(s) || !isASCII(lowerSub) {
		return strings.Contains(strings.ToLower(s), lowerSub)
	}

	if len(s) < n {
		return false
	}

	first := lowerSub[0]
	limit := len(s) - n
	for i := 0; i <= limit; i++ {
		if asciiLowerByte(s[i]) != first {
			continue
		}

		if asciiEqualFoldLower(s[i+1:i+n], lowerSub[1:]) {
			return true
		}
	}

	return false
}

func containsSepFoldLower(s, lowerTerm string) bool {
	n := len(lowerTerm)
	if n == 0 {
		return true
	}

	if !isASCII(s) || !isASCII(lowerTerm) {
		lower := strings.ToLower(s)

		return strings.Contains(lower, "_"+lowerTerm) || strings.Contains(lower, "-"+lowerTerm)
	}

	if len(s) < n+1 {
		return false
	}

	first := lowerTerm[0]
	limit := len(s) - n
	for i := 1; i <= limit; i++ {
		prev := s[i-1]
		if prev != '_' && prev != '-' {
			continue
		}

		if asciiLowerByte(s[i]) == first && asciiEqualFoldLower(s[i+1:i+n], lowerTerm[1:]) {
			return true
		}
	}

	return false
}

// compareFoldLower compares strings.ToLower(s) against already-lowercased
// lowerTarget with zero allocations for ASCII inputs.
func compareFoldLower(s, lowerTarget string) int {
	n := min(len(s), len(lowerTarget))
	for i := range n {
		sb := s[i]
		tb := lowerTarget[i]
		if sb >= utf8.RuneSelf || tb >= utf8.RuneSelf {
			return strings.Compare(strings.ToLower(s), lowerTarget)
		}

		lb := asciiLowerByte(sb)
		if lb != tb {
			if lb < tb {
				return -1
			}

			return 1
		}
	}

	if len(s) == len(lowerTarget) {
		return 0
	}

	if !isASCII(s[n:]) || !isASCII(lowerTarget[n:]) {
		return strings.Compare(strings.ToLower(s), lowerTarget)
	}

	if len(s) < len(lowerTarget) {
		return -1
	}

	return 1
}

// matchAndRankSearchTerm matches name/friendlyName against lowercased term and
// computes the exact same tier as searchHitRank with zero allocations on ASCII.
func matchAndRankSearchTerm(name, friendlyName, term string, allowSub bool) (int, bool) {
	if term == "" {
		return 1, true
	}

	if hasPrefixFoldLower(name, term) {
		if equalFoldLower(name, term) {
			return 0, true
		}

		return 1, true
	}

	if !allowSub {
		return 0, false
	}

	if containsFoldLower(name, term) {
		if containsSepFoldLower(name, term) {
			return 2, true
		}

		return 3, true
	}

	if friendlyName != "" && containsFoldLower(friendlyName, term) {
		return 4, true
	}

	return 0, false
}

// memPlainCandidate is a warm-memory plain table retained in memPlainTopK.
type memPlainCandidate struct {
	hit      SearchHit
	tier     int
	priority int
	nameLow  string
	projLow  string
	dsLow    string
}

// memPlainTopK maintains a bounded max-heap of at most maxSize best-ranked
// warm plain tables from s.tableLists, matching finalize's exact total order
// while rejecting non-qualifying rows with zero allocations.
type memPlainTopK struct {
	maxSize   int
	items     []memPlainCandidate
	byKey     map[searchHitKey]int
	truncated bool
}

func newMemPlainTopK(maxSize int) memPlainTopK {
	if maxSize <= 0 {
		maxSize = defaultSearchCachedLimit
	}

	return memPlainTopK{maxSize: maxSize}
}

func (h *memPlainTopK) offer(
	tier, prio int,
	projLow, dsLow string,
	hit SearchHit,
) {
	if len(h.items) >= h.maxSize {
		c := compareCandidateAgainstWorst(tier, prio, hit.Name, projLow, dsLow, h.items[0])
		if c > 0 {
			h.truncated = true

			return
		}
	}

	nameLow := strings.ToLower(hit.Name)
	key := searchHitKey{
		kind:    SearchKindTable,
		project: projLow,
		dataset: dsLow,
		name:    nameLow,
	}

	if h.byKey == nil {
		h.byKey = make(map[searchHitKey]int, min(h.maxSize, 64))
	}

	if idx, exists := h.byKey[key]; exists {
		h.items[idx].hit = mergeSearchHits(h.items[idx].hit, hit)

		return
	}

	cand := memPlainCandidate{
		hit:      hit,
		tier:     tier,
		priority: prio,
		nameLow:  nameLow,
		projLow:  projLow,
		dsLow:    dsLow,
	}

	if len(h.items) < h.maxSize {
		idx := len(h.items)
		h.items = append(h.items, cand)
		h.byKey[key] = idx
		h.siftUp(idx)

		return
	}

	// Replace worst element at root (index 0) and restore max-heap invariant.
	evicted := h.items[0]
	delete(h.byKey, searchHitKey{
		kind:    SearchKindTable,
		project: evicted.projLow,
		dataset: evicted.dsLow,
		name:    evicted.nameLow,
	})
	h.items[0] = cand
	h.byKey[key] = 0
	h.truncated = true
	h.siftDown(0)
}

func (h *memPlainTopK) siftUp(i int) {
	for i > 0 {
		parent := (i - 1) / 2
		if compareMemPlain(h.items[i], h.items[parent]) <= 0 {
			return
		}

		h.swap(i, parent)
		i = parent
	}
}

func (h *memPlainTopK) siftDown(i int) {
	n := len(h.items)
	for {
		left := 2*i + 1
		if left >= n {
			return
		}

		worst := left
		if right := left + 1; right < n && compareMemPlain(h.items[right], h.items[left]) > 0 {
			worst = right
		}

		if compareMemPlain(h.items[worst], h.items[i]) <= 0 {
			return
		}

		h.swap(i, worst)
		i = worst
	}
}

func (h *memPlainTopK) swap(i, j int) {
	h.items[i], h.items[j] = h.items[j], h.items[i]
	h.byKey[memPlainKey(h.items[i])] = i
	h.byKey[memPlainKey(h.items[j])] = j
}

func memPlainKey(c memPlainCandidate) searchHitKey {
	return searchHitKey{
		kind:    SearchKindTable,
		project: c.projLow,
		dataset: c.dsLow,
		name:    c.nameLow,
	}
}

func (h *memPlainTopK) flushTo(acc *searchAccumulator) {
	if h.truncated {
		acc.truncated = true
	}

	for _, c := range h.items {
		acc.addWithKey(memPlainKey(c), c.hit)
	}
}

func compareMemPlain(a, b memPlainCandidate) int {
	if c := cmp.Compare(a.tier, b.tier); c != 0 {
		return c
	}

	if c := cmp.Compare(a.priority, b.priority); c != 0 {
		return c
	}

	if c := strings.Compare(a.nameLow, b.nameLow); c != 0 {
		return c
	}

	if c := strings.Compare(a.projLow, b.projLow); c != 0 {
		return c
	}

	if c := strings.Compare(a.dsLow, b.dsLow); c != 0 {
		return c
	}

	return strings.Compare(a.hit.Name, b.hit.Name)
}

func compareCandidateAgainstWorst(
	tier, prio int,
	rawName, projLow, dsLow string,
	worst memPlainCandidate,
) int {
	if c := cmp.Compare(tier, worst.tier); c != 0 {
		return c
	}

	if c := cmp.Compare(prio, worst.priority); c != 0 {
		return c
	}

	if c := compareFoldLower(rawName, worst.nameLow); c != 0 {
		return c
	}

	if c := strings.Compare(projLow, worst.projLow); c != 0 {
		return c
	}

	if c := strings.Compare(dsLow, worst.dsLow); c != 0 {
		return c
	}

	return strings.Compare(rawName, worst.hit.Name)
}

type memShardGroup struct {
	project      string
	dataset      string
	projLow      string
	dsLow        string
	baseName     string
	baseLow      string
	newestShard  string
	friendlyName string
	count        int
	latestFetch  time.Time
	hasStatic    bool
}

type memTableCollector struct {
	store         *Store
	acc           *searchAccumulator
	filter        searchFilter
	projFilter    string
	dsFilter      string
	tblTerm       string
	allowSub      bool
	now           time.Time
	groups        map[shardBucketKey]*memShardGroup
	seenMemShards map[searchHitKey]struct{}
	plainTopK     memPlainTopK
}

type memDatasetScope struct {
	rawProj string
	rawDS   string
	projLow string
	dsLow   string
	prio    int
	ok      bool
	valid   bool
}

func (s *Store) collectMemoryTableHitsLocked(
	acc *searchAccumulator,
	parsed parsedSearchQuery,
	filter searchFilter,
	capLimit int,
	now time.Time,
) {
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
		plainTopK:  newMemPlainTopK(capLimit),
	}

	for _, entry := range s.mem {
		if entry.meta != nil {
			c.visitMemEntry(entry.meta.Ref, entry.meta.Type, entry.meta.FriendlyName, entry.fetchedAt, entry.static)
		}
	}

	for _, entry := range s.tableLists {
		c.visitTableListEntry(entry)
	}

	c.plainTopK.flushTo(acc)
	c.flushGroups()
}

func (c *memTableCollector) visitMemEntry(
	ref TableRef,
	tblType TableType,
	friendly string,
	fetchedAt time.Time,
	static bool,
) {
	if !c.matchesScope(ref) {
		return
	}

	projLow := strings.ToLower(ref.Project)
	if !c.filter.allowsProjectLower(projLow) {
		return
	}

	if tblType == "" {
		tblType = TableTypeTable
	}

	if c.filter.collapseShards {
		if base := shardBaseOf(ref.Table, tblType); base != "" {
			if !matchesSearchTerm(base, friendly, c.tblTerm, c.allowSub) {
				return
			}

			dsLow := strings.ToLower(ref.Dataset)
			tblLow := strings.ToLower(ref.Table)
			if c.seenMemShards == nil {
				c.seenMemShards = make(map[searchHitKey]struct{}, 8)
			}

			shardKey := searchHitKey{project: projLow, dataset: dsLow, name: tblLow}
			if _, dup := c.seenMemShards[shardKey]; dup {
				return
			}
			c.seenMemShards[shardKey] = struct{}{}
			c.addShard(ref, projLow, dsLow, base, friendly, fetchedAt, static, true)

			return
		}
	}

	if !c.filter.allowsKind(SearchKindTable) || !matchesSearchTerm(ref.Table, friendly, c.tblTerm, c.allowSub) {
		return
	}

	dsLow := strings.ToLower(ref.Dataset)
	c.acc.addWithKey(searchHitKey{
		kind:    SearchKindTable,
		project: projLow,
		dataset: dsLow,
		name:    strings.ToLower(ref.Table),
	}, SearchHit{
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

func (c *memTableCollector) visitTableListEntry(entry tableListCacheEntry) {
	if len(entry.tables) == 0 {
		return
	}

	var (
		scope     memDatasetScope
		staleDone bool
		staleVal  bool
	)

	allowPlain := c.filter.allowsKind(SearchKindTable)
	for _, ts := range entry.tables {
		if ts.Ref.Table == "" {
			continue
		}

		if !scope.valid || ts.Ref.Project != scope.rawProj || ts.Ref.Dataset != scope.rawDS {
			scope = c.evalDatasetScope(ts.Ref.Project, ts.Ref.Dataset)
			staleDone = false
		}

		if !scope.ok {
			continue
		}

		c.visitTableListSummary(ts, scope, entry.loadedAt, allowPlain, &staleDone, &staleVal)
	}
}

func (c *memTableCollector) visitTableListSummary(
	ts TableSummary,
	scope memDatasetScope,
	loadedAt time.Time,
	allowPlain bool,
	staleDone, staleVal *bool,
) {
	tblType := ts.Type
	if tblType == "" {
		tblType = TableTypeTable
	}

	if c.filter.collapseShards {
		if base := shardBaseOf(ts.Ref.Table, tblType); base != "" {
			c.visitTableListShard(ts, scope, base, loadedAt)

			return
		}
	}

	if !allowPlain {
		return
	}

	tier, matched := matchAndRankSearchTerm(ts.Ref.Table, ts.FriendlyName, c.tblTerm, c.allowSub)
	if !matched {
		return
	}

	if !*staleDone {
		*staleVal = c.acc.isHitStale(ts.Ref.Project, ts.Ref.Dataset, loadedAt, c.now)
		*staleDone = true
	}

	c.plainTopK.offer(tier, scope.prio, scope.projLow, scope.dsLow, SearchHit{
		Kind:         SearchKindTable,
		Project:      ts.Ref.Project,
		Dataset:      ts.Ref.Dataset,
		Name:         ts.Ref.Table,
		TableType:    tblType,
		FriendlyName: ts.FriendlyName,
		Stale:        *staleVal,
		Source:       SearchSourceMemory,
	})
}

func (c *memTableCollector) visitTableListShard(
	ts TableSummary,
	scope memDatasetScope,
	base string,
	loadedAt time.Time,
) {
	if !matchesSearchTerm(base, ts.FriendlyName, c.tblTerm, c.allowSub) {
		return
	}

	isDuplicate := false
	if len(c.seenMemShards) > 0 {
		_, isDuplicate = c.seenMemShards[searchHitKey{
			project: scope.projLow,
			dataset: scope.dsLow,
			name:    strings.ToLower(ts.Ref.Table),
		}]
	}

	c.addShard(ts.Ref, scope.projLow, scope.dsLow, base, ts.FriendlyName, loadedAt, false, !isDuplicate)
}

func (c *memTableCollector) evalDatasetScope(project, dataset string) memDatasetScope {
	scope := memDatasetScope{
		rawProj: project,
		rawDS:   dataset,
		valid:   true,
	}

	if isTempDataset(dataset) {
		return scope
	}

	if c.projFilter != "" && !equalFoldLower(project, c.projFilter) {
		return scope
	}

	if c.dsFilter != "" && !equalFoldLower(dataset, c.dsFilter) {
		return scope
	}

	projLow := strings.ToLower(project)
	if !c.filter.allowsProjectLower(projLow) {
		return scope
	}

	dsLow := strings.ToLower(dataset)
	scope.projLow = projLow
	scope.dsLow = dsLow
	scope.prio = c.filter.priorityOf(projLow, dsLow)
	scope.ok = true

	return scope
}

func (c *memTableCollector) matchesScope(ref TableRef) bool {
	if ref.Table == "" || isTempDataset(ref.Dataset) {
		return false
	}

	if c.projFilter != "" && !equalFoldLower(ref.Project, c.projFilter) {
		return false
	}

	return c.dsFilter == "" || equalFoldLower(ref.Dataset, c.dsFilter)
}

func (c *memTableCollector) addShard(
	ref TableRef,
	projLow, dsLow, base, friendly string,
	fetchedAt time.Time,
	static, countShard bool,
) {
	baseLow := strings.ToLower(base)
	gKey := shardBucketKey{project: projLow, dataset: dsLow, base: baseLow}
	if c.groups == nil {
		c.groups = make(map[shardBucketKey]*memShardGroup, 16)
	}

	g, ok := c.groups[gKey]
	if !ok {
		g = &memShardGroup{
			project:      ref.Project,
			dataset:      ref.Dataset,
			projLow:      projLow,
			dsLow:        dsLow,
			baseName:     base,
			baseLow:      baseLow,
			newestShard:  ref.Table,
			friendlyName: friendly,
			latestFetch:  fetchedAt,
			hasStatic:    static,
		}
		c.groups[gKey] = g
	}

	if countShard {
		g.count++
	}

	if ref.Table > g.newestShard {
		g.newestShard = ref.Table
	}

	if g.friendlyName == "" && friendly != "" {
		g.friendlyName = friendly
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
			c.acc.addWithKey(searchHitKey{
				kind:    SearchKindShardGroup,
				project: g.projLow,
				dataset: g.dsLow,
				name:    g.baseLow,
			}, SearchHit{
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

		c.acc.addWithKey(searchHitKey{
			kind:    SearchKindTable,
			project: g.projLow,
			dataset: g.dsLow,
			name:    strings.ToLower(g.newestShard),
		}, SearchHit{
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
