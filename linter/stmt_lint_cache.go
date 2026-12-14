package linter

import (
	"crypto/sha256"
	"encoding/binary"
	"hash"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/linter/rules"
)

const (
	// defaultStmtLintCacheMaxEntries bounds the number of statements retained
	// per Linter instance across incremental edits.
	defaultStmtLintCacheMaxEntries = 8192

	// defaultStmtLintCacheMaxBytes strictly bounds the estimated heap bytes
	// retained by cached statement findings per Linter instance (2 MiB).
	defaultStmtLintCacheMaxBytes int64 = 2 << 20

	// stmtLintEntryOverheadBytes accounts for the map slot, entry struct, and
	// list pointers of one cached statement entry.
	stmtLintEntryOverheadBytes int64 = 160
)

type stmtLintCacheKey struct {
	digest    [32]byte
	resolved0 weak.Pointer[sqlir.FlatResolved]
}

type stmtLintEntry struct {
	key          stmtLintCacheKey
	findings     []rules.Finding
	resolvedRest []weak.Pointer[sqlir.FlatResolved]
	bytes        int64
	used         atomic.Bool
	prev         *stmtLintEntry
	next         *stmtLintEntry
}

// stmtLintCache is a concurrency-safe, entry- and byte-bounded per-statement
// cache of raw statement-relative rule findings. Resolved arenas are keyed via
// weak.Pointer so dead FlatResolved objects are never pinned in memory and
// address reuse after GC can never match a stale entry.
type stmtLintCache struct {
	mu         sync.RWMutex
	entries    map[stmtLintCacheKey]*stmtLintEntry
	head       *stmtLintEntry
	tail       *stmtLintEntry
	totalBytes int64
	maxEntries int
	maxBytes   int64
	hits       atomic.Uint64
	misses     atomic.Uint64
}

func (c *stmtLintCache) limits() (maxEntries int, maxBytes int64) {
	maxEntries = c.maxEntries
	if maxEntries <= 0 {
		maxEntries = defaultStmtLintCacheMaxEntries
	}

	maxBytes = c.maxBytes
	if maxBytes <= 0 {
		maxBytes = defaultStmtLintCacheMaxBytes
	}

	return maxEntries, maxBytes
}

func (c *stmtLintCache) get(key stmtLintCacheKey, resolved []*sqlir.FlatResolved) ([]rules.Finding, bool) {
	c.mu.RLock()
	if c.entries == nil {
		c.mu.RUnlock()
		c.misses.Add(1)

		return nil, false
	}

	e, ok := c.entries[key]
	if !ok {
		c.mu.RUnlock()
		c.misses.Add(1)

		return nil, false
	}

	if len(resolved) > 1 && !matchWeakResolvedSlice(e.resolvedRest, resolved[1:]) {
		c.mu.RUnlock()
		c.misses.Add(1)

		return nil, false
	}

	e.used.Store(true)
	findings := e.findings
	c.mu.RUnlock()
	c.hits.Add(1)

	return findings, true
}

