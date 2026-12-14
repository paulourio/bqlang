package analysis

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"hash"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang"
	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter"
)

const (
	// MaxDocumentBytes is the maximum source text size (16 MiB) accepted
	// for an open or edited document.
	MaxDocumentBytes = 16 << 20

	// DefaultMaxRetainedCacheBytes is the default cross-document byte budget
	// (16 MiB) for retained heavy analysis caches (tokens, line indexes,
	// AST/resolved caches, semantic token pages, snapshots, delta history, and
	// LKG state) across open documents. When opening or editing a document
	// pushes total retained cache bytes above this budget, the engine
	// hibernates the least-recently-used inactive documents down to
	// lightweight (text, version, config) state and re-analyzes them
	// transparently on next access.
	DefaultMaxRetainedCacheBytes int64 = 16 << 20

	maxIdleStmtCacheEntries    = 8
	maxDeltaHistory            = 4
	maxLKGEdits                = 256
	maxPinnedWASMHandlesPerDoc = 64
	// maxPinnedWASMSQLBytesPerDoc caps the total SQL text bytes whose C++/WASM
	// ParserOutput+AnalyzerOutput pairs stay pinned per document (~2-3 MiB of
	// C++ arena heap at 30-50x expansion), keeping live handles well inside
	// googlesqlwasm2go's ~8.7 MiB initial linear memory reserve headroom.
	maxPinnedWASMSQLBytesPerDoc = 64 << 10
	maxParsedStatementsPerDoc   = 4096
)

func documentTooLargeError(size, limit int) error {
	return fmt.Errorf("%w: %d bytes exceeds limit of %d bytes", ErrDocumentTooLarge, size, limit)
}

// Engine performs incremental syntax, AST, and ResolvedAST analysis per document.
type Engine struct {
	defaultStore *catalog.Store
	defaultOpts  *bqconfig.LSPOptions
	parserOpts   *googlesql.ParserOptions
	analyzerOpts *googlesql.AnalyzerOptions
	sysVarTF     *googlesql.TypeFactory
	linter       *linter.Linter

	catalogGen atomic.Uint64
	// catalogMu guards the catalog change log (engine_catalog_changes.go).
	catalogMu       sync.Mutex
	catalogChanges  []catalogChange
	catalogFloor    uint64
	catalogView     *catalogChangeView
	catalogLogDrops atomic.Uint64
	costGen         atomic.Uint64
	resultSeq       atomic.Uint64
	contentGen      atomic.Uint64

	// freshParses and freshAnalyses count statement cache misses; tests and
	// benchmarks read them to measure work per document change.
	freshParses   atomic.Uint64
	freshAnalyses atomic.Uint64
	// catalogBuilds counts analysis catalogs built by document passes.
	catalogBuilds atomic.Uint64
	// symbolWalks counts statement AST walks for document symbols.
	symbolWalks atomic.Uint64
	// suggestionChecks counts the catalog changes tested against a cached
	// analysis's suggestion targets (catalogChangeView.stale).
	suggestionChecks atomic.Uint64

	docsMu sync.RWMutex
	docs   map[string]*docEntry

	accessSeq                     atomic.Uint64
	totalRetainedBytes            atomic.Int64
	maxRetainedCacheBytesOverride atomic.Int64

	// Optional per-engine overrides for tests; zero uses package defaults.
	maxDocBytes    int
	maxPinnedWASM  int
	maxParsedStmts int
}

// MaxRetainedCacheBytes returns the configured cross-document retained cache
// byte budget (defaulting to DefaultMaxRetainedCacheBytes).
func (e *Engine) MaxRetainedCacheBytes() int64 {
	if e != nil {
		if v := e.maxRetainedCacheBytesOverride.Load(); v > 0 {
			return v
		}
	}

	return DefaultMaxRetainedCacheBytes
}

// SetMaxRetainedCacheBytes sets the cross-document retained cache byte budget.
// Values <= 0 restore DefaultMaxRetainedCacheBytes. Setting a lower budget
// immediately hibernates oldest inactive documents to fit within the limit.
func (e *Engine) SetMaxRetainedCacheBytes(limit int64) {
	if e == nil {
		return
	}

	if limit <= 0 {
		e.maxRetainedCacheBytesOverride.Store(0)
	} else {
		e.maxRetainedCacheBytesOverride.Store(limit)
	}

	e.enforceRetainedCacheBudget("")
}

// RetainedCacheBytes returns the current estimated total retained cache bytes
// across all open documents.
func (e *Engine) RetainedCacheBytes() int64 {
	if e == nil {
		return 0
	}

	return e.totalRetainedBytes.Load()
}

func (e *Engine) nextAccessSeq() uint64 {
	return e.accessSeq.Add(1)
}

func (e *Engine) nextContentGen() uint64 {
	return e.contentGen.Add(1)
}

func (e *Engine) setEntryRetainedBytesLocked(entry *docEntry, next int64) {
	if next < 0 {
		next = 0
	}

	diff := next - entry.retainedBytes
	entry.retainedBytes = next
	if diff != 0 {
		e.totalRetainedBytes.Add(diff)
	}
}

func (e *Engine) refreshEntryRetainedBytesLocked(entry *docEntry) {
	if entry.closed {
		return
	}
	e.setEntryRetainedBytesLocked(entry, entry.estimateRetainedBytesLocked())
}

// enforceRetainedCacheBudget hibernates least-recently-used inactive documents
// whenever total retained cache bytes across open documents exceed
// MaxRetainedCacheBytes. Must be called without holding any docEntry.mu.
func (e *Engine) enforceRetainedCacheBudget(activeURI string) {
	if e == nil {
		return
	}

	budget := e.MaxRetainedCacheBytes()
	if e.totalRetainedBytes.Load() <= budget {
		return
	}

	type candidate struct {
		entry *docEntry
		seq   uint64
	}

	e.docsMu.RLock()
	cands := make([]candidate, 0, len(e.docs))
	for uri, entry := range e.docs {
		if uri == activeURI {
			continue
		}
		cands = append(cands, candidate{
			entry: entry,
			seq:   entry.lastUsedSeq.Load(),
		})
	}
	e.docsMu.RUnlock()

	if len(cands) == 0 {
		return
	}

	slices.SortFunc(cands, func(a, b candidate) int {
		return cmp.Compare(a.seq, b.seq)
	})

	var releasedWASMBytes int
	for _, cand := range cands {
		if e.totalRetainedBytes.Load() <= budget {
			break
		}

		cand.entry.mu.Lock()
		if !cand.entry.closed && cand.entry.retainedBytes > 0 {
			releasedWASMBytes += cand.entry.hibernateLocked(false)
			e.setEntryRetainedBytesLocked(cand.entry, 0)
		}
		cand.entry.mu.Unlock()
	}

	if releasedWASMBytes > 0 {
		wasm.MaybeReclaim(releasedWASMBytes)
	}
}

func (e *Engine) maxDocumentBytes() int {
	if e != nil && e.maxDocBytes > 0 {
		return e.maxDocBytes
	}

	return MaxDocumentBytes
}

func (e *Engine) maxPinnedWASMHandles() int {
	if e != nil && e.maxPinnedWASM > 0 {
		return e.maxPinnedWASM
	}

	return maxPinnedWASMHandlesPerDoc
}

func (e *Engine) maxParsedStatements() int {
	if e != nil && e.maxParsedStmts > 0 {
		return e.maxParsedStmts
	}

	return maxParsedStatementsPerDoc
}

type docEntry struct {
	scanRevision         uint64
	scannerChange        lexicalChange
	mu                   sync.Mutex
	uri                  string
	version              int
	contentGen           uint64
	text                 string
	cfg                  DocumentConfig
	hasExplicitOptions   bool
	preparedConfig       *bqconfig.LoadedConfig
	preparedClientLSP    *bqconfig.LSPOptions
	preparedClientLSPDef bqconfig.LSPDefinedFields

	lineIdx     *syntax.LineIndex
	tokens      []syntax.Token
	triggerMask syntax.TokenTriggerMask
	projected   syntax.ProjectedSQL
	projSQL     string
	projTokens  []syntax.Token
	dirty       bool // text changed since tokens and projected were built
	// scannedLen is the length of the text tokens were scanned from, and
	// sameHead and sameTail how many of its first and last bytes the
	// current text still shares with it, so a rescan can start near the
	// edits (syntax.RescanEdit).
	scannedLen, sameHead, sameTail int
	// semCache is the last materialized semantic-token build, and semHead and
	// semTail how many of the first and last bytes of the text it was built
	// from the current text still shares, so the next build can splice it.
	semCache         *semanticTokenCache
	semHead, semTail int

	astCache           map[[32]byte]*cachedAST
	astOrder           [][32]byte
	astCacheBytes      int64
	resolvedCache      map[resolvedCacheKey]*cachedResolved
	resolvedOrder      []resolvedCacheKey
	resolvedCacheBytes int64
	passSeq            uint64

	analyzedGen     uint64
	analyzedCostGen uint64
	costCache       *costMemo
	snapshot        *DocumentSnapshot
	lkgSnap         *DocumentSnapshot
	lkgEdits        []lkgEdit
	deltaHistory    []tokenDeltaEntry
	semanticBytes   int64 // current token cache and unique pages from delta history

	closed        bool
	retainedBytes int64
	lastUsedSeq   atomic.Uint64
}

