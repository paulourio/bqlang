package catalog

import (
	"cmp"
	"math/bits"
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

func hasNonASCII(s string) bool {
	for ; len(s) >= 8; s = s[8:] {
		w := uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
			uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56
		if w&0x8080808080808080 != 0 {
			return true
		}
	}
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return true
		}
	}

	return false
}

func equalFoldLower(s, lowerTarget string) bool {
	if len(s) != len(lowerTarget) {
		if hasNonASCII(s) {
			return strings.ToLower(s) == lowerTarget
		}

		return false
	}

	for i := range len(s) {
		sb := s[i]
		tb := lowerTarget[i]
		if (sb | tb) >= utf8.RuneSelf {
			return strings.ToLower(s) == lowerTarget
		}
		if asciiLowerByte(sb) != tb {
			return false
		}
	}

	return true
}

func evalFoldMatchAt(s, rest string, pos int, wantSep bool) (tier int, done, nonASCII bool) {
	if len(s)-pos-1 < len(rest) {
		return 0, false, false
	}
	tail := s[pos+1:]
	for j := range len(rest) {
		sb := tail[j]
		if sb >= utf8.RuneSelf {
			return 0, false, true
		}
		if asciiLowerByte(sb) != rest[j] {
			return 0, false, false
		}
	}
	if wantSep && pos > 0 && (s[pos-1] == '_' || s[pos-1] == '-') {
		return 2, true, false
	}

	return 3, !wantSep, false
}

// findFoldLowerASCII scans s in 8-byte SWAR chunks for case-insensitive matches
// of pure-ASCII lowerSub. When wantSep is true, it returns tier 2 if any match
// is preceded by '_' or '-', or tier 3 if only unseparated matches exist.
// If s contains any non-ASCII byte before a conclusive result, nonASCII is true.
func findFoldLowerASCII(s, lowerSub string, wantSep bool) (tier int, nonASCII bool) {
	first := lowerSub[0]
	rest := lowerSub[1:]
	mask := uint64(first|0x20) * 0x0101010101010101
	limit := len(s) - len(lowerSub)
	bestTier := 0

	i := 0
	for rem := s; len(rem) >= 8; rem = rem[8:] {
		w := uint64(rem[0]) | uint64(rem[1])<<8 | uint64(rem[2])<<16 | uint64(rem[3])<<24 |
			uint64(rem[4])<<32 | uint64(rem[5])<<40 | uint64(rem[6])<<48 | uint64(rem[7])<<56
		if w&0x8080808080808080 != 0 {
			return 0, true
		}
		if i <= limit {
			x := (w | 0x2020202020202020) ^ mask
			for hit := (x - 0x0101010101010101) &^ x & 0x8080808080808080; hit != 0; hit &= hit - 1 {
				off := bits.TrailingZeros64(hit) >> 3
				pos := i + off
				if off < 8 && pos <= limit && asciiLowerByte(rem[off]) == first {
					t, done, bad := evalFoldMatchAt(s, rest, pos, wantSep)
					if bad || done {
						return t, bad
					}
					bestTier = max(bestTier, t)
				}
			}
		}
		i += 8
	}

	return findFoldLowerASCIITail(s, first, rest, i, limit, bestTier, wantSep)
}

func findFoldLowerASCIITail(s string, first byte, rest string, i, limit, bestTier int, wantSep bool) (tier int, nonASCII bool) {
	for ; i < len(s); i++ {
		b := s[i]
		if b >= utf8.RuneSelf {
			return 0, true
		}
		if i <= limit && asciiLowerByte(b) == first {
			t, done, bad := evalFoldMatchAt(s, rest, i, wantSep)
			if bad || done {
				return t, bad
			}
			bestTier = max(bestTier, t)
		}
	}

	return bestTier, false
}