func (c *stmtLintCache) put(key stmtLintCacheKey, resolved []*sqlir.FlatResolved, findings []rules.Finding) {
	maxEntries, maxBytes := c.limits()
	entryBytes := estimateStmtLintEntryBytes(findings, max(0, len(resolved)-1))
	if entryBytes > maxBytes/2 {
		return
	}

	cloned := cloneFindings(findings)
	var rest []weak.Pointer[sqlir.FlatResolved]
	if len(resolved) > 1 {
		rest = make([]weak.Pointer[sqlir.FlatResolved], len(resolved)-1)
		for i := 1; i < len(resolved); i++ {
			rest[i-1] = weak.Make(resolved[i])
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.entries == nil {
		c.entries = make(map[stmtLintCacheKey]*stmtLintEntry, 64)
	}

	if existing, ok := c.entries[key]; ok {
		c.totalBytes += entryBytes - existing.bytes
		existing.findings = cloned
		existing.resolvedRest = rest
		existing.bytes = entryBytes
		existing.used.Store(true)
		c.moveToHeadLocked(existing)
		c.evictToBoundsLocked(maxEntries, maxBytes, 0)

		return
	}

	c.evictToBoundsLocked(maxEntries-1, maxBytes, entryBytes)

	e := &stmtLintEntry{
		key:          key,
		findings:     cloned,
		resolvedRest: rest,
		bytes:        entryBytes,
	}
	e.used.Store(true)
	c.pushHeadLocked(e)
	c.entries[key] = e
	c.totalBytes += entryBytes
}

func (c *stmtLintCache) clear() {
	c.mu.Lock()
	c.entries = nil
	c.head = nil
	c.tail = nil
	c.totalBytes = 0
	c.mu.Unlock()
}

func (c *stmtLintCache) stats() (entries int, totalBytes int64, hits, misses uint64) {
	c.mu.RLock()
	entries = len(c.entries)
	totalBytes = c.totalBytes
	c.mu.RUnlock()

	return entries, totalBytes, c.hits.Load(), c.misses.Load()
}

func (c *stmtLintCache) evictToBoundsLocked(maxEntries int, maxBytes, reserveBytes int64) {
	if maxEntries < 0 {
		maxEntries = 0
	}

	var zeroWeak weak.Pointer[sqlir.FlatResolved]
	for c.tail != nil && (len(c.entries) > maxEntries || c.totalBytes+reserveBytes > maxBytes) {
		cand := c.tail
		deadWeak := cand.key.resolved0 != zeroWeak && cand.key.resolved0.Value() == nil
		if !deadWeak && cand.used.Swap(false) && cand != c.head {
			c.moveToHeadLocked(cand)

			continue
		}

		c.removeLocked(cand)
	}
}

func (c *stmtLintCache) pushHeadLocked(e *stmtLintEntry) {
	e.prev = nil
	e.next = c.head
	if c.head != nil {
		c.head.prev = e
	} else {
		c.tail = e
	}

	c.head = e
}

func (c *stmtLintCache) moveToHeadLocked(e *stmtLintEntry) {
	if e == c.head {
		return
	}

	c.unlinkLocked(e)
	c.pushHeadLocked(e)
}

func (c *stmtLintCache) unlinkLocked(e *stmtLintEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		c.head = e.next
	}

	if e.next != nil {
		e.next.prev = e.prev
	} else {
		c.tail = e.prev
	}

	e.prev = nil
	e.next = nil
}

func (c *stmtLintCache) removeLocked(e *stmtLintEntry) {
	c.unlinkLocked(e)
	delete(c.entries, e.key)
	c.totalBytes -= e.bytes
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
}

func matchWeakResolvedSlice(cached []weak.Pointer[sqlir.FlatResolved], current []*sqlir.FlatResolved) bool {
	if len(cached) != len(current) {
		return false
	}

	for i, cur := range current {
		if cur == nil || cached[i].Value() == nil || cached[i] != weak.Make(cur) {
			return false
		}
	}

	return true
}

func cloneFindings(src []rules.Finding) []rules.Finding {
	if len(src) == 0 {
		return nil
	}

	out := make([]rules.Finding, len(src))
	for i, f := range src {
		f.Tags = slices.Clone(f.Tags)
		if len(f.Fixes) > 0 {
			fixes := make([]rules.FixSpec, len(f.Fixes))
			for j, fx := range f.Fixes {
				fx.Edits = slices.Clone(fx.Edits)
				// A short replacement may be a slice of the entire input.
				for k := range fx.Edits {
					fx.Edits[k].NewText = strings.Clone(fx.Edits[k].NewText)
				}

				fx.SourceSpans = slices.Clone(fx.SourceSpans)
				fixes[j] = fx
			}

			f.Fixes = fixes
		}

		out[i] = f
	}

	return out
}

func estimateStmtLintEntryBytes(findings []rules.Finding, restCount int) int64 {
	total := stmtLintEntryOverheadBytes + int64(restCount)*8
	for i := range findings {
		f := &findings[i]
		total += 96 + int64(len(f.Code)) + int64(len(f.Message)) + int64(len(f.Tags))
		for j := range f.Fixes {
			fx := &f.Fixes[j]
			total += 56 + int64(len(fx.Description)) + int64(len(fx.SourceSpans))*16
			for k := range fx.Edits {
				total += 32 + int64(len(fx.Edits[k].NewText))
			}
		}
	}

	return total
}

// stmtKeyHasher streams statement cache key inputs into a reusable SHA-256
// state with zero heap allocations per statement.
type stmtKeyHasher struct {
	h   hash.Hash
	buf [4096]byte
}

var stmtKeyHasherPool = sync.Pool{
	New: func() any {
		return &stmtKeyHasher{h: sha256.New()}
	},
}

func acquireStmtKeyHasher() *stmtKeyHasher {
	if v, ok := stmtKeyHasherPool.Get().(*stmtKeyHasher); ok && v != nil {
		v.h.Reset()

		return v
	}

	return &stmtKeyHasher{h: sha256.New()}
}

func releaseStmtKeyHasher(kh *stmtKeyHasher) {
	if kh != nil {
		stmtKeyHasherPool.Put(kh)
	}
}

func (k *stmtKeyHasher) reset() {
	k.h.Reset()
}

func (k *stmtKeyHasher) writeByte(b byte) {
	k.buf[0] = b
	_, _ = k.h.Write(k.buf[:1])
}

func (k *stmtKeyHasher) writeBool(v bool) {
	if v {
		k.writeByte(1)

		return
	}

	k.writeByte(0)
}

func (k *stmtKeyHasher) writeUint64(v uint64) {
	binary.LittleEndian.PutUint64(k.buf[:8], v)
	_, _ = k.h.Write(k.buf[:8])
}

func (k *stmtKeyHasher) writeInt(v int) {
	k.writeUint64(uint64(int64(v))) //nolint:gosec // exact two's-complement bits for digest key
}

func (k *stmtKeyHasher) writeDigest(d [32]byte) {
	copy(k.buf[:32], d[:])
	_, _ = k.h.Write(k.buf[:32])
}

func (k *stmtKeyHasher) writeString(s string) {
	k.writeInt(len(s))
	for len(s) > 0 {
		n := copy(k.buf[:], s)
		_, _ = k.h.Write(k.buf[:n])
		s = s[n:]
	}
}

func (k *stmtKeyHasher) sum() [32]byte {
	var out [32]byte
	copy(out[:], k.h.Sum(k.buf[:0]))

	return out
}

func computeStmtRuleDigest(enabled RuleSet, lint *bqconfig.LintOptions) [32]byte {
	h := &hashBuf{b: make([]byte, 0, 256)}
	for _, word := range enabled {
		writeHashUint64(h, word)
	}

	if lint != nil && len(lint.Rules) > 0 {
		writeRuleOptionsHash(h, lint.Rules)
	} else {
		writeHashInt64(h, 0)
	}

	return sha256.Sum256(h.b)
}

func combineStmtConfigDigest(ruleDigest [32]byte, printOpts *formatter.PrintOptions) [32]byte {
	if printOpts == nil {
		return ruleDigest
	}

	kh := acquireStmtKeyHasher()
	defer releaseStmtKeyHasher(kh)

	kh.writeDigest(ruleDigest)
	kh.writeInt(printOpts.SoftMaxColumns)
	kh.writeBool(printOpts.NewlineBeforeClause)
	kh.writeBool(printOpts.AlignLogicalWithClauses)
	kh.writeBool(printOpts.AlignTrailingComments)
	kh.writeString(string(printOpts.ColumnListTrailingComma))
	kh.writeString(string(printOpts.CreateAsParentheses))
	kh.writeInt(printOpts.Indentation)
	kh.writeBool(printOpts.IndentCaseWhen)
	kh.writeBool(printOpts.IndentWithClause)
	kh.writeBool(printOpts.IndentWithEntries)
	kh.writeInt(printOpts.MinJoinsToSeparateInBlocks)
	kh.writeInt(printOpts.MaxColumnsForSingleLineSelect)
	kh.writeInt(printOpts.MaxParamsForSingleLineFunction)
	kh.writeString(string(printOpts.FunctionCatalog))
	kh.writeString(string(printOpts.BuiltinFunctionNameStyle))
	kh.writeString(string(printOpts.FunctionNameStyle))
	kh.writeString(string(printOpts.IdentifierStyle))
	kh.writeString(string(printOpts.KeywordStyle))
	kh.writeString(string(printOpts.TypeStyle))
	kh.writeString(string(printOpts.BoolStyle))
	kh.writeString(string(printOpts.HexStyle))
	kh.writeString(string(printOpts.NumericStyle))
	kh.writeString(string(printOpts.NullStyle))
	kh.writeString(string(printOpts.PseudoColumnStyle))
	kh.writeString(string(printOpts.TableNameStyle))
	kh.writeString(string(printOpts.QueryParameterStyle))
	kh.writeString(string(printOpts.SystemVariableStyle))
	kh.writeString(string(printOpts.BytesStyle))
	kh.writeString(string(printOpts.StringStyle))

	return kh.sum()
}

func digestNameSet(kh *stmtKeyHasher, names map[string]struct{}) [32]byte {
	if len(names) == 0 {
		return [32]byte{}
	}

	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}

	slices.Sort(sorted)

	kh.reset()
	kh.writeInt(len(sorted))
	for _, name := range sorted {
		kh.writeString(name)
	}

	return kh.sum()
}