func (entry *docEntry) touch(seq uint64) {
	entry.lastUsedSeq.Store(seq)
}

const (
	statementSlotBytes = int64(unsafe.Sizeof(AnalyzedStatement{}) + unsafe.Sizeof((*AnalyzedStatement)(nil)))
	statementBodyBytes = int64(unsafe.Sizeof(statementData{}))
)

func (entry *docEntry) estimateRetainedBytesLocked() int64 {
	var total int64
	if entry.lineIdx != nil {
		total += int64(entry.lineIdx.EstimatedBytes())
	}
	total += int64(cap(entry.tokens)) * int64(syntax.TokenSize)
	total += int64(cap(entry.projTokens)) * int64(syntax.TokenSize)
	if entry.projected.SQL != entry.text {
		total += int64(len(entry.projected.SQL))
	}
	total += entry.semanticBytes
	total += entry.astCacheBytes + entry.resolvedCacheBytes
	total += int64(cap(entry.astOrder))*32 + int64(cap(entry.resolvedOrder))*96
	if entry.snapshot != nil {
		total += int64(len(entry.snapshot.Statements))*statementSlotBytes + int64(entry.snapshot.privateStatements)*statementBodyBytes
		total += int64(len(entry.snapshot.Branches)) * 96
		total += int64(len(entry.snapshot.lintBranches)) * 128
	}
	if entry.lkgSnap != nil {
		total += int64(len(entry.lkgSnap.Text))
		if entry.lkgSnap.LineIndex != nil {
			total += int64(entry.lkgSnap.LineIndex.EstimatedBytes())
		}
		total += int64(cap(entry.lkgSnap.Tokens)) * int64(syntax.TokenSize)
		total += int64(len(entry.lkgSnap.Statements)) * (statementSlotBytes + statementBodyBytes)
		total += int64(len(entry.lkgSnap.Branches)) * 96
		total += int64(len(entry.lkgSnap.lintBranches)) * 128
	}
	total += int64(cap(entry.lkgEdits)) * 24
	total += entry.costCache.estimatedBytes()
	return total
}

// Only semantic writes change the retained pages. Reuse their total on
// ordinary edits and cost reads instead of walking and hashing every page.
func (entry *docEntry) refreshSemanticBytesLocked() {
	total := int64(entry.semCache.estimatedBytes())
	if len(entry.deltaHistory) != 0 {
		// A splice shares immutable token pages with preceding snapshots.
		// Charge historical pages only once, excluding current cache data.
		seen := make(map[*semPageData]bool)
		// History can point to the same page slice as the current cache.
		slicesSeen := make(map[*semPageRef]bool)
		if entry.semCache != nil {
			slicesSeen[unsafe.SliceData(entry.semCache.pages)] = true
			for _, page := range entry.semCache.pages {
				seen[page.data] = true
			}
		}
		for _, dh := range entry.deltaHistory {
			base := unsafe.SliceData(dh.paged.pages)
			if slicesSeen[base] {
				continue
			}
			slicesSeen[base] = true
			total += int64(cap(dh.paged.pages)) * int64(unsafe.Sizeof(semPageRef{}))
			for _, page := range dh.paged.pages {
				if !seen[page.data] {
					seen[page.data] = true
					total += int64(page.data.estimatedBytes())
				}
			}
		}
	}

	entry.semanticBytes = total
}

// hibernateLocked releases all heavy derived caches on entry while retaining
// lightweight (uri, version, text, config) so the document can be transparently
// re-analyzed on next access. Previously published DocumentSnapshots are never
// mutated (CRIT-03). When keepDeltaHistory is true (used by CloseDocument),
// deltaHistory stays readable for any in-flight *Snapshot holding entry and is
// reclaimed by GC as soon as those snapshots finish. It returns an estimate of
// released WASM-backed SQL bytes so callers can schedule reclamation outside
// entry.mu.
func (entry *docEntry) hibernateLocked(keepDeltaHistory bool) int {
	releasedWASMBytes := 0
	for _, c := range entry.astCache {
		releasedWASMBytes += releaseWASMIfPresent(c)
	}
	for _, r := range entry.resolvedCache {
		releasedWASMBytes += releaseWASMIfPresent(r)
	}

	if entry.costCache != nil {
		entry.costCache.clear()
		entry.costCache = nil
	}
	if entry.snapshot != nil && entry.snapshot.cost != nil {
		entry.snapshot.cost.clear()
	}
	if entry.lkgSnap != nil && entry.lkgSnap.cost != nil {
		entry.lkgSnap.cost.clear()
	}

	entry.lineIdx = nil
	entry.tokens = nil
	entry.triggerMask = 0
	entry.projected = syntax.ProjectedSQL{}
	entry.projSQL = ""
	entry.projTokens = nil
	entry.dirty = true
	entry.scannedLen = 0
	entry.sameHead = 0
	entry.sameTail = 0
	entry.semCache = nil
	entry.semanticBytes = 0
	entry.semHead = 0
	entry.semTail = 0
	entry.astCache = nil
	entry.astOrder = nil
	entry.astCacheBytes = 0
	entry.resolvedCache = nil
	entry.resolvedOrder = nil
	entry.resolvedCacheBytes = 0
	entry.snapshot = nil
	entry.lkgSnap = nil
	entry.lkgEdits = nil
	if !keepDeltaHistory {
		entry.deltaHistory = nil
	}

	return releasedWASMBytes
}

type tokenDeltaEntry struct {
	resultID string
	paged    pagedSemTokens
}

type cachedAST struct {
	sql            string
	parserOut      *googlesql.ParserOutput
	astStmt        googlesql.ASTStatementNode
	parsedOK       bool
	flatAST        *sqlir.FlatAST
	parseErr       error
	errLine        int
	errCol         int
	errMsg         string
	parserTokens   []ByteSemanticToken
	dryRunEligible bool
	stmtKind       StatementKind
	astTableRefs   [][]string

	// symbols is the statement's outline, filled by the first
	// DocumentSymbols request that needs it (see statementSymbolsLocked).
	symbols     []stmtSymbol
	symbolsDone bool

	lastPass uint64
	estBytes int
}

func (c *cachedAST) lastUsedPass() uint64 {
	if c == nil {
		return 0
	}

	return c.lastPass
}

func (c *cachedAST) estimatedBytes() int {
	if c == nil {
		return 0
	}

	total := c.estBytes
	if c.flatAST != nil {
		total += c.flatAST.EstimatedBytes()
	}
	if c.symbolsDone {
		total += cap(c.symbols) * 96
	}

	return total
}

func (c *cachedAST) computeBaseBytes() int {
	total := 192 + len(c.sql) + len(c.errMsg) + cap(c.parserTokens)*32
	for _, ref := range c.astTableRefs {
		total += 24 + cap(ref)*16
		for _, part := range ref {
			total += len(part)
		}
	}

	return total
}

func (c *cachedAST) hasWASM() bool {
	return c != nil && (c.parserOut != nil || !isNilNode(c.astStmt))
}

func (c *cachedAST) wasmSQLBytes() int {
	if c == nil {
		return 0
	}

	return len(c.sql)
}

func (c *cachedAST) releaseWASM() {
	if c == nil {
		return
	}

	c.parserOut = nil
	c.astStmt = nil
}

type resolvedCacheKey struct {
	stmtHash       [32]byte
	overlayDigest  [32]byte
	defaultProject string
	defaultDataset string
}

type cachedResolved struct {
	statementData  *statementData
	analyzerOut    *googlesql.AnalyzerOutput
	analyzerOuts   []*googlesql.AnalyzerOutput
	catalog        *catalog.Catalog
	resolvedStmt   googlesql.ResolvedStatementNode
	resolvedStmts  []googlesql.ResolvedStatementNode
	innerResults   []InnerAnalyzeResult
	analyzeErr     error
	errLine        int
	errCol         int
	errMsg         string
	resolvedTokens []ByteSemanticToken
	flatResolved   []*sqlir.FlatResolved
	scannedTables  []TableCostBreakdown
	unresolvedRefs []catalog.TableRef
	pendingRefs    []catalog.TableRef
	declaredVars   []DeclaredVarInfo
	tempTables     []TempTableInfo
	routines       []catalog.ScriptRoutine
	routineDecls   []sqlir.RoutineDeclInfo
	// loopQueries keeps the parse trees of FOR ... IN queries alive for as
	// long as their analysis is.
	loopQueries        []*googlesql.ParserOutput
	hasExprPlaceholder bool

	// analyzedGen is the catalog generation the analysis ran at, and
	// catalogDeps the tables it depends on (see catalogChangeView.stale).
	// suggestTargets are the names its "did you mean" hints were matched
	// against; a change near one of them may change a hint. validGen is the
	// newest generation at which stale found the analysis still valid, so
	// later checks skip the changes up to it.
	analyzedGen    uint64
	validGen       uint64
	catalogDeps    []string
	catalogDepsAll bool
	suggestTargets []string

	lastPass uint64
	estBytes int
	sqlBytes int
}

func (r *cachedResolved) lastUsedPass() uint64 {
	if r == nil {
		return 0
	}

	return r.lastPass
}

