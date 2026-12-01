package analysis

// The statement caches keep an entry for every statement the latest analysis
// pass used, whatever the document size, plus maxIdleStmtCacheEntries idle
// entries so undo stays cheap. A fixed capacity smaller than the document
// made every pass evict entries it needed later in the same pass, so large
// documents re-parsed and re-analyzed every statement on each keystroke.

// beginCachePass starts tracking which cache entries the pass uses.
func (entry *docEntry) beginCachePass(sizeHint int) {
	entry.passAST = make(map[[32]byte]struct{}, sizeHint)
	entry.passResolved = make(map[resolvedCacheKey]struct{}, sizeHint)
}

// endCachePass drops idle entries beyond maxIdleStmtCacheEntries, oldest
// first, releases WASM handles beyond maxPinnedWASM, and stops tracking.
func (entry *docEntry) endCachePass(maxPinnedWASM int) {
	entry.astOrder = pruneStmtCacheLocked(entry.astCache, entry.astOrder, entry.passAST, maxIdleStmtCacheEntries)
	entry.resolvedOrder = pruneStmtCacheLocked(entry.resolvedCache, entry.resolvedOrder, entry.passResolved, maxIdleStmtCacheEntries)
	capPinnedWASMHandles(entry.astCache, entry.astOrder, maxPinnedWASM)
	capPinnedWASMHandles(entry.resolvedCache, entry.resolvedOrder, maxPinnedWASM)
	entry.passAST = nil
	entry.passResolved = nil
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

// markASTActive records that the pass used the AST entry for key. Outside a
// pass it does nothing; such entries count as idle at the next prune.
func (entry *docEntry) markASTActive(key [32]byte) {
	if entry.passAST != nil {
		entry.passAST[key] = struct{}{}
	}
}

func (entry *docEntry) markResolvedActive(key resolvedCacheKey) {
	if entry.passResolved != nil {
		entry.passResolved[key] = struct{}{}
	}
}