// buildStmtLintCacheKey computes the exact soundness key for caching raw
// statement-relative rule findings on st. Returns ok=false if st.Resolved
// contains a nil entry (which cannot be keyed via weak.Pointer).
func buildStmtLintCacheKey(
	kh *stmtKeyHasher,
	configDigest [32]byte,
	src string,
	st *PreparedStatement,
	jinjaControlFlow bool,
	scriptTempDigest, scriptVarDigest [32]byte,
	analyzeErrs []rules.AnalyzeError,
) (stmtLintCacheKey, bool) {
	var resolved0 weak.Pointer[sqlir.FlatResolved]
	for i, fr := range st.Resolved {
		if fr == nil {
			return stmtLintCacheKey{}, false
		}

		if i == 0 {
			resolved0 = weak.Make(fr)
		}
	}

	kh.reset()
	kh.writeDigest(configDigest)
	kh.writeString(st.SQL)

	writeStmtRawSourceContext(kh, src, st)

	kh.writeBool(jinjaControlFlow)
	kh.writeDigest(scriptTempDigest)
	kh.writeDigest(scriptVarDigest)
	writeFlatASTFingerprint(kh, st.FlatAST)

	kh.writeBool(st.HasExprPlaceholder)
	writeTableRefSlice(kh, st.UnresolvedRefs)
	writeTableRefSlice(kh, st.PendingRefs)
	writeAnalyzeErrors(kh, analyzeErrs)
	kh.writeInt(len(st.Resolved))

	return stmtLintCacheKey{
		digest:    kh.sum(),
		resolved0: resolved0,
	}, true
}