func (r *cachedResolved) estimatedBytes() int {
	if r == nil {
		return 0
	}

	if r.statementData != nil {
		return r.estBytes + int(statementBodyBytes)
	}
	return r.estBytes
}

func (r *cachedResolved) computeBytes() int {
	total := 320 + len(r.errMsg) +
		cap(r.resolvedTokens)*32 +
		cap(r.innerResults)*96 +
		cap(r.scannedTables)*96 +
		cap(r.unresolvedRefs)*48 +
		cap(r.pendingRefs)*48 +
		cap(r.declaredVars)*112 +
		cap(r.tempTables)*96 +
		cap(r.routines)*128 +
		cap(r.routineDecls)*64 +
		cap(r.catalogDeps)*16 +
		cap(r.suggestTargets)*16
	for _, fr := range r.flatResolved {
		total += fr.EstimatedBytes()
	}

	return total
}

func (r *cachedResolved) hasWASM() bool {
	return r != nil && (r.analyzerOut != nil || len(r.analyzerOuts) > 0 || !isNilNode(r.resolvedStmt) ||
		len(r.resolvedStmts) > 0 || len(r.loopQueries) > 0 || r.catalog != nil)
}

func (r *cachedResolved) wasmSQLBytes() int {
	if r == nil {
		return 0
	}

	return r.sqlBytes
}

func (r *cachedResolved) releaseWASM() {
	if r == nil {
		return
	}

	r.analyzerOut = nil
	r.analyzerOuts = nil
	r.resolvedStmt = nil
	r.resolvedStmts = nil
	r.loopQueries = nil
	r.catalog = nil
}

// InnerAnalyzeResult records per-statement analysis errors and ref resolution
// within a top-level statement or procedural script block.
type InnerAnalyzeResult = sqlir.InnerAnalyzeResult

// DeclaredVarInfo records a DECLARE variable extracted from a script statement.
type DeclaredVarInfo = sqlir.DeclaredVarInfo

// TempTableInfo records a CREATE [TEMP] TABLE schema extracted from a statement.
type TempTableInfo = sqlir.TempTableInfo

// AnalyzedStatement holds cached AST and ResolvedAST products for one statement.
type AnalyzedStatement struct {
	*statementData
	ShadowSpan    syntax.ByteSpan
	OrigSpan      syntax.ByteSpan
	ASTStmt       googlesql.ASTStatementNode
	ResolvedStmt  googlesql.ResolvedStatementNode
	ResolvedStmts []googlesql.ResolvedStatementNode
	Catalog       *catalog.Catalog
	TempTables    []TempTableInfo
	astEntry      *cachedAST
	HasSemicolon  bool
}

// statementData holds statement-relative Go results shared by immutable snapshots.
// Document positions, declarations and releasable WASM handles stay on AnalyzedStatement.
type statementData struct {
	SQL                string
	Hash               [32]byte
	OverlayDigest      [32]byte
	FlatAST            *sqlir.FlatAST
	ParseErr           error
	ParseErrLine       int
	ParseErrCol        int
	ParseErrMsg        string
	InnerResults       []InnerAnalyzeResult
	AnalyzeErr         error
	AnalyzeErrLine     int
	AnalyzeErrCol      int
	AnalyzeErrMsg      string
	ParserTokens       []ByteSemanticToken
	ResolvedTokens     []ByteSemanticToken
	FlatResolved       []*sqlir.FlatResolved
	ScannedTables      []TableCostBreakdown
	ASTTableRefs       [][]string
	DryRunEligible     bool
	StmtKind           StatementKind
	HasExprPlaceholder bool
	UnresolvedRefs     []catalog.TableRef
	PendingRefs        []catalog.TableRef
	Routines           []catalog.ScriptRoutine
}

// BranchAnalysis holds secondary {% elif %} / {% else %} AST tokens and syntax errors.
type BranchAnalysis struct {
	Branch       syntax.BranchSpan
	OrigTokens   []ByteSemanticToken
	ParseErrMsg  string
	ParseErrOrig int
	HasParseErr  bool
}

// DocumentSnapshot is an immutable analysis snapshot for a single document version.
type DocumentSnapshot struct {
	privateStatements    int // bodies owned only by this snapshot
	scanRevision         uint64
	scannerChange        lexicalChange
	URI                  string
	Version              int
	ContentGen           uint64
	Text                 string
	FilePath             string
	Options              *bqconfig.LSPOptions
	DefaultOptions       *bqconfig.LSPOptions
	HasExplicitOptions   bool
	PrintOptions         *formatter.PrintOptions
	LoadedConfig         *bqconfig.LoadedConfig
	DirectiveOverlay     *bqconfig.DirectiveOverlay
	ClientLint           *bqconfig.LintOptions
	ClientLintDefined    bqconfig.LintDefinedFields
	ClientLSP            *bqconfig.LSPOptions
	ClientLSPDefined     bqconfig.LSPDefinedFields
	preparedConfig       *bqconfig.LoadedConfig
	preparedClientLSP    *bqconfig.LSPOptions
	preparedClientLSPDef bqconfig.LSPDefinedFields
	Store                *catalog.Store
	LineIndex            *syntax.LineIndex
	Tokens               []syntax.Token
	TriggerMask          syntax.TokenTriggerMask
	Projected            syntax.ProjectedSQL
	Statements           []*AnalyzedStatement
	Branches             []BranchAnalysis
	// lintBranches holds the secondary branches parsed for Branches, in the
	// form CheckPrepared takes, so linting does not parse them again.
	lintBranches []linter.PreparedBranch
	DeclaredVars []DeclaredVarInfo
	TempTables   []TempTableInfo
	// Routines lists the functions, table functions, and procedures the
	// script defines, in statement order.
	Routines            []catalog.ScriptRoutine
	RoutineDecls        []sqlir.RoutineDeclInfo
	HasPendingTables    bool
	HasUnresolvedRefs   bool
	StatementsTruncated bool
	TruncatedSpan       syntax.ByteSpan
	Diagnostics         []Diagnostic

	// sem lazily builds and caches paged semantic tokens for this snapshot.
	sem *semanticSnapshot
	// cost memoizes documentCost, and bounds statementBounds; nil in
	// snapshots built outside the engine, which then compute them on every
	// call. A copy with the same text and tokens may share bounds.
	cost   *costMemo
	bounds *boundsMemo
	// split holds the statement spans the analysis pass split Projected.SQL
	// into; see projectedStatementSpans.
	split projectedSplit
	// origSpansOrdered reports that Statements have non-nil, non-overlapping
	// OrigSpans in monotonic document order, enabling O(log N) StatementAtByte
	// and zero-alloc linear statement-kind matching.
	origSpansOrdered bool
}

// projectedSplit is a split of sql into statements.
type projectedSplit struct {
	sql   string
	spans []syntax.StatementSpan
}

// NewEngine creates an incremental analysis Engine using defaultStore and defaultOpts.
func NewEngine(defaultStore *catalog.Store, defaultOpts *bqconfig.LSPOptions) (*Engine, error) {
	opts := bqconfig.CloneOrDefaultLSPOptions(defaultOpts)
	if defaultStore == nil {
		var err error
		defaultStore, err = catalog.NewStore(opts)
		if err != nil {
			return nil, fmt.Errorf("NewEngine store: %w", err)
		}
	}

	if err := wasm.Init(); err != nil {
		return nil, fmt.Errorf("NewEngine wasm.Init: %w", err)
	}

	parserOpts, err := wasm.NewParserOptions()
	if err != nil {
		return nil, fmt.Errorf("NewEngine parser options: %w", err)
	}

	analyzerOpts, sysVarTF, err := wasm.NewAnalyzerOptions()
	if err != nil {
		return nil, fmt.Errorf("NewEngine analyzer options: %w", err)
	}

	l, err := linter.New()
	if err != nil {
		return nil, fmt.Errorf("NewEngine linter: %w", err)
	}

	return &Engine{
		defaultStore: defaultStore,
		defaultOpts:  opts,
		parserOpts:   parserOpts,
		analyzerOpts: analyzerOpts,
		sysVarTF:     sysVarTF,
		linter:       l,
		docs:         make(map[string]*docEntry),
	}, nil
}

func cloneOptionalLSPOptions(opts *bqconfig.LSPOptions) *bqconfig.LSPOptions {
	return opts.Clone()
}

func clonePrintOptions(opts *formatter.PrintOptions) *formatter.PrintOptions {
	if opts == nil {
		return formatter.DefaultPrintOptions()
	}

	return opts.Clone()
}

func cloneLintOptions(opts *bqconfig.LintOptions) *bqconfig.LintOptions {
	return opts.Clone()
}

func cloneLoadedConfig(cfg *bqconfig.LoadedConfig) *bqconfig.LoadedConfig {
	return cfg.Clone()
}

type normalizedConfig struct {
	doc                  DocumentConfig
	hasExplicitOptions   bool
	preparedConfig       *bqconfig.LoadedConfig
	preparedClientLSP    *bqconfig.LSPOptions
	preparedClientLSPDef bqconfig.LSPDefinedFields
}

