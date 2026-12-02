package analysis

// The statement caches keep an entry for every statement the latest analysis
// pass used, whatever the document size, plus up to maxIdleStmtCacheEntries
// idle entries (bounded by maxIdleStmtCacheBytesPerDoc) so undo stays cheap.
// Active tracking uses a monotonically increasing passSeq stamp on each cached
// entry instead of allocating per-pass maps on every keystroke.

const maxIdleStmtCacheBytesPerDoc = 1 << 20 // 1 MiB cap on idle undo entries per document

type cachePassEntry interface {
	wasmReleaser
	lastUsedPass() uint64
	estimatedBytes() int
}

// beginCachePass starts a new analysis pass with zero allocations.
func (entry *docEntry) beginCachePass(_ int) {
	entry.passSeq++
}

// endCachePass drops idle entries beyond maxIdleStmtCacheEntries or
// maxIdleStmtCacheBytesPerDoc (oldest first) and releases WASM handles beyond
// maxPinnedWASM.
func (entry *docEntry) endCachePass(maxPinnedWASM int) {
	entry.astOrder, entry.astCacheBytes = pruneStmtCacheByPassLocked(
		entry.astCache,
		entry.astOrder,
		entry.passSeq,
		maxIdleStmtCacheEntries,
		maxIdleStmtCacheBytesPerDoc,
	)
	entry.resolvedOrder, entry.resolvedCacheBytes = pruneStmtCacheByPassLocked(
		entry.resolvedCache,
		entry.resolvedOrder,
		entry.passSeq,
		maxIdleStmtCacheEntries,
		maxIdleStmtCacheBytesPerDoc,
	)
	capPinnedWASMHandles(entry.astCache, entry.astOrder, maxPinnedWASM)
	capPinnedWASMHandles(entry.resolvedCache, entry.resolvedOrder, maxPinnedWASM)
}

func pruneStmtCacheByPassLocked[K comparable, V cachePassEntry](
	cache map[K]V,
	order []K,
	curPass uint64,
	maxIdle int,
	maxIdleBytes int64,
) ([]K, int64) {
	if len(order) == 0 {
		return order, 0
	}

	idleCount := 0
	var idleBytes int64
	for _, k := range order {
		if v, ok := cache[k]; ok && v.lastUsedPass() != curPass {
			idleCount++
			idleBytes += int64(v.estimatedBytes())
		}
	}

	var totalBytes int64
	if idleCount <= maxIdle && idleBytes <= maxIdleBytes {
		for _, k := range order {
			if v, ok := cache[k]; ok {
				totalBytes += int64(v.estimatedBytes())
			}
		}

		return order, totalBytes
	}

	// Compact order in place to avoid allocating a fresh order slice on every
	// single-keystroke prune, shrinking only when capacity is >2x length.
	w := 0
	for _, k := range order {
		v, ok := cache[k]
		if !ok {
			continue
		}

		isIdle := v.lastUsedPass() != curPass
		if isIdle && (idleCount > maxIdle || idleBytes > maxIdleBytes) {
			v.releaseWASM()
			delete(cache, k)
			idleCount--
			idleBytes -= int64(v.estimatedBytes())
			continue
		}

		order[w] = k
		w++
		totalBytes += int64(v.estimatedBytes())
	}

	clear(order[w:])
	order = order[:w]

	if cap(order) > 2*len(order)+64 {
		shrunk := make([]K, len(order), len(order)+16)
		copy(shrunk, order)
		order = shrunk
	}

	return order, totalBytes
}

type wasmReleaser interface {
	hasWASM() bool
	releaseWASM()
}

func capPinnedWASMHandles[K comparable, V wasmReleaser](cache map[K]V, order []K, maxPinned int) {
	if maxPinned < 0 {
		maxPinned = 0
	}

	pinned := 0
	for _, k := range order {
		if v, ok := cache[k]; ok && v.hasWASM() {
			pinned++
		}
	}

	if pinned <= maxPinned {
		return
	}

	toRelease := pinned - maxPinned
	for _, k := range order {
		if toRelease <= 0 {
			break
		}

		if v, ok := cache[k]; ok && v.hasWASM() {
			v.releaseWASM()
			toRelease--
		}
	}
}

// markASTActive records that the current pass used c.
func (entry *docEntry) markASTActive(c *cachedAST) {
	if c != nil && entry.passSeq > 0 {
		c.lastPass = entry.passSeq
	}
}

// markResolvedActive records that the current pass used r.
func (entry *docEntry) markResolvedActive(r *cachedResolved) {
	if r != nil && entry.passSeq > 0 {
		r.lastPass = entry.passSeq
	}
}