func writeStmtRawSourceContext(kh *stmtKeyHasher, src string, st *PreparedStatement) {
	srcLen := len(src)
	if srcLen == 0 {
		kh.writeByte(0)

		return
	}

	origStart := clampOffset(st.OrigSpan.Start, srcLen)
	origEnd := clampOffset(max(st.OrigSpan.End, origStart), srcLen)

	lineStart := origStart
	for lineStart > 0 {
		ch := src[lineStart-1]
		if ch == '\n' || ch == '\r' {
			break
		}

		lineStart--
	}

	startCol := origStart - lineStart
	kh.writeByte(1)
	kh.writeInt(startCol)
	if startCol > 0 {
		kh.writeString(src[lineStart:origStart])
	}

	raw := src[origStart:origEnd]
	if raw == st.SQL {
		kh.writeByte(1)
	} else {
		kh.writeByte(0)
		kh.writeString(raw)
	}
}

func writeFlatASTFingerprint(kh *stmtKeyHasher, flat *sqlir.FlatAST) {
	if flat == nil {
		kh.writeByte(0)

		return
	}

	kh.writeByte(1)
	kh.writeInt(len(flat.Nodes))
	kh.writeUint64(uint64(flat.TriggerMask))
	for _, w := range flat.KindPresent {
		kh.writeUint64(w)
	}
}

func writeTableRefSlice(kh *stmtKeyHasher, refs []catalog.TableRef) {
	kh.writeInt(len(refs))
	for i := range refs {
		kh.writeString(refs[i].Project)
		kh.writeString(refs[i].Dataset)
		kh.writeString(refs[i].Table)
	}
}

func writeAnalyzeErrors(kh *stmtKeyHasher, errs []rules.AnalyzeError) {
	kh.writeInt(len(errs))
	for i := range errs {
		kh.writeInt(errs[i].Offset)
		kh.writeString(errs[i].Message)
	}
}