func (e *Engine) buildPreparedLintInputs(
	doc DocumentConfig,
	hasExplicitOptions bool,
) (*bqconfig.LoadedConfig, *bqconfig.LSPOptions, bqconfig.LSPDefinedFields) {
	prepCfg := doc.LoadedConfig
	if prepCfg == nil {
		var lspDef bqconfig.LSPDefinedFields
		if hasExplicitOptions {
			lspDef = inferredLSPDefinedFields(doc.Options)
		}

		prepCfg = &bqconfig.LoadedConfig{
			PrintOptions: doc.PrintOptions,
			LSP:          doc.Options,
			LSPDefined:   lspDef,
			Lint:         bqconfig.DefaultLintOptions(),
		}
	}

	if (hasExplicitOptions && doc.LoadedConfig == nil) || e.defaultOpts == nil {
		return prepCfg, doc.ClientLSP, doc.ClientLSPDefined
	}

	effLSP := bqconfig.MergeLSPOptionsOver(
		e.defaultOpts,
		doc.ClientLSP,
		doc.ClientLSPDefined,
		nil,
		bqconfig.LSPDefinedFields{},
	)
	effDef := doc.ClientLSPDefined
	if e.defaultOpts.RequirePartitionFilterSeverity.IsValid() {
		effDef.RequirePartitionFilterSeverity = true
	}
	if e.defaultOpts.MissingPartitionFilterSeverity.IsValid() {
		effDef.MissingPartitionFilterSeverity = true
	}
	if e.defaultOpts.ClusteringFilterSeverity.IsValid() {
		effDef.ClusteringFilterSeverity = true
	}

	return prepCfg, effLSP, effDef
}

func (e *Engine) normalizeConfig(cfg *DocumentConfig) normalizedConfig {
	out := DocumentConfig{
		Store:        e.defaultStore,
		Options:      bqconfig.CloneOrDefaultLSPOptions(e.defaultOpts),
		PrintOptions: formatter.DefaultPrintOptions(),
	}
	if cfg == nil {
		prepCfg, prepLSP, prepDef := e.buildPreparedLintInputs(out, false)
		return normalizedConfig{
			doc:                  out,
			preparedConfig:       prepCfg,
			preparedClientLSP:    prepLSP,
			preparedClientLSPDef: prepDef,
		}
	}

	if cfg.Store != nil {
		out.Store = cfg.Store
	}

	out.FilePath = cfg.FilePath
	out.LoadedConfig = cloneLoadedConfig(cfg.LoadedConfig)
	out.ClientLint = cloneLintOptions(cfg.ClientLint)
	out.ClientLintDefined = cfg.ClientLintDefined
	out.ClientLSP = cloneOptionalLSPOptions(cfg.ClientLSP)
	out.ClientLSPDefined = cfg.ClientLSPDefined

	hasExplicitOptions := false
	if cfg.Options != nil {
		out.Options = bqconfig.CloneOrDefaultLSPOptions(cfg.Options)
		hasExplicitOptions = true
	} else {
		var (
			fileLSP *bqconfig.LSPOptions
			fileDef bqconfig.LSPDefinedFields
		)
		if out.LoadedConfig != nil {
			fileLSP = out.LoadedConfig.LSP
			fileDef = out.LoadedConfig.LSPDefined
		}
		out.Options = bqconfig.MergeLSPOptionsOver(e.defaultOpts, fileLSP, fileDef, out.ClientLSP, out.ClientLSPDefined)
	}

	if cfg.PrintOptions != nil {
		out.PrintOptions = clonePrintOptions(cfg.PrintOptions)
	} else if out.LoadedConfig != nil && out.LoadedConfig.PrintOptions != nil {
		out.PrintOptions = clonePrintOptions(out.LoadedConfig.PrintOptions)
	}

	prepCfg, prepLSP, prepDef := e.buildPreparedLintInputs(out, hasExplicitOptions)

	return normalizedConfig{
		doc:                  out,
		hasExplicitOptions:   hasExplicitOptions,
		preparedConfig:       prepCfg,
		preparedClientLSP:    prepLSP,
		preparedClientLSPDef: prepDef,
	}
}

// OpenDocument registers or replaces an open document and runs initial analysis.
// It returns ErrDocumentTooLarge if text exceeds MaxDocumentBytes.
func (e *Engine) OpenDocument(uri, text string, version int, cfg *DocumentConfig) error {
	if limit := e.maxDocumentBytes(); len(text) > limit {
		return documentTooLargeError(len(text), limit)
	}

	norm := e.normalizeConfig(cfg)
	lineIdx := syntax.NewLineIndex(text)
	tokens, mask := syntax.ScanWithFlags(text)
	tokens = syntax.CompactTokens(tokens)
	proj := syntax.ProjectSQL(text, tokens)

	entry := &docEntry{
		scanRevision:         1,
		uri:                  uri,
		version:              version,
		contentGen:           e.nextContentGen(),
		text:                 text,
		cfg:                  norm.doc,
		hasExplicitOptions:   norm.hasExplicitOptions,
		preparedConfig:       norm.preparedConfig,
		preparedClientLSP:    norm.preparedClientLSP,
		preparedClientLSPDef: norm.preparedClientLSPDef,
		lineIdx:              lineIdx,
		tokens:               tokens,
		triggerMask:          mask,
		projected:            proj,
		scannedLen:           len(text),
		sameHead:             len(text),
		sameTail:             len(text),
		semHead:              len(text),
		semTail:              len(text),
		astCache:             make(map[[32]byte]*cachedAST),
		resolvedCache:        make(map[resolvedCacheKey]*cachedResolved),
	}
	entry.touch(e.nextAccessSeq())

	entry.mu.Lock()
	e.docsMu.Lock()
	prev := e.docs[uri]
	e.docs[uri] = entry
	e.docsMu.Unlock()

	e.analyzeEntryLocked(entry)
	entry.mu.Unlock()

	if prev != nil {
		prev.mu.Lock()
		prev.closed = true
		releasedWASMBytes := prev.hibernateLocked(true)
		e.setEntryRetainedBytesLocked(prev, 0)
		prev.mu.Unlock()
		if releasedWASMBytes > 0 {
			wasm.MaybeReclaim(releasedWASMBytes)
		}
	}

	e.enforceRetainedCacheBudget(uri)

	return nil
}

// ChangeDocument applies incremental or full text changes and re-analyzes the document.
func (e *Engine) ChangeDocument(uri string, version int, changes []syntax.TextChange) error {
	entry, ok := e.lookupEntry(uri)
	if !ok {
		return ErrDocumentNotOpen
	}

	entry.touch(e.nextAccessSeq())
	entry.mu.Lock()
	if err := entry.applyChangesLocked(version, changes, e.maxDocumentBytes()); err != nil {
		entry.mu.Unlock()

		return err
	}
	if len(changes) > 0 {
		entry.contentGen = e.nextContentGen()
	}

	e.analyzeEntryLocked(entry)
	entry.mu.Unlock()

	e.enforceRetainedCacheBudget(uri)

	return nil
}

// applySingleChangeText applies ch to curText and returns the new text, its
// incrementally updated line index, and the byte range [start, end) of curText
// that ch replaced.
func applySingleChangeText(
	curText string,
	curIdx *syntax.LineIndex,
	ch syntax.TextChange,
) (next string, idx *syntax.LineIndex, start, end int) {
	if curIdx == nil {
		curIdx = syntax.NewLineIndex(curText)
	}

	if ch.Range != nil {
		start, end = curIdx.ByteRange(*ch.Range)
		nextText := curText[:start] + ch.Text + curText[end:]

		return nextText, curIdx.Edit(nextText, start, end, len(ch.Text)), start, end
	}

	editStart, editEnd, insLen := diffReplacementBounds(curText, ch.Text)

	return ch.Text, curIdx.Edit(ch.Text, editStart, editEnd, insLen), editStart, editEnd
}

func changeResultLen(curText string, curIdx *syntax.LineIndex, ch syntax.TextChange) int {
	if ch.Range == nil {
		return len(ch.Text)
	}

	if curIdx == nil {
		curIdx = syntax.NewLineIndex(curText)
	}

	start, end := curIdx.ByteRange(*ch.Range)

	return len(curText) - (end - start) + len(ch.Text)
}

func diffReplacementBounds(oldText, newText string) (editStart, editEnd, insLen int) {
	minLen := min(len(oldText), len(newText))
	prefix := 0
	for prefix < minLen && oldText[prefix] == newText[prefix] {
		prefix++
	}

	oldRem := len(oldText) - prefix
	newRem := len(newText) - prefix
	maxSuffix := min(oldRem, newRem)
	suffix := 0
	for suffix < maxSuffix && oldText[len(oldText)-1-suffix] == newText[len(newText)-1-suffix] {
		suffix++
	}

	return prefix, len(oldText) - suffix, len(newText) - prefix - suffix
}