func containsFoldLower(s, lowerSub string) bool {
	n := len(lowerSub)
	if n == 0 {
		return true
	}
	if len(s) < n || hasNonASCII(lowerSub) {
		if hasNonASCII(s) {
			return strings.Contains(strings.ToLower(s), lowerSub)
		}

		return false
	}

	tier, nonASCII := findFoldLowerASCII(s, lowerSub, false)
	if nonASCII {
		return strings.Contains(strings.ToLower(s), lowerSub)
	}

	return tier != 0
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

func rankSubstringFoldLower(name, term string) (int, bool) {
	if len(name) >= len(term) && !hasNonASCII(term) {
		tier, nonASCII := findFoldLowerASCII(name, term, true)
		if !nonASCII {
			return tier, tier != 0
		}
	} else if !hasNonASCII(name) {
		return 0, false
	}

	lower := strings.ToLower(name)
	if !strings.Contains(lower, term) {
		return 0, false
	}
	if strings.Contains(lower, "_"+term) || strings.Contains(lower, "-"+term) {
		return 2, true
	}

	return 3, true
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

	if tier, ok := rankSubstringFoldLower(name, term); ok {
		return tier, true
	}

	if friendlyName != "" && containsFoldLower(friendlyName, term) {
		return 4, true
	}

	return 0, false
}

// searchCandidate is a ranked hit retained in searchTopK.
type searchCandidate struct {
	hit      SearchHit
	meta     searchHitMeta
	tier     int
	priority int
	nameLow  string
	projLow  string
	dsLow    string
}

// searchTopK keeps the best hits of one kind in a bounded max-heap.
// Its order matches finalize within that kind.
type searchTopK struct {
	maxSize    int
	items      []searchCandidate
	byKey      map[searchHitKey]int
	uniqueKeys bool
	truncated  bool
}

func newSearchTopK(maxSize int) searchTopK {
	if maxSize <= 0 {
		maxSize = defaultSearchCachedLimit
	}

	return searchTopK{maxSize: maxSize}
}

// newUniqueSearchTopK creates a top-K heap whose inputs are already
// case-insensitively deduplicated per dataset, avoiding byKey hash maps.
func newUniqueSearchTopK(maxSize int) searchTopK {
	if maxSize <= 0 {
		maxSize = defaultSearchCachedLimit
	}

	return searchTopK{maxSize: maxSize, uniqueKeys: true}
}

func (h *searchTopK) canRejectUnique(tier, prio int, rawName, projLow, dsLow string) bool {
	if !h.uniqueKeys || h.maxSize <= 0 || len(h.items) < h.maxSize {
		return false
	}
	worst := &h.items[0]
	if tier > worst.tier || (tier == worst.tier && compareCandidateAgainstWorst(tier, prio, rawName, projLow, dsLow, worst) > 0) {
		h.truncated = true

		return true
	}

	return false
}

func lowerASCIIInto(dst *[256]byte, s string) (n int, hasUpper, nonASCII bool) {
	n = len(s)
	if n > len(dst) {
		return 0, false, true
	}
	for i := range n {
		b := s[i]
		if b >= utf8.RuneSelf {
			return 0, false, true
		}
		if b >= 'A' && b <= 'Z' {
			hasUpper = true
			b += 'a' - 'A'
		}
		dst[i] = b
	}

	return n, hasUpper, false
}

func (h *searchTopK) offer(
	tier, prio int,
	projLow, dsLow string,
	hit SearchHit,
	meta searchHitMeta,
) {
	var (
		buf      [256]byte
		nameLow  string
		idx      int
		exists   bool
		asciiLen int
		hasUpper bool
		nonASCII bool
	)
	if !h.uniqueKeys && len(h.byKey) > 0 {
		asciiLen, hasUpper, nonASCII = lowerASCIIInto(&buf, hit.Name)
		switch {
		case nonASCII:
			nameLow = strings.ToLower(hit.Name)
			idx, exists = h.byKey[searchHitKey{kind: hit.Kind, project: projLow, dataset: dsLow, name: nameLow}]
		case !hasUpper:
			nameLow = hit.Name
			idx, exists = h.byKey[searchHitKey{kind: hit.Kind, project: projLow, dataset: dsLow, name: nameLow}]
		default:
			idx, exists = h.byKey[searchHitKey{kind: hit.Kind, project: projLow, dataset: dsLow, name: string(buf[:asciiLen])}]
		}
	}

	if !exists && h.maxSize > 0 && len(h.items) >= h.maxSize {
		worst := &h.items[0]
		if tier > worst.tier || (tier == worst.tier && compareCandidateAgainstWorst(tier, prio, hit.Name, projLow, dsLow, worst) > 0) {
			h.truncated = true

			return
		}
	}

	// Listings lend us their labels until we decide to keep the hit.
	hit.Labels = cloneLabels(hit.Labels)
	if exists {
		h.mergeExisting(idx, tier, hit, meta)

		return
	}

	if nameLow == "" && hit.Name != "" {
		if asciiLen > 0 && hasUpper {
			nameLow = string(buf[:asciiLen])
		} else {
			nameLow = strings.ToLower(hit.Name)
		}
	}

	key := searchHitKey{
		kind:    hit.Kind,
		project: projLow,
		dataset: dsLow,
		name:    nameLow,
	}

	cand := searchCandidate{
		hit:      hit,
		meta:     meta,
		tier:     tier,
		priority: prio,
		nameLow:  nameLow,
		projLow:  projLow,
		dsLow:    dsLow,
	}
	h.pushOrReplace(key, cand)
}

func (h *searchTopK) pushOrReplace(key searchHitKey, cand searchCandidate) {
	if !h.uniqueKeys && h.byKey == nil {
		h.byKey = make(map[searchHitKey]int, min(h.maxSize, 64))
	}

	if len(h.items) < h.maxSize || len(h.items) == 0 {
		idx := len(h.items)
		h.items = append(h.items, cand)
		if !h.uniqueKeys {
			h.byKey[key] = idx
		}
		h.siftUp(idx)

		return
	}

	// Replace worst element at root (index 0) and restore max-heap invariant.
	if !h.uniqueKeys {
		delete(h.byKey, candidateKeyPtr(&h.items[0]))
		h.byKey[key] = 0
	}
	h.items[0] = cand
	h.truncated = true
	h.siftDown(0)
}

func (h *searchTopK) mergeExisting(idx, tier int, hit SearchHit, meta searchHitMeta) {
	items := h.items
	if idx < 0 || idx >= len(items) {
		return
	}
	old := &items[idx]
	old.meta = mergeSearchHitMeta(old.meta, meta)
	// Within one case-insensitive key, keep the spelling that earned the rank.
	if tier < old.tier || (tier == old.tier && hit.Name < old.hit.Name) {
		old.tier = tier
		old.hit = mergeSearchHits(hit, old.hit)
		old.hit.Name = hit.Name
		h.siftDown(idx)
	} else {
		name := old.hit.Name
		old.hit = mergeSearchHits(old.hit, hit)
		old.hit.Name = name
	}
}

func (h *searchTopK) siftUp(i int) {
	items := h.items
	if i <= 0 || i >= len(items) {
		return
	}
	parent := (i - 1) / 2
	if compareCandidates(&items[i], &items[parent]) <= 0 {
		return
	}

	moving := items[i]
	for {
		items[i] = items[parent]
		if !h.uniqueKeys {
			h.byKey[candidateKeyPtr(&items[i])] = i
		}
		i = parent
		if i <= 0 {
			break
		}
		parent = (i - 1) / 2
		if compareCandidates(&moving, &items[parent]) <= 0 {
			break
		}
	}
	items[i] = moving
	if !h.uniqueKeys {
		h.byKey[candidateKeyPtr(&moving)] = i
	}
}

func worstHeapChild(items []searchCandidate, i, n int) int {
	left := 2*i + 1
	if left < 0 || left >= n {
		return -1
	}
	worst := left
	if right := left + 1; right < n && compareCandidates(&items[right], &items[left]) > 0 {
		worst = right
	}

	return worst
}

func (h *searchTopK) siftDown(i int) {
	items := h.items
	n := len(items)
	if i < 0 || i >= n {
		return
	}
	worst := worstHeapChild(items, i, n)
	if worst < 0 || worst >= n || compareCandidates(&items[worst], &items[i]) <= 0 {
		return
	}

	moving := items[i]
	for {
		items[i] = items[worst]
		if !h.uniqueKeys {
			h.byKey[candidateKeyPtr(&items[i])] = i
		}
		i = worst
		worst = worstHeapChild(items, i, n)
		if worst < 0 || worst >= n || compareCandidates(&items[worst], &moving) <= 0 {
			break
		}
	}
	items[i] = moving
	if !h.uniqueKeys {
		h.byKey[candidateKeyPtr(&moving)] = i
	}
}

func candidateKeyPtr(c *searchCandidate) searchHitKey {
	return searchHitKey{
		kind:    c.hit.Kind,
		project: c.projLow,
		dataset: c.dsLow,
		name:    c.nameLow,
	}
}

func (h *searchTopK) flushTo(acc *searchAccumulator) {
	if h.truncated {
		acc.truncated = true
	}

	for i := range h.items {
		c := &h.items[i]
		acc.addWithKey(candidateKeyPtr(c), c.hit, c.meta)
	}
}

func compareCandidates(a, b *searchCandidate) int {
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
	worst *searchCandidate,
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

// compareShardNameRecency orders concrete YYYYMMDD shard names by their
// 8-digit calendar suffix first and full table name second, matching SQLite's
// SUBSTR(MAX(SUBSTR(table_name, -8) || table_name), 9).
func compareShardNameRecency(a, b string) int {
	if len(a) <= 8 || len(b) <= 8 {
		return cmp.Compare(a, b)
	}
	if c := cmp.Compare(a[len(a)-8:], b[len(b)-8:]); c != 0 {
		return c
	}

	return cmp.Compare(a, b)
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
	labels       map[string]string
	times        objectTimes // newestShard's times
	count        int
	latestFetch  time.Time
	hasStatic    bool
}

type memTableCollector struct {
	store         *Store
	acc           *searchAccumulator
	filter        searchFilter
	hasPred       bool
	projFilter    string
	dsFilter      string
	tblTerm       string
	allowSub      bool
	groups        map[shardBucketKey]*memShardGroup
	seenMemShards map[searchHitKey]struct{}
	memLabels     map[searchHitKey]map[string]string
	memTimes      map[searchHitKey]objectTimes
	plainTopK     searchTopK
	// deferViews leaves views to cache.db under a time window: memory has
	// no lineage, so a view's own time in the window could pass a view
	// whose time with its base tables lies past the window's end.
	deferViews bool
	// needTimes is set under a time window: only then do listing entries
	// need their times while matching. Otherwise a listing's times are
	// read only for the hits and groups it produces (listTimes).
	needTimes bool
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
) {
	projFilter, dsFilter, tblTerm := qualifiedFilters(parsed)
	hasPred := !filter.pred.empty()
	c := &memTableCollector{
		store:      s,
		acc:        acc,
		filter:     filter,
		hasPred:    hasPred,
		projFilter: projFilter,
		dsFilter:   dsFilter,
		tblTerm:    tblTerm,
		allowSub:   len(tblTerm) >= minSubstringSearchLen,
		plainTopK:  newUniqueSearchTopK(capLimit),
		deferViews: filter.pred.window.set && s.disk != nil,
		needTimes:  filter.pred.window.set,
	}

	for _, entry := range s.mem {
		if entry.meta != nil {
			c.visitMemEntry(entry.meta.Ref, entry.meta.Type, entry.meta.FriendlyName, entry.meta.Labels,
				timesFromMeta(entry.meta), entry.fetchedAt, entry.static)
		}
	}

	for _, entry := range s.tableLists {
		c.visitTableListEntry(entry)
	}

	c.plainTopK.flushTo(acc)
	c.flushGroups()
}

func (c *memTableCollector) matchesLeaf(project, dataset, name, friendly string, labels map[string]string, times objectTimes) bool {
	if c.acc.fuzzy != nil {
		if !c.acc.fuzzy.matcher.matches(name) {
			return false
		}

		return !c.hasPred || c.filter.pred.matchesLeaf(project, dataset, name, friendly, labels, times, true)
	}
	if c.tblTerm != "" && !matchesSearchTerm(name, friendly, c.tblTerm, c.allowSub) {
		return false
	}

	return !c.hasPred || c.filter.pred.matchesLeaf(project, dataset, name, friendly, labels, times, false)
}

func (c *memTableCollector) visitMemEntry(
	ref TableRef,
	tblType TableType,
	friendly string,
	labels map[string]string,
	times objectTimes,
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

	dsLow := strings.ToLower(ref.Dataset)
	tblLow := strings.ToLower(ref.Table)
	c.rememberMemTable(searchHitKey{project: projLow, dataset: dsLow, name: tblLow}, labels, times)

	if tblType == "" {
		tblType = TableTypeTable
	}

	// A static view (PutTable, schema_dirs) lives in memory only, so
	// cache.db cannot match it; it has no lineage either.
	if c.deferViews && tblType == TableTypeView && !static {
		return
	}

	if c.filter.collapseShards {
		if base := shardBaseOf(ref.Table, tblType); base != "" {
			if !c.matchesLeaf(ref.Project, ref.Dataset, base, friendly, labels, times) {
				return
			}

			if c.seenMemShards == nil {
				c.seenMemShards = make(map[searchHitKey]struct{}, 8)
			}

			shardKey := searchHitKey{project: projLow, dataset: dsLow, name: tblLow}
			if _, dup := c.seenMemShards[shardKey]; dup {
				return
			}
			c.seenMemShards[shardKey] = struct{}{}
			c.addShard(ref, nil, projLow, dsLow, base, friendly, labels, times, fetchedAt, static, true)

			return
		}
	}

	if !c.filter.allowsKind(SearchKindTable) || !c.matchesLeaf(ref.Project, ref.Dataset, ref.Table, friendly, labels, times) {
		return
	}

	c.acc.addWithKey(searchHitKey{
		kind:    SearchKindTable,
		project: projLow,
		dataset: dsLow,
		name:    tblLow,
	}, SearchHit{
		Kind:         SearchKindTable,
		Project:      ref.Project,
		Dataset:      ref.Dataset,
		Name:         ref.Table,
		TableType:    tblType,
		FriendlyName: friendly,
		Labels:       cloneLabels(labels),
		Source:       SearchSourceMemory,
		CreationTime: times.createdTime(),
		ModifiedTime: times.modifiedTime(),
	}, searchHitMeta{fetchedAt: fetchedAt, isStatic: static})
}

func (c *memTableCollector) visitTableListEntry(entry tableListCacheEntry) {
	tables := entry.tables
	if len(tables) == 0 {
		return
	}

	var scope memDatasetScope
	allowPlain := c.filter.allowsKind(SearchKindTable)
	for i := range tables {
		ts := &tables[i]
		if ts.Ref.Table == "" {
			continue
		}

		if !scope.valid || ts.Ref.Project != scope.rawProj || ts.Ref.Dataset != scope.rawDS {
			scope = c.evalDatasetScope(ts.Ref.Project, ts.Ref.Dataset)
		}

		if !scope.ok {
			continue
		}

		c.visitTableListSummary(ts, &scope, entry.loadedAt, allowPlain)
	}
}

func (c *memTableCollector) visitTableListSummary(
	ts *TableSummary,
	scope *memDatasetScope,
	loadedAt time.Time,
	allowPlain bool,
) {
	tblName := ts.Ref.Table
	tblType := cmp.Or(ts.Type, TableTypeTable)
	if c.deferViews && tblType == TableTypeView {
		return
	}

	labels := c.effectiveTableLabels(scope, tblName, ts.Labels)
	times := c.effectiveTableTimes(scope, ts)

	if c.filter.collapseShards {
		if base := shardBaseOf(tblName, tblType); base != "" {
			c.visitTableListShard(ts, scope, base, labels, times, loadedAt)

			return
		}
	}

	if !allowPlain {
		return
	}

	if c.acc.fuzzy != nil {
		c.visitTableListFuzzy(ts, scope, tblName, tblType, labels, times, loadedAt)

		return
	}

	tier, ok := c.matchPlainTableListTier(ts, tblName, labels, times)
	if !ok || c.plainTopK.canRejectUnique(tier, scope.prio, tblName, scope.projLow, scope.dsLow) {
		return
	}

	c.plainTopK.offer(
		tier,
		scope.prio,
		scope.projLow,
		scope.dsLow,
		SearchHit{
			Kind:         SearchKindTable,
			Project:      ts.Ref.Project,
			Dataset:      ts.Ref.Dataset,
			Name:         tblName,
			TableType:    tblType,
			FriendlyName: ts.FriendlyName,
			Labels:       labels,
			Source:       SearchSourceMemory,
			CreationTime: c.listTimes(ts, times).createdTime(),
			ModifiedTime: c.listTimes(ts, times).modifiedTime(),
		},
		searchHitMeta{fetchedAt: loadedAt},
	)
}

// rememberMemTable records a memory table's labels and times, when the
// predicate needs them, so listings of the same table match on them.
func (c *memTableCollector) rememberMemTable(key searchHitKey, labels map[string]string, times objectTimes) {
	if len(c.filter.pred.labels) > 0 {
		if c.memLabels == nil {
			c.memLabels = make(map[searchHitKey]map[string]string, 16)
		}
		c.memLabels[key] = labels
	}
	if c.filter.pred.window.set && times.known() {
		if c.memTimes == nil {
			c.memTimes = make(map[searchHitKey]objectTimes, 16)
		}
		c.memTimes[key] = times
	}
}

// effectiveTableTimes merges a listing's times with those of the same table
// in memory (tables.get), collected by visitMemEntry for windowed searches.
func (c *memTableCollector) effectiveTableTimes(scope *memDatasetScope, ts *TableSummary) objectTimes {
	if !c.needTimes {
		return objectTimes{}
	}

	times := timesOf(ts.CreationTime, ts.ModifiedTime)
	if c.memTimes == nil {
		return times
	}

	return mergeHitTimes(times, c.memTimes[searchHitKey{
		project: scope.projLow,
		dataset: scope.dsLow,
		name:    strings.ToLower(ts.Ref.Table),
	}])
}

// listTimes returns the times a hit or group built from listing entry ts
// carries: the merged times matched under a window, else the entry's own.
func (c *memTableCollector) listTimes(ts *TableSummary, matched objectTimes) objectTimes {
	if c.needTimes || ts == nil {
		return matched
	}

	return timesOf(ts.CreationTime, ts.ModifiedTime)
}

func (c *memTableCollector) effectiveTableLabels(scope *memDatasetScope, tblName string, summaryLabels map[string]string) map[string]string {
	if c.memLabels == nil {
		return summaryLabels
	}
	if memLbl, ok := c.memLabels[searchHitKey{
		project: scope.projLow,
		dataset: scope.dsLow,
		name:    strings.ToLower(tblName),
	}]; ok {
		return memLbl
	}

	return summaryLabels
}

func (c *memTableCollector) visitTableListFuzzy(
	ts *TableSummary,
	scope *memDatasetScope,
	tblName string,
	tblType TableType,
	labels map[string]string,
	times objectTimes,
	loadedAt time.Time,
) {
	f := c.acc.fuzzy
	if c.hasPred && !c.filter.pred.matchesLeaf(ts.Ref.Project, ts.Ref.Dataset, tblName, ts.FriendlyName, labels, times, true) {
		return
	}
	if !c.filter.collapseShards && f.matcher.datePrefix != "" {
		if base := shardBaseOf(tblName, tblType); base != "" && !f.matcher.allowsShardDate(tblName, base) {
			return
		}
	}
	tier, ok := f.matcher.tier(tblName)
	if !ok {
		return
	}
	f.offerScored(
		tier,
		scope.prio,
		scope.projLow,
		scope.dsLow,
		SearchHit{
			Kind:         SearchKindTable,
			Project:      ts.Ref.Project,
			Dataset:      ts.Ref.Dataset,
			Name:         tblName,
			TableType:    tblType,
			FriendlyName: ts.FriendlyName,
			Labels:       labels,
			Source:       SearchSourceMemory,
			CreationTime: c.listTimes(ts, times).createdTime(),
			ModifiedTime: c.listTimes(ts, times).modifiedTime(),
		},
		searchHitMeta{fetchedAt: loadedAt, fuzzyTier: tier},
	)
}

func (c *memTableCollector) matchPlainTableListTier(ts *TableSummary, tblName string, labels map[string]string, times objectTimes) (int, bool) {
	if !c.hasPred {
		return matchAndRankSearchTerm(tblName, ts.FriendlyName, c.tblTerm, c.allowSub)
	}

	var tier int
	if c.tblTerm != "" {
		var matched bool
		tier, matched = matchAndRankSearchTerm(tblName, ts.FriendlyName, c.tblTerm, c.allowSub)
		if !matched {
			return 0, false
		}
	}
	if !c.filter.pred.matchesLeaf(ts.Ref.Project, ts.Ref.Dataset, tblName, ts.FriendlyName, labels, times, false) {
		return 0, false
	}
	if c.tblTerm == "" {
		tier = c.filter.pred.rankTierForHit(SearchKindTable, strings.ToLower(tblName))
	}

	return tier, true
}

func (c *memTableCollector) visitTableListShard(
	ts *TableSummary,
	scope *memDatasetScope,
	base string,
	labels map[string]string,
	times objectTimes,
	loadedAt time.Time,
) {
	if !c.matchesLeaf(ts.Ref.Project, ts.Ref.Dataset, base, ts.FriendlyName, labels, times) {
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

	c.addShard(ts.Ref, ts, scope.projLow, scope.dsLow, base, ts.FriendlyName, labels, times, loadedAt, false, !isDuplicate)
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

	if c.hasPred {
		p := c.filter.pred
		if !p.project.matchesSingle(project) || !p.dataset.matchesSingle(dataset) ||
			!p.any.matchesSingleMustNotOnly(project) || !p.any.matchesSingleMustNotOnly(dataset) {
			return scope
		}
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
	ts *TableSummary, // the listing entry, nil for a tables.get entry
	projLow, dsLow, base, friendly string,
	labels map[string]string,
	times objectTimes,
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
			labels:       cloneLabels(labels),
			times:        c.listTimes(ts, times),
			latestFetch:  fetchedAt,
			hasStatic:    static,
		}
		c.groups[gKey] = g
	}

	if countShard {
		g.count++
	}

	switch recency := compareShardNameRecency(ref.Table, g.newestShard); {
	case recency > 0:
		g.newestShard = ref.Table
		g.baseName = base
		g.times = c.listTimes(ts, times)
		if len(labels) > 0 {
			g.labels = cloneLabels(labels)
		}
	case recency == 0:
		// The same shard seen in memory and in a listing.
		g.times = mergeHitTimes(g.times, c.listTimes(ts, times))
		if len(g.labels) == 0 && len(labels) > 0 {
			g.labels = cloneLabels(labels)
		}
	default:
		if len(g.labels) == 0 && len(labels) > 0 {
			g.labels = cloneLabels(labels)
		}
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
		meta := searchHitMeta{fetchedAt: g.latestFetch, isStatic: g.hasStatic}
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
				Labels:       cloneLabels(g.labels),
				ShardCount:   g.count,
				Source:       SearchSourceMemory,
				CreationTime: g.times.createdTime(),
				ModifiedTime: g.times.modifiedTime(),
			}, meta)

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
			Labels:       cloneLabels(g.labels),
			Source:       SearchSourceMemory,
			CreationTime: g.times.createdTime(),
			ModifiedTime: g.times.modifiedTime(),
		}, meta)
	}
}