// UpdateDocumentConfig updates the catalog store or LSP options for an open document.
func (e *Engine) UpdateDocumentConfig(uri string, cfg *DocumentConfig) error {
	entry, ok := e.lookupEntry(uri)
	if !ok {
		return ErrDocumentNotOpen
	}

	entry.touch(e.nextAccessSeq())
	entry.mu.Lock()

	norm := e.normalizeConfig(cfg)
	entry.cfg = norm.doc
	entry.hasExplicitOptions = norm.hasExplicitOptions
	entry.preparedConfig = norm.preparedConfig
	entry.preparedClientLSP = norm.preparedClientLSP
	entry.preparedClientLSPDef = norm.preparedClientLSPDef
	releasedWASMBytes := 0
	for _, r := range entry.resolvedCache {
		releasedWASMBytes += releaseWASMIfPresent(r)
	}
	clear(entry.resolvedCache)
	entry.resolvedOrder = nil
	entry.resolvedCacheBytes = 0
	if entry.costCache != nil {
		entry.costCache.clear()
		entry.costCache = nil
	}
	if entry.snapshot != nil && entry.snapshot.cost != nil {
		entry.snapshot.cost.clear()
	}
	if entry.lkgSnap != nil && entry.lkgSnap.cost != nil {
		entry.lkgSnap.cost.clear()
	}
	entry.snapshot = nil
	entry.lkgSnap = nil
	entry.lkgEdits = nil
	entry.deltaHistory = nil
	entry.semCache = nil
	entry.semanticBytes = 0

	e.analyzeEntryLocked(entry)
	entry.mu.Unlock()

	if releasedWASMBytes > 0 {
		wasm.MaybeReclaim(releasedWASMBytes)
	}

	e.enforceRetainedCacheBudget(uri)

	return nil
}

// CloseDocument removes uri and releases all of its cached analysis state from the engine.
func (e *Engine) CloseDocument(uri string) {
	e.docsMu.Lock()
	entry := e.docs[uri]
	delete(e.docs, uri)
	noDocsLeft := len(e.docs) == 0
	e.docsMu.Unlock()

	var releasedWASMBytes int
	if entry != nil {
		entry.mu.Lock()
		entry.closed = true
		releasedWASMBytes = entry.hibernateLocked(true)
		e.setEntryRetainedBytesLocked(entry, 0)
		entry.mu.Unlock()
	}

	if noDocsLeft && e.linter != nil {
		e.linter.ClearStatementCache()
	}
	if releasedWASMBytes > 0 {
		wasm.MaybeReclaim(releasedWASMBytes)
	}
}

// DocumentText returns the latest source text for uri.
func (e *Engine) DocumentText(uri string) (string, bool) {
	entry, ok := e.lookupEntry(uri)
	if !ok {
		return "", false
	}

	entry.mu.Lock()
	text := entry.text
	entry.mu.Unlock()

	return text, true
}

// DocumentContentGen returns the current monotonic content generation for uri.
func (e *Engine) DocumentContentGen(uri string) (uint64, bool) {
	entry, ok := e.lookupEntry(uri)
	if !ok {
		return 0, false
	}

	entry.mu.Lock()
	gen := entry.contentGen
	entry.mu.Unlock()

	return gen, true
}

// LineIndex returns the latest UTF-16 LineIndex for uri.
func (e *Engine) LineIndex(uri string) (*syntax.LineIndex, bool) {
	entry, ok := e.lookupEntry(uri)
	if !ok {
		return nil, false
	}

	entry.mu.Lock()
	idx, cached := e.lineIndexLocked(entry)
	entry.mu.Unlock()
	if cached {
		e.enforceRetainedCacheBudget(uri)
	}

	return idx, true
}

// lineIndexLocked returns a transient index for a hibernated document.
// Active documents retain a rebuilt index and charge it to their budget.
func (e *Engine) lineIndexLocked(entry *docEntry) (*syntax.LineIndex, bool) {
	if entry.lineIdx != nil {
		return entry.lineIdx, false
	}
	idx := syntax.NewLineIndex(entry.text)
	if entry.retainedBytes == 0 || entry.closed {
		return idx, false
	}
	entry.lineIdx = idx
	e.refreshEntryRetainedBytesLocked(entry)
	return idx, true
}

// InvalidateCost notifies the engine that cached dry-run cost estimates changed
// so cost diagnostics can refresh without re-running WASM SQL analysis.
func (e *Engine) InvalidateCost() {
	e.costGen.Add(1)
}

// UnresolvedTableRefs returns deduplicated TableRefs that missed catalog lookup
// during the latest analysis of uri (useful for CLI tools awaiting async fetches).
func (e *Engine) UnresolvedTableRefs(uri string) ([]catalog.TableRef, error) {
	_, snap, err := e.ensureSnapshot(uri)
	if err != nil {
		return nil, err
	}

	var refs []catalog.TableRef
	for _, st := range snap.Statements {
		refs = appendUniqueTableRefs(refs, st.UnresolvedRefs)
		refs = appendUniqueTableRefs(refs, st.PendingRefs)
	}

	return refs, nil
}

func (e *Engine) lookupEntry(uri string) (*docEntry, bool) {
	e.docsMu.RLock()
	entry, ok := e.docs[uri]
	e.docsMu.RUnlock()

	return entry, ok
}

func (e *Engine) ensureSnapshot(uri string) (*docEntry, *DocumentSnapshot, error) {
	entry, ok := e.lookupEntry(uri)
	if !ok {
		return nil, nil, ErrDocumentNotOpen
	}

	entry.touch(e.nextAccessSeq())
	entry.mu.Lock()
	previous := entry.snapshot
	snap := e.ensureEntrySnapshotLocked(entry)
	entry.mu.Unlock()

	if snap != previous {
		e.enforceRetainedCacheBudget(uri)
	}

	return entry, snap, nil
}

func (e *Engine) ensureEntrySnapshotLocked(entry *docEntry) *DocumentSnapshot {
	gen := e.catalogGen.Load()
	costGen := e.costGen.Load()
	if entry.snapshot == nil || entry.analyzedGen != gen {
		e.analyzeEntryLocked(entry)
	} else if entry.analyzedCostGen != costGen {
		cp := *entry.snapshot
		cp.cost = newCostMemo(entry.costCache)
		entry.costCache = cp.cost
		cp.Diagnostics = e.computeDiagnostics(&cp)
		entry.snapshot = &cp
		entry.analyzedCostGen = costGen
		e.refreshEntryRetainedBytesLocked(entry)
	}

	return entry.snapshot
}

type scriptState struct {
	*sqlir.ScriptAnalyzer
	probe map[string]bool
	// catalogChanges tells which cached analyses catalog updates made
	// stale; nil outside a document pass.
	catalogChanges *catalogChangeView
}

func newScriptState(
	store *catalog.Store,
	analyzerOpts *googlesql.AnalyzerOptions,
	parserOpts *googlesql.ParserOptions,
) (*scriptState, error) {
	sa, err := sqlir.NewScriptAnalyzer(store, analyzerOpts, sqlir.ScriptAnalyzerOptions{
		ParserOpts:        parserOpts,
		TrackDeclarations: true,
		KeepWASMOutputs:   true,
	})
	if err != nil {
		return nil, err
	}

	return &scriptState{ScriptAnalyzer: sa}, nil
}

func (e *Engine) analyzeEntryLocked(entry *docEntry) {
	gen := e.catalogGen.Load()
	entry.rescanIfDirtyLocked()
	proj := entry.projected
	spans := entry.splitProjectedStatementsLocked(proj.SQL)
	entry.beginCachePass(len(spans))

	var (
		ss             *scriptState
		pass           statementPass
		branches       []BranchAnalysis
		lintBranches   []linter.PreparedBranch
		hasPending     bool
		hasUnresolved  bool
		freshWASMBytes int
	)

	maxPinned := e.maxPinnedWASMHandles()
	maxStmts := e.maxParsedStatements()

	wasm.WithLock(func() {
		var err error
		ss, err = newScriptState(entry.cfg.Store, e.analyzerOpts, e.parserOpts)

		if err == nil {
			ss.catalogChanges = e.catalogChangesAt(gen)
			pass = e.analyzeStatementsLocked(entry, proj, spans, gen, ss, maxStmts, maxPinned)
		} else {
			pass.statements = []*AnalyzedStatement{}
		}
		prewarmBrokenStatementTables(entry.cfg.Store, pass.statements)
		branches, lintBranches = e.analyzeBranchesLocked(entry, proj)
		freshWASMBytes = pass.freshWASMBytes + entry.endCachePass(maxPinned)
		hasPending, hasUnresolved = collectCatalogStatus(ss, pass.statements)
		if ss != nil {
			e.catalogBuilds.Add(ss.CatalogBuilds())
		}
	})

	stmts := pass.statements
	allParsed := allStatementsParsed(stmts)
	var lkg lkgProvider
	if !allParsed && entry.lkgSnap != nil {
		lkg = lkgProvider{
			snap:  entry.lkgSnap,
			edits: slices.Clone(entry.lkgEdits),
		}
	}

	cost := newCostMemo(entry.costCache)
	entry.costCache = cost

	snap := &DocumentSnapshot{
		scanRevision:         entry.scanRevision,
		scannerChange:        entry.scannerChange,
		cost:                 cost,
		bounds:               &boundsMemo{},
		split:                projectedSplit{sql: proj.SQL, spans: spans},
		URI:                  entry.uri,
		Version:              entry.version,
		ContentGen:           entry.contentGen,
		Text:                 entry.text,
		FilePath:             entry.cfg.FilePath,
		Options:              entry.cfg.Options,
		DefaultOptions:       bqconfig.CloneOrDefaultLSPOptions(e.defaultOpts),
		HasExplicitOptions:   entry.hasExplicitOptions,
		PrintOptions:         entry.cfg.PrintOptions,
		LoadedConfig:         entry.cfg.LoadedConfig,
		ClientLint:           entry.cfg.ClientLint,
		ClientLintDefined:    entry.cfg.ClientLintDefined,
		ClientLSP:            entry.cfg.ClientLSP,
		ClientLSPDefined:     entry.cfg.ClientLSPDefined,
		preparedConfig:       entry.preparedConfig,
		preparedClientLSP:    entry.preparedClientLSP,
		preparedClientLSPDef: entry.preparedClientLSPDef,
		Store:                entry.cfg.Store,
		LineIndex:            entry.lineIdx,
		Tokens:               entry.tokens,
		TriggerMask:          entry.triggerMask,
		Projected:            proj,
		Statements:           stmts,
		privateStatements:    pass.privateStatements,
		Branches:             branches,
		lintBranches:         lintBranches,
		DeclaredVars:         ss.DeclaredVars(),
		TempTables:           ss.TempTables(),
		Routines:             ss.Routines(),
		RoutineDecls:         ss.RoutineDecls(),
		HasPendingTables:     hasPending,
		HasUnresolvedRefs:    hasUnresolved,
		StatementsTruncated:  pass.truncated,
		TruncatedSpan:        pass.truncatedSpan,
		origSpansOrdered:     areOrigSpansOrdered(stmts),
	}

	applySnapshotDirectives(snap)

	snap.sem = &semanticSnapshot{
		engine: e,
		entry:  entry,
		snap:   snap,
		prev:   entry.semCache,
		head:   entry.semHead,
		tail:   entry.semTail,
		lkg:    lkg,
	}

	snap.Diagnostics = e.computeDiagnostics(snap)

	if allParsed {
		// All statements parsed cleanly; release any prior LKG snapshot immediately
		// so valid edits never retain stale snapshots or clone full token arrays.
		entry.lkgSnap = nil
		entry.lkgEdits = nil
	}

	entry.analyzedGen = gen
	entry.analyzedCostGen = e.costGen.Load()
	entry.snapshot = snap
	e.refreshEntryRetainedBytesLocked(entry)

	wasm.MaybeReclaim(freshWASMBytes)
}

func collectCatalogStatus(ss *scriptState, stmts []*AnalyzedStatement) (pending, unresolved bool) {
	// A stale catalog would be rebuilt before any lookup, and a catalog
	// that made no lookups has no pending or unresolved tables.
	if ss != nil {
		if cat := ss.CatalogIfFresh(); cat != nil {
			pending = cat.HasPendingTables()
			unresolved = len(cat.UnresolvedRefs()) > 0
		}
	}

	for _, st := range stmts {
		if len(st.PendingRefs) > 0 {
			pending = true
		}

		if len(st.UnresolvedRefs) > 0 {
			unresolved = true
		}
	}

	return pending, unresolved
}

func allStatementsParsed(stmts []*AnalyzedStatement) bool {
	for _, st := range stmts {
		if st.ParseErr != nil {
			return false
		}
	}

	return true
}

func sha256String(h hash.Hash, s string, scratch []byte) [32]byte {
	h.Reset()
	for len(s) > 0 {
		n := copy(scratch, s)
		_, _ = h.Write(scratch[:n])
		s = s[n:]
	}
	var sum [32]byte
	h.Sum(sum[:0])

	return sum
}

// statementPass owns the per-document wrappers and accounts for results that
// cannot be kept in the resolved cache (for example, a syntax error).
type statementPass struct {
	statements        []*AnalyzedStatement
	privateStatements int
	truncated         bool
	truncatedSpan     syntax.ByteSpan
	freshWASMBytes    int
}

func (e *Engine) analyzeStatementsLocked(
	entry *docEntry,
	proj syntax.ProjectedSQL,
	spans []syntax.StatementSpan,
	gen uint64,
	ss *scriptState,
	maxStmts int,
	maxPinned int,
) statementPass {
	capStmts := min(len(spans), maxStmts)
	pass := statementPass{statements: make([]*AnalyzedStatement, 0, capStmts)}
	stmtSlab := make([]AnalyzedStatement, capStmts)
	var scratch statementData
	hasher := sha256.New()
	var hashScratch [1024]byte
	enforceSQLByteCap := e.maxPinnedWASM <= 0
	pinnedSQLBytes := 0

	for _, sp := range spans {
		stmtSQL := proj.SQL[sp.Start:sp.End]
		if strings.TrimSpace(stmtSQL) == "" {
			continue
		}

		origStart, origEnd := shadowSpanToBestOrig(proj.OffsetMap, sp.Start, sp.End)
		if len(pass.statements) >= maxStmts {
			pass.truncated = true
			pass.truncatedSpan = syntax.ByteSpan{Start: origStart, End: origEnd}
			return pass
		}

		releaseHandles := len(pass.statements) >= maxPinned ||
			(enforceSQLByteCap && pinnedSQLBytes+len(stmtSQL) > maxPinnedWASMSQLBytesPerDoc)

		stmtHash := sha256String(hasher, stmtSQL, hashScratch[:])
		prevParses := e.freshParses.Load()
		cachedAST := e.getOrParseASTLocked(entry, stmtSQL, stmtHash)
		freshParse := e.freshParses.Load() != prevParses

		// SQL takes the cache entry's copy of the same text, not stmtSQL:
		// resolved results derive strings from it and outlive this pass.
		st := &stmtSlab[len(pass.statements)]
		*st = AnalyzedStatement{
			ShadowSpan:    syntax.ByteSpan{Start: sp.Start, End: sp.End},
			OrigSpan:      syntax.ByteSpan{Start: origStart, End: origEnd},
			HasSemicolon:  sp.HasSemicolon,
			ASTStmt:       cachedAST.astStmt,
			astEntry:      cachedAST,
			statementData: &scratch,
		}
		scratch = statementData{
			SQL:            cachedAST.sql,
			Hash:           stmtHash,
			OverlayDigest:  ss.OverlayDigest(),
			FlatAST:        cachedAST.flatAST,
			ParseErr:       cachedAST.parseErr,
			ParseErrLine:   cachedAST.errLine,
			ParseErrCol:    cachedAST.errCol,
			ParseErrMsg:    cachedAST.errMsg,
			ParserTokens:   cachedAST.parserTokens,
			DryRunEligible: cachedAST.dryRunEligible,
			StmtKind:       cachedAST.stmtKind,
			ASTTableRefs:   cachedAST.astTableRefs,
		}

		var (
			cachedRes *cachedResolved
			hasRes    bool
		)
		prevAnalyses := e.freshAnalyses.Load()
		if cachedAST.parseErr == nil && (cachedAST.parsedOK || !isNilNode(cachedAST.astStmt)) {
			if cachedRes, hasRes = e.analyzeCachedStatementLocked(entry, proj.OffsetMap, sp.Start, st, gen, ss); hasRes {
				entry.markResolvedActive(cachedRes)
			}
		}
		freshAnalyze := e.freshAnalyses.Load() != prevAnalyses

		deltaPinned, deltaFresh := manageStmtWASMHandlesLocked(
			st, cachedAST, cachedRes, hasRes, len(stmtSQL), releaseHandles, freshParse || freshAnalyze,
		)
		pinnedSQLBytes += deltaPinned
		pass.freshWASMBytes += deltaFresh

		pass.addStatement(st, cachedRes)
	}

	return pass
}

// addStatement detaches st from the reusable scratch before publishing it.
func (p *statementPass) addStatement(st *AnalyzedStatement, res *cachedResolved) {
	p.statements = append(p.statements, st)
	if res != nil && res.statementData != nil && res.statementData.FlatAST == st.FlatAST && res.statementData.OverlayDigest == st.OverlayDigest {
		st.statementData = res.statementData
		return
	}
	data := *st.statementData
	st.statementData = &data
	if res != nil {
		res.statementData = &data
	} else {
		p.privateStatements++
	}
}

func manageStmtWASMHandlesLocked(
	st *AnalyzedStatement,
	ast *cachedAST,
	res *cachedResolved,
	hasRes bool,
	stmtLen int,
	releaseHandles bool,
	didFreshWASM bool,
) (pinnedDelta, freshDelta int) {
	if releaseHandles {
		// Retain lightweight pure-Go IR/tokens/diagnostics, but release
		// C++/WASM handles immediately so large files stay bounded in WASM RAM.
		ast.releaseWASM()
		if hasRes {
			res.releaseWASM()
		}
		st.ASTStmt = nil
		st.ResolvedStmt = nil
		st.ResolvedStmts = nil
		st.Catalog = nil
		if didFreshWASM {
			wasm.MaybeReclaim(max(stmtLen, minWASMReclaimBytes))
		}

		return 0, 0
	}

	if ast.hasWASM() || (hasRes && res.hasWASM()) {
		pinnedDelta = stmtLen
	}
	if didFreshWASM {
		freshDelta = stmtLen
	}

	return pinnedDelta, freshDelta
}

func shadowSpanToBestOrig(om *syntax.OffsetMap, sStart, sEnd int) (int, int) {
	if om == nil {
		return sStart, sEnd
	}

	os, _ := om.ShadowByteToOrig(sStart)
	oe, _ := om.ShadowByteToOrig(sEnd)
	if oe < os {
		oe = os
	}

	return os, oe
}

func (e *Engine) getOrParseASTLocked(entry *docEntry, stmtSQL string, stmtHash [32]byte) *cachedAST {
	if c, ok := entry.astCache[stmtHash]; ok {
		entry.markASTActive(c)

		return c
	}

	// stmtSQL is a substring of this pass's projected document. Everything
	// the cache entry keeps (and the resolved entry built from its text)
	// would pin that whole document across later edits, so keep a copy of
	// the statement alone.
	stmtSQL = strings.Clone(stmtSQL)

	e.freshParses.Add(1)
	out, astStmt, parseErr := e.parseSingleStatementWASM(stmtSQL)
	var (
		errLine, errCol int
		errMsg          string
		parserTokens    []ByteSemanticToken
		dryRunEligible  bool
		stmtKind        StatementKind
		astTableRefs    [][]string
		flatAST         *sqlir.FlatAST
	)

	if parseErr != nil {
		errLine, errCol, errMsg = parseGoogleSQLError(parseErr)
	} else if !isNilNode(astStmt) {
		stmtTokens, stmtMask := syntax.ScanWithFlags(stmtSQL)
		flatAST, _ = sqlir.ExtractFlatASTLocked(stmtSQL, astStmt, stmtTokens, stmtMask)
		parserTokens = extractFlatASTTokens(flatAST)
		dryRunEligible = isDryRunEligibleFlatAST(flatAST)
		stmtKind = classifyFlatASTStatement(flatAST)
		astTableRefs = collectFlatASTTablePartsList(flatAST)
	}

	c := &cachedAST{
		sql:            stmtSQL,
		parserOut:      out,
		astStmt:        astStmt,
		parsedOK:       parseErr == nil && !isNilNode(astStmt),
		flatAST:        flatAST,
		parseErr:       parseErr,
		errLine:        errLine,
		errCol:         errCol,
		errMsg:         errMsg,
		parserTokens:   parserTokens,
		dryRunEligible: dryRunEligible,
		stmtKind:       stmtKind,
		astTableRefs:   astTableRefs,
	}
	c.estBytes = c.computeBaseBytes()
	entry.markASTActive(c)

	putASTCacheLocked(entry, stmtHash, c)

	return c
}

func (e *Engine) parseSingleStatementWASM(stmtSQL string) (*googlesql.ParserOutput, googlesql.ASTStatementNode, error) {
	resume, err := googlesql.NewParseResumeLocationFromString(stmtSQL)
	if err != nil {
		return nil, nil, err
	}

	out, err := googlesql.ParseNextScriptStatement(resume, e.parserOpts)
	if err != nil {
		if !syntax.HasGoogleSQLErrorLocation(err) {
			if _, scriptErr := googlesql.ParseScript(stmtSQL, e.parserOpts, bqlang.DefaultErrorMessageOptions()); scriptErr != nil {
				return nil, nil, scriptErr
			}
		}

		return nil, nil, err
	}

	stmt, stmtErr := out.Statement()
	if stmtErr != nil || isNilNode(stmt) {
		return out, nil, stmtErr
	}

	return out, stmt, nil
}

func putASTCacheLocked(entry *docEntry, key [32]byte, val *cachedAST) {
	if entry.astCache == nil {
		entry.astCache = make(map[[32]byte]*cachedAST)
	}
	if _, exists := entry.astCache[key]; !exists {
		entry.astOrder = append(entry.astOrder, key)
	}

	entry.astCache[key] = val
}

func (e *Engine) analyzeCachedStatementLocked(
	entry *docEntry,
	om *syntax.OffsetMap,
	shadowStart int,
	st *AnalyzedStatement,
	gen uint64,
	ss *scriptState,
) (*cachedResolved, bool) {
	key := resolvedCacheKey{
		stmtHash:       st.Hash,
		overlayDigest:  ss.OverlayDigest(),
		defaultProject: entry.cfg.Options.DefaultProject,
		defaultDataset: entry.cfg.Options.DefaultDataset,
	}

	if cached, ok := entry.resolvedCache[key]; ok && !ss.catalogChanges.stale(cached) &&
		!ss.anyUnresolvedNowCached(cached.unresolvedRefs) {
		applyCachedResolvedToStmt(st, cached)
		declaredVars, tempTables := reprojectDeclarations(om, shadowStart, cached.declaredVars, cached.tempTables)
		st.TempTables = tempTables
		routineDecls := reprojectRoutineDecls(om, shadowStart, cached.routineDecls)
		ss.ReplayOverlay(declaredVars, tempTables, cached.routines)
		ss.ReplayRoutineDecls(routineDecls)

		return cached, true
	}

	if strings.Contains(st.SQL, "__bqpls_expr_") {
		st.HasExprPlaceholder = true

		return nil, false
	}

	e.freshAnalyses.Add(1)
	res := &cachedResolved{sqlBytes: len(st.SQL)}
	astStmt := st.ASTStmt
	var tmpOut *googlesql.ParserOutput
	if isNilNode(astStmt) {
		tmpOut, astStmt, _ = e.parseSingleStatementWASM(st.SQL)
	}
	if !isNilNode(astStmt) {
		e.processParsedStatementWASM(st.SQL, om, shadowStart, astStmt, st.FlatAST, ss, res)
	}
	runtime.KeepAlive(tmpOut)
	res.analyzedGen = gen
	res.catalogDeps, res.catalogDepsAll = statementCatalogDeps(st.FlatAST, res, ss.Store().DefaultProject(), ss.Store().DefaultDataset())
	res.estBytes = res.computeBytes()
	putResolvedCacheLocked(entry, key, res)
	applyCachedResolvedToStmt(st, res)

	return res, true
}

func applyCachedResolvedToStmt(st *AnalyzedStatement, res *cachedResolved) {
	st.ResolvedStmt = res.resolvedStmt
	st.ResolvedStmts = res.resolvedStmts
	st.InnerResults = res.innerResults
	st.Catalog = res.catalog
	st.AnalyzeErr = res.analyzeErr
	st.AnalyzeErrLine = res.errLine
	st.AnalyzeErrCol = res.errCol
	st.AnalyzeErrMsg = res.errMsg
	st.ResolvedTokens = res.resolvedTokens
	st.FlatResolved = res.flatResolved
	st.ScannedTables = res.scannedTables
	st.UnresolvedRefs = res.unresolvedRefs
	st.PendingRefs = res.pendingRefs
	st.TempTables = res.tempTables
	st.Routines = res.routines
	st.HasExprPlaceholder = res.hasExprPlaceholder
}

func putResolvedCacheLocked(entry *docEntry, key resolvedCacheKey, val *cachedResolved) {
	if entry.resolvedCache == nil {
		entry.resolvedCache = make(map[resolvedCacheKey]*cachedResolved)
	}
	if _, exists := entry.resolvedCache[key]; !exists {
		entry.resolvedOrder = append(entry.resolvedOrder, key)
	}

	entry.resolvedCache[key] = val
}

func (e *Engine) processParsedStatementWASM(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	astStmt googlesql.ASTStatementNode,
	flatAST *sqlir.FlatAST,
	ss *scriptState,
	res *cachedResolved,
) {
	var out sqlir.ScriptStatementResult
	ss.ProcessStatementLocked(sqlir.ScriptStatementInput{
		SQL:         stmtSQL,
		ASTStmt:     astStmt,
		FlatAST:     flatAST,
		OffsetMap:   om,
		ShadowStart: shadowStart,
		OnResolved: func(nodeFlat *sqlir.FlatAST, fr *sqlir.FlatResolved) {
			res.resolvedTokens = append(res.resolvedTokens, extractFlatResolvedTokens(nodeFlat, fr)...)
			res.scannedTables = append(res.scannedTables, collectScannedTablesFromFlatResolved(fr)...)
		},
	}, &out)

	res.analyzerOut = out.AnalyzerOut
	res.analyzerOuts = out.AnalyzerOuts
	res.catalog = out.Catalog
	res.resolvedStmt = out.ResolvedStmt
	res.resolvedStmts = out.ResolvedStmts
	res.loopQueries = out.LoopQueries
	res.flatResolved = out.FlatResolved
	res.innerResults = out.InnerResults
	res.analyzeErr = out.AnalyzeErr
	res.errLine = out.AnalyzeErrLine
	res.errCol = out.AnalyzeErrCol
	res.errMsg = out.AnalyzeErrMsg
	res.unresolvedRefs = out.UnresolvedRefs
	res.pendingRefs = out.PendingRefs
	res.suggestTargets = out.SuggestTargets
	res.declaredVars = out.DeclaredVars
	res.tempTables = out.TempTables
	res.routines = out.Routines
	res.routineDecls = out.RoutineDecls
	res.hasExprPlaceholder = out.HasExprPlaceholder
}

func tableRefKeySet(refs []catalog.TableRef) map[string]struct{} {
	if len(refs) == 0 {
		return nil
	}

	out := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		out[strings.ToLower(ref.FullName())] = struct{}{}
	}

	return out
}

func normalizeASTTableParts(parts []string) []string {
	cleaned := make([]string, 0, len(parts))
	for _, raw := range parts {
		if seg := strings.Trim(raw, "`"); seg != "" {
			cleaned = append(cleaned, seg)
		}
	}

	if len(cleaned) != 1 {
		return cleaned
	}

	var split []string
	for seg := range strings.SplitSeq(cleaned[0], ".") {
		if seg = strings.Trim(seg, "`"); seg != "" {
			split = append(split, seg)
		}
	}

	if len(split) > 3 {
		return []string{
			strings.Join(split[:len(split)-2], "."),
			split[len(split)-2],
			split[len(split)-1],
		}
	}

	return split
}

func appendUniqueTableRefs(dst, add []catalog.TableRef) []catalog.TableRef {
	if len(add) == 0 {
		return dst
	}

	seen := tableRefKeySet(dst)
	if seen == nil {
		seen = make(map[string]struct{}, len(add))
	}

	for _, ref := range add {
		key := strings.ToLower(ref.FullName())
		if _, exists := seen[key]; exists {
			continue
		}

		seen[key] = struct{}{}
		dst = append(dst, ref)
	}

	return dst
}

func tableRefFromPath(parts []string, defaultProj, defaultDS string) catalog.TableRef {
	var buf [3]string
	n := 0
	for _, raw := range parts {
		seg := strings.Trim(raw, "`")
		if seg == "" {
			continue
		}
		if n >= len(buf) {
			return tableRefFromPathSlow(parts, defaultProj, defaultDS)
		}
		buf[n] = seg
		n++
	}

	if n == 1 && strings.IndexByte(buf[0], '.') >= 0 {
		seg0 := buf[0]
		n = 0
		for seg := range strings.SplitSeq(seg0, ".") {
			seg = strings.Trim(seg, "`")
			if seg == "" {
				continue
			}
			if n >= len(buf) {
				return tableRefFromPathSlow(parts, defaultProj, defaultDS)
			}
			buf[n] = seg
			n++
		}
	}

	switch n {
	case 1:
		return catalog.TableRef{Project: defaultProj, Dataset: defaultDS, Table: buf[0]}
	case 2:
		return catalog.TableRef{Project: defaultProj, Dataset: buf[0], Table: buf[1]}
	case 3:
		return catalog.TableRef{Project: buf[0], Dataset: buf[1], Table: buf[2]}
	default:
		return catalog.TableRef{}
	}
}

func tableRefFromPathSlow(parts []string, defaultProj, defaultDS string) catalog.TableRef {
	norm := normalizeASTTableParts(parts)
	if len(norm) > 3 {
		norm = []string{
			strings.Join(norm[:len(norm)-2], "."),
			norm[len(norm)-2],
			norm[len(norm)-1],
		}
	}

	switch len(norm) {
	case 1:
		return catalog.TableRef{Project: defaultProj, Dataset: defaultDS, Table: norm[0]}
	case 2:
		return catalog.TableRef{Project: defaultProj, Dataset: norm[0], Table: norm[1]}
	case 3:
		return catalog.TableRef{Project: norm[0], Dataset: norm[1], Table: norm[2]}
	default:
		return catalog.TableRef{}
	}
}

func prewarmBrokenStatementTables(store *catalog.Store, stmts []*AnalyzedStatement) {
	if store == nil {
		return
	}

	defProj := store.DefaultProject()
	defDS := store.DefaultDataset()
	temps := make(map[string]struct{})

	for _, st := range stmts {
		if st == nil {
			continue
		}

		if st.ParseErr == nil {
			if st.FlatAST != nil {
				addFlatASTTempTables(st.FlatAST, temps)
			}
			continue
		}

		if st.SQL == "" {
			continue
		}

		for _, ref := range extractTableRefsFromTokensWithTemps(st.SQL, defProj, defDS, temps) {
			_, _ = store.BorrowTable(ref)
		}
		addUnparsedTempTables(st.SQL, temps)
	}
}

func extractTableRefsFromTokens(sql, defProj, defDS string) []catalog.TableRef {
	return extractTableRefsFromTokensWithTemps(sql, defProj, defDS, nil)
}

func extractTableRefsFromTokensWithTemps(sql, defProj, defDS string, temps map[string]struct{}) []catalog.TableRef {
	tables := statementTablesFromTokens(sql, temps)
	if len(tables) == 0 {
		return nil
	}

	refs := make([]catalog.TableRef, 0, len(tables))
	for _, t := range tables {
		ref := tableRefFromPath(t.parts, defProj, defDS)
		if ref.Table != "" {
			refs = append(refs, ref)
		}
	}

	return refs
}

func (e *Engine) analyzeBranchesLocked(
	entry *docEntry,
	proj syntax.ProjectedSQL,
) ([]BranchAnalysis, []linter.PreparedBranch) {
	if len(proj.Branches) == 0 {
		return nil, nil
	}

	hasher := sha256.New()
	var hashScratch [1024]byte
	resolved := syntax.ResolveBranches(entry.text, entry.tokens, proj.Branches, func(stmtSQL string) (*cachedAST, bool) {
		c := e.getOrParseASTLocked(entry, stmtSQL, sha256String(hasher, stmtSQL, hashScratch[:]))

		return c, c.parseErr == nil && (c.parsedOK || !isNilNode(c.astStmt))
	})

	out := make([]BranchAnalysis, 0, len(resolved))
	for _, res := range resolved {
		out = append(out, branchAnalysis(res))
	}

	return out, linter.PrepareBranches(resolved, lintStmtEntry)
}

// lintStmtEntry maps a parsed statement to the linter's view of it.
func lintStmtEntry(c *cachedAST) linter.StmtArenaEntry {
	return linter.StmtArenaEntry{
		FlatAST:      c.flatAST,
		ParseErr:     c.parseErr,
		ParseErrLine: c.errLine,
		ParseErrCol:  c.errCol,
		ParseErrMsg:  c.errMsg,
	}
}

// branchAnalysis collects the parser tokens inside the branch body and its
// first parse error from the statements the branch was checked in.
func branchAnalysis(res syntax.BranchResolution[*cachedAST]) BranchAnalysis {
	br := res.Branch
	om := res.Projection.OffsetMap
	ba := BranchAnalysis{Branch: br}
	for _, st := range res.Statements {
		appendBranchTokens(&ba, om, st.Span.Start, br, st.Result.parserTokens)
		recordBranchParseError(&ba, om, st.Span.Start, br, st.SQL, st.Result)
	}

	return ba
}

func appendBranchTokens(
	ba *BranchAnalysis,
	om *syntax.OffsetMap,
	shadowStart int,
	br syntax.BranchSpan,
	parserTokens []ByteSemanticToken,
) {
	for _, pt := range parserTokens {
		os, oe, ok := shadowSpanToOrig(om, shadowStart+pt.Start, shadowStart+pt.End)
		if ok && os >= br.BodyStart && oe <= br.BodyEnd {
			nt := pt
			nt.Start = os
			nt.End = oe
			ba.OrigTokens = append(ba.OrigTokens, nt)
		}
	}
}

func recordBranchParseError(
	ba *BranchAnalysis,
	om *syntax.OffsetMap,
	shadowStart int,
	br syntax.BranchSpan,
	stmtSQL string,
	cachedAST *cachedAST,
) {
	if cachedAST.parseErr == nil || ba.HasParseErr || cachedAST.errLine <= 0 {
		return
	}

	li := syntax.NewLineIndex(stmtSQL)
	localOff := li.ByteOffsetFromGoogleSQL(cachedAST.errLine, cachedAST.errCol)
	origOff, ok := om.ShadowByteToOrig(shadowStart + localOff)
	if ok && origOff >= br.BodyStart && origOff < br.BodyEnd && !strings.Contains(cachedAST.errMsg, "__bqpls_expr_") {
		ba.HasParseErr = true
		ba.ParseErrMsg = cachedAST.errMsg
		ba.ParseErrOrig = origOff
	}
}

func parseGoogleSQLError(err error) (line, col int, msg string) {
	return syntax.ParseGoogleSQLError(err)
}

// areOrigSpansOrdered reports whether every statement is non-nil with
// monotonic, non-overlapping OrigSpans (Start >= prevEnd and End >= Start).
func areOrigSpansOrdered(stmts []*AnalyzedStatement) bool {
	prevEnd := 0
	for _, st := range stmts {
		if st == nil || st.OrigSpan.Start < prevEnd || st.OrigSpan.End < st.OrigSpan.Start {
			return false
		}
		prevEnd = st.OrigSpan.End
	}

	return true
}

// StatementAtByte returns the first AnalyzedStatement whose OrigSpan covers
// origOff, or (nil, false) when none does.
func (s *DocumentSnapshot) StatementAtByte(origOff int) (*AnalyzedStatement, bool) {
	if s == nil {
		return nil, false
	}

	if s.origSpansOrdered {
		i, _ := slices.BinarySearchFunc(s.Statements, origOff, func(st *AnalyzedStatement, off int) int {
			if st.OrigSpan.End < off {
				return -1
			}

			return 1
		})
		if i < len(s.Statements) {
			st := s.Statements[i]
			if origOff >= st.OrigSpan.Start && origOff <= st.OrigSpan.End {
				return st, true
			}
		}

		return nil, false
	}

	for _, st := range s.Statements {
		if origOff >= st.OrigSpan.Start && origOff <= st.OrigSpan.End {
			return st, true
		}
	}

	return nil, false
}
