package analysis

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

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

	closed        bool
	retainedBytes int64
	lastUsedSeq   atomic.Uint64
}

func (entry *docEntry) touch(seq uint64) {
	entry.lastUsedSeq.Store(seq)
}

func (entry *docEntry) estimateRetainedBytesLocked() int64 {
	var total int64
	if entry.lineIdx != nil {
		total += int64(entry.lineIdx.EstimatedBytes())
	}
	total += int64(cap(entry.tokens)) * 24
	total += int64(cap(entry.projTokens)) * 24
	if entry.projected.SQL != entry.text {
		total += int64(len(entry.projected.SQL))
	}
	if entry.semCache != nil {
		total += int64(entry.semCache.estimatedBytes())
	}
	total += entry.astCacheBytes + entry.resolvedCacheBytes
	total += int64(cap(entry.astOrder))*32 + int64(cap(entry.resolvedOrder))*96
	if entry.snapshot != nil {
		total += int64(len(entry.snapshot.Statements)) * 448
		total += int64(len(entry.snapshot.Branches)) * 96
		total += int64(len(entry.snapshot.lintBranches)) * 128
	}
	if entry.lkgSnap != nil {
		total += int64(len(entry.lkgSnap.Text))
		if entry.lkgSnap.LineIndex != nil {
			total += int64(entry.lkgSnap.LineIndex.EstimatedBytes())
		}
		total += int64(cap(entry.lkgSnap.Tokens)) * 24
		total += int64(len(entry.lkgSnap.Statements)) * 448
		total += int64(len(entry.lkgSnap.Branches)) * 96
		total += int64(len(entry.lkgSnap.lintBranches)) * 128
	}
	total += int64(cap(entry.lkgEdits)) * 24
	total += entry.costCache.estimatedBytes()
	for _, dh := range entry.deltaHistory {
		total += int64(cap(dh.paged.pages)) * 32
	}

	return total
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
		if c.hasWASM() {
			releasedWASMBytes += c.wasmSQLBytes()
		}
		c.releaseWASM()
	}
	for _, r := range entry.resolvedCache {
		if r.hasWASM() {
			releasedWASMBytes += r.wasmSQLBytes()
		}
		r.releaseWASM()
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

	lastPass      uint64
	estBytes      int
	sqlBytes      int
	wasWASMBacked bool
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
type InnerAnalyzeResult struct {
	AnalyzeErr         error
	ErrLine            int
	ErrCol             int
	ErrMsg             string
	UnresolvedRefs     []catalog.TableRef
	PendingRefs        []catalog.TableRef
	HasExprPlaceholder bool
}

// DeclaredVarInfo records a DECLARE variable extracted from a script statement.
type DeclaredVarInfo struct {
	Name          string
	TypeSQL       string
	TypeName      string
	LocalStart    int
	LocalEnd      int
	LocalScopeEnd int
	OrigSpan      syntax.ByteSpan
	BlockScoped   bool
	ScopeSpan     syntax.ByteSpan
}

// TempTableInfo records a CREATE [TEMP] TABLE schema extracted from a statement.
type TempTableInfo struct {
	Ref       catalog.TableRef
	Meta      *catalog.TableMeta
	LocalSpan syntax.ByteSpan
	OrigSpan  syntax.ByteSpan
}

// AnalyzedStatement holds cached AST and ResolvedAST products for one statement.
type AnalyzedStatement struct {
	ShadowSpan         syntax.ByteSpan
	OrigSpan           syntax.ByteSpan
	SQL                string
	Hash               [32]byte
	ASTStmt            googlesql.ASTStatementNode
	FlatAST            *sqlir.FlatAST
	ParseErr           error
	ParseErrLine       int
	ParseErrCol        int
	ParseErrMsg        string
	ResolvedStmt       googlesql.ResolvedStatementNode
	ResolvedStmts      []googlesql.ResolvedStatementNode
	InnerResults       []InnerAnalyzeResult
	Catalog            *catalog.Catalog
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
	UnresolvedRefs     []catalog.TableRef
	PendingRefs        []catalog.TableRef
	DeclaredVars       []DeclaredVarInfo
	TempTables         []TempTableInfo
	Routines           []catalog.ScriptRoutine
	HasExprPlaceholder bool

	// astEntry is the AST cache entry the statement came from; it holds
	// products computed on demand from the statement text alone.
	astEntry *cachedAST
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
}

// projectedSplit is a split of sql into statements.
type projectedSplit struct {
	sql   string
	spans []syntax.StatementSpan
}

// NewEngine creates an incremental analysis Engine using defaultStore and defaultOpts.
func NewEngine(defaultStore *catalog.Store, defaultOpts *bqconfig.LSPOptions) (*Engine, error) {
	opts := cloneLSPOptions(defaultOpts)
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

func cloneLSPOptions(opts *bqconfig.LSPOptions) *bqconfig.LSPOptions {
	if opts == nil {
		return bqconfig.DefaultLSPOptions()
	}

	return opts.Clone()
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
		Options:      cloneLSPOptions(e.defaultOpts),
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
		out.Options = cloneLSPOptions(cfg.Options)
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
		if r.hasWASM() {
			releasedWASMBytes += r.wasmSQLBytes()
		}
		r.releaseWASM()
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
	idx := entry.lineIdx
	if idx == nil {
		idx = syntax.NewLineIndex(entry.text)
		entry.lineIdx = idx
	}
	entry.mu.Unlock()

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
	reanalyzed := entry.snapshot == nil || entry.analyzedGen != e.catalogGen.Load()
	snap := e.ensureEntrySnapshotLocked(entry)
	entry.mu.Unlock()

	if reanalyzed {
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
	}

	return entry.snapshot
}

type blockVarRestore struct {
	lower   string
	prev    DeclaredVarInfo
	hadPrev bool
}

type blockScopeFrame struct {
	localEnd int
	origEnd  int
	unbinds  []func()
	restores []blockVarRestore
}

type scriptState struct {
	store            *catalog.Store
	tf               *googlesql.TypeFactory
	overlay          *catalog.ScriptOverlay
	analyzerOpts     *googlesql.AnalyzerOptions
	cat              *catalog.Catalog
	declaredVars     map[string]DeclaredVarInfo
	allDeclVars      []DeclaredVarInfo
	topLevelDeclVars uint64
	blockScopes      []blockScopeFrame
	overlayTables    map[string]*catalog.TableMeta
	allTempTbls      []TempTableInfo
	allRoutines      []catalog.ScriptRoutine
	varHash          [32]byte
	tblHash          [32]byte
	routineHash      [32]byte
	hashedDeclVars   int
	hashedTempTbls   int
	hashedRoutines   int
	overlayHash      [32]byte
	// loopUntyped names the variables of enclosing FOR ... IN loops whose
	// query failed to analyze; see catalog.IsUntypedLoopVariableError.
	loopUntyped []string
	probe       map[string]bool
	// catalogChanges tells which cached analyses catalog updates made
	// stale; nil outside a document pass.
	catalogChanges *catalogChangeView

	// catStale is set when the overlay gained variables since cat was
	// built. A catalog copies the overlay's variables when it is built, so
	// catalog() rebuilds it before its next use. Rebuilding at every
	// DECLARE instead made a pass over a script with D cached DECLAREs
	// build D catalogs of up to D constants each, on every keystroke.
	catStale bool
	// catalogBuilds counts catalogs built for this state.
	catalogBuilds uint64
}

func newScriptState(store *catalog.Store, analyzerOpts *googlesql.AnalyzerOptions) (*scriptState, error) {
	tf, err := googlesql.NewTypeFactory()
	if err != nil {
		return nil, err
	}

	overlay, err := catalog.NewScriptOverlay(tf)
	if err != nil {
		return nil, err
	}

	cat, err := catalog.NewCatalogForAnalysis(store, nil, overlay)
	if err != nil {
		return nil, err
	}

	return &scriptState{
		store:         store,
		tf:            tf,
		overlay:       overlay,
		analyzerOpts:  analyzerOpts,
		cat:           cat,
		declaredVars:  make(map[string]DeclaredVarInfo),
		catalogBuilds: 1,
	}, nil
}

// catalog returns the analysis catalog with every variable the overlay
// holds, rebuilding it first if variables were added since it was built.
// If the rebuild fails, the previous catalog stays in use.
func (s *scriptState) catalog() *catalog.Catalog {
	if s.catStale {
		s.catStale = false
		s.catalogBuilds++

		if cat, err := catalog.NewCatalogForAnalysis(s.store, nil, s.overlay); err == nil {
			s.cat = cat
		}
	}

	return s.cat
}

func appendLowerUnicode(dst []byte, s string) []byte {
	return append(dst, strings.ToLower(s)...)
}

func appendLowerBytes(dst []byte, s string) []byte {
	for i := range len(s) {
		c := s[i]
		if c >= 0x80 {
			return appendLowerUnicode(dst[:len(dst)-i], s)
		}

		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}

		dst = append(dst, c)
	}

	return dst
}

func hashTempTableOverlay(prev [32]byte, tt *TempTableInfo, scratch []byte) [32]byte {
	scratch = append(scratch[:0], prev[:]...)
	scratch = append(scratch, 'T', ':')
	scratch = appendLowerBytes(scratch, tt.Ref.FullName())
	if tt.Meta != nil {
		if tt.Meta.IsTemp {
			scratch = append(scratch, ':', '1')
		} else {
			scratch = append(scratch, ':', '0')
		}

		for j := range tt.Meta.Schema {
			scratch = append(scratch, ':')
			scratch = appendLowerBytes(scratch, tt.Meta.Schema[j].Name)
			scratch = append(scratch, '/')
			scratch = append(scratch, tt.Meta.Schema[j].SQLType()...)
		}
	}

	scratch = append(scratch, 0)

	return sha256.Sum256(scratch)
}

func (s *scriptState) updateOverlayDigest() {
	var stackBuf [256]byte

	if s.hashedDeclVars < len(s.allDeclVars) {
		newVars := s.allDeclVars[s.hashedDeclVars:]
		s.hashedDeclVars = len(s.allDeclVars)
		for i := range newVars {
			dv := &newVars[i]
			if dv.BlockScoped {
				continue
			}
			s.topLevelDeclVars++
			buf := append(stackBuf[:0], s.varHash[:]...)
			buf = append(buf, 'V', ':')
			buf = appendLowerBytes(buf, dv.Name)
			buf = append(buf, '=')
			buf = append(buf, dv.TypeSQL...)
			buf = append(buf, 0)
			s.varHash = sha256.Sum256(buf)
		}
	}

	if s.hashedTempTbls < len(s.allTempTbls) {
		newTbls := s.allTempTbls[s.hashedTempTbls:]
		s.hashedTempTbls = len(s.allTempTbls)
		for i := range newTbls {
			s.tblHash = hashTempTableOverlay(s.tblHash, &newTbls[i], stackBuf[:0])
		}
	}

	if s.hashedRoutines < len(s.allRoutines) {
		newRoutines := s.allRoutines[s.hashedRoutines:]
		s.hashedRoutines = len(s.allRoutines)
		for i := range newRoutines {
			r := &newRoutines[i]
			buf := append(stackBuf[:0], s.routineHash[:]...)
			buf = append(buf, 'R', ':')
			buf = append(buf, r.Fingerprint()...)
			buf = append(buf, 0)
			s.routineHash = sha256.Sum256(buf)
		}
	}

	var combined [32*3 + 8]byte
	copy(combined[0:32], s.varHash[:])
	copy(combined[32:64], s.tblHash[:])
	copy(combined[64:96], s.routineHash[:])
	binary.LittleEndian.PutUint64(combined[96:104], s.topLevelDeclVars+uint64(len(s.allTempTbls))+uint64(len(s.allRoutines)))
	s.overlayHash = sha256.Sum256(combined[:])
}

func (e *Engine) analyzeEntryLocked(entry *docEntry) {
	gen := e.catalogGen.Load()
	entry.rescanIfDirtyLocked()
	proj := entry.projected
	spans := entry.splitProjectedStatementsLocked(proj.SQL)
	entry.beginCachePass(len(spans))

	var (
		ss             *scriptState
		stmts          []*AnalyzedStatement
		truncated      bool
		truncatedSpan  syntax.ByteSpan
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
		ss, err = newScriptState(entry.cfg.Store, e.analyzerOpts)
		stmts = make([]*AnalyzedStatement, 0, min(len(spans), maxStmts))
		if err == nil {
			ss.catalogChanges = e.catalogChangesAt(gen)
			stmts, truncated, truncatedSpan, freshWASMBytes = e.analyzeStatementsLocked(entry, proj, spans, gen, ss, maxStmts, maxPinned)
		}
		prewarmBrokenStatementTables(entry.cfg.Store, stmts)
		branches, lintBranches = e.analyzeBranchesLocked(entry, proj)
		freshWASMBytes += entry.endCachePass(maxPinned)
		hasPending, hasUnresolved = collectCatalogStatus(ss, stmts)
		if ss != nil {
			e.catalogBuilds.Add(ss.catalogBuilds)
		}
	})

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
		cost:                 cost,
		bounds:               &boundsMemo{},
		split:                projectedSplit{sql: proj.SQL, spans: spans},
		URI:                  entry.uri,
		Version:              entry.version,
		ContentGen:           entry.contentGen,
		Text:                 entry.text,
		FilePath:             entry.cfg.FilePath,
		Options:              entry.cfg.Options,
		DefaultOptions:       cloneLSPOptions(e.defaultOpts),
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
		Branches:             branches,
		lintBranches:         lintBranches,
		DeclaredVars:         ssVars(ss),
		TempTables:           ssTables(ss),
		Routines:             ssRoutines(ss),
		HasPendingTables:     hasPending,
		HasUnresolvedRefs:    hasUnresolved,
		StatementsTruncated:  truncated,
		TruncatedSpan:        truncatedSpan,
	}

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

func ssVars(ss *scriptState) []DeclaredVarInfo {
	if ss == nil {
		return nil
	}

	return append([]DeclaredVarInfo(nil), ss.allDeclVars...)
}

func ssTables(ss *scriptState) []TempTableInfo {
	if ss == nil {
		return nil
	}

	return append([]TempTableInfo(nil), ss.allTempTbls...)
}

func ssRoutines(ss *scriptState) []catalog.ScriptRoutine {
	if ss == nil {
		return nil
	}

	return append([]catalog.ScriptRoutine(nil), ss.allRoutines...)
}

func collectCatalogStatus(ss *scriptState, stmts []*AnalyzedStatement) (pending, unresolved bool) {
	// A stale catalog would be rebuilt before any lookup, and a catalog
	// that made no lookups has no pending or unresolved tables.
	if ss != nil && ss.cat != nil && !ss.catStale {
		pending = ss.cat.HasPendingTables()
		unresolved = len(ss.cat.UnresolvedRefs()) > 0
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

func (e *Engine) analyzeStatementsLocked(
	entry *docEntry,
	proj syntax.ProjectedSQL,
	spans []syntax.StatementSpan,
	gen uint64,
	ss *scriptState,
	maxStmts int,
	maxPinned int,
) (stmts []*AnalyzedStatement, truncated bool, truncatedSpan syntax.ByteSpan, freshWASMBytes int) {
	capStmts := min(len(spans), maxStmts)
	stmts = make([]*AnalyzedStatement, 0, capStmts)
	stmtSlab := make([]AnalyzedStatement, capStmts)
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
		if len(stmts) >= maxStmts {
			return stmts, true, syntax.ByteSpan{Start: origStart, End: origEnd}, freshWASMBytes
		}

		releaseHandles := len(stmts) >= maxPinned ||
			(enforceSQLByteCap && pinnedSQLBytes+len(stmtSQL) > maxPinnedWASMSQLBytesPerDoc)
		wantHandles := !releaseHandles

		stmtHash := sha256String(hasher, stmtSQL, hashScratch[:])
		prevParses := e.freshParses.Load()
		cachedAST := e.getOrParseASTLocked(entry, stmtSQL, stmtHash, wantHandles)
		freshParse := e.freshParses.Load() != prevParses

		// SQL takes the cache entry's copy of the same text, not stmtSQL:
		// resolved results derive strings from it and outlive this pass.
		st := &stmtSlab[len(stmts)]
		*st = AnalyzedStatement{
			ShadowSpan:     syntax.ByteSpan{Start: sp.Start, End: sp.End},
			OrigSpan:       syntax.ByteSpan{Start: origStart, End: origEnd},
			SQL:            cachedAST.sql,
			Hash:           stmtHash,
			ASTStmt:        cachedAST.astStmt,
			FlatAST:        cachedAST.flatAST,
			ParseErr:       cachedAST.parseErr,
			ParseErrLine:   cachedAST.errLine,
			ParseErrCol:    cachedAST.errCol,
			ParseErrMsg:    cachedAST.errMsg,
			ParserTokens:   cachedAST.parserTokens,
			DryRunEligible: cachedAST.dryRunEligible,
			StmtKind:       cachedAST.stmtKind,
			ASTTableRefs:   cachedAST.astTableRefs,
			astEntry:       cachedAST,
		}

		var (
			cachedRes *cachedResolved
			hasRes    bool
		)
		prevAnalyses := e.freshAnalyses.Load()
		if cachedAST.parseErr == nil && (cachedAST.parsedOK || !isNilNode(cachedAST.astStmt)) {
			if cachedRes, hasRes = e.analyzeCachedStatementLocked(entry, proj.OffsetMap, sp.Start, st, gen, ss, wantHandles); hasRes {
				entry.markResolvedActive(cachedRes)
			}
		}
		freshAnalyze := e.freshAnalyses.Load() != prevAnalyses

		deltaPinned, deltaFresh := manageStmtWASMHandlesLocked(
			st, cachedAST, cachedRes, hasRes, len(stmtSQL), releaseHandles, freshParse || freshAnalyze,
		)
		pinnedSQLBytes += deltaPinned
		freshWASMBytes += deltaFresh

		stmts = append(stmts, st)
	}

	return stmts, false, syntax.ByteSpan{}, freshWASMBytes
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
			wasm.MaybeReclaim(stmtLen)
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

func (e *Engine) getOrParseASTLocked(entry *docEntry, stmtSQL string, stmtHash [32]byte, wantHandles bool) *cachedAST {
	if c, ok := entry.astCache[stmtHash]; ok {
		if wantHandles && c.parseErr == nil && c.parsedOK && isNilNode(c.astStmt) {
			e.freshParses.Add(1)
			if out, astStmt, parseErr := e.parseSingleStatementWASM(c.sql); parseErr == nil && !isNilNode(astStmt) {
				c.parserOut = out
				c.astStmt = astStmt
			}
		}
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
	wantHandles bool,
) (*cachedResolved, bool) {
	key := resolvedCacheKey{
		stmtHash:       st.Hash,
		overlayDigest:  ss.overlayHash,
		defaultProject: entry.cfg.Options.DefaultProject,
		defaultDataset: entry.cfg.Options.DefaultDataset,
	}

	if cached, ok := entry.resolvedCache[key]; ok && !ss.catalogChanges.stale(cached) &&
		!ss.anyUnresolvedNowCached(cached.unresolvedRefs) &&
		(!wantHandles || !cached.wasWASMBacked || cached.hasWASM()) {
		applyCachedResolvedToStmt(st, cached)
		st.DeclaredVars, st.TempTables = reprojectDeclarations(om, shadowStart, cached.declaredVars, cached.tempTables)
		replayScriptOverlay(ss, st.DeclaredVars, st.TempTables, cached.routines)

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
	res.wasWASMBacked = res.hasWASM()
	res.analyzedGen = gen
	res.catalogDeps, res.catalogDepsAll = statementCatalogDeps(st.FlatAST, res, ss.store.DefaultProject(), ss.store.DefaultDataset())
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
	st.DeclaredVars = res.declaredVars
	st.TempTables = res.tempTables
	st.Routines = res.routines
	st.HasExprPlaceholder = res.hasExprPlaceholder
}

func replayScriptOverlay(ss *scriptState, vars []DeclaredVarInfo, tables []TempTableInfo, routines []catalog.ScriptRoutine) {
	changedVar := false
	for _, dv := range vars {
		if dv.BlockScoped {
			ss.allDeclVars = append(ss.allDeclVars, dv)
			continue
		}
		typNode, err := catalog.AnalyzeType(dv.TypeSQL, ss.analyzerOpts, ss.tf)
		if err == nil && !isNilNode(typNode) {
			if addErr := ss.overlay.AddVariable(dv.Name, typNode); addErr == nil {
				ss.declaredVars[strings.ToLower(dv.Name)] = dv
				ss.allDeclVars = append(ss.allDeclVars, dv)
				changedVar = true
			}
		}
	}

	for _, tt := range tables {
		if tt.Meta != nil {
			_ = ss.overlay.AddTableMeta(tt.Meta)
			if ss.overlayTables == nil {
				ss.overlayTables = make(map[string]*catalog.TableMeta)
			}
			ss.overlayTables[tt.Ref.NormalizedKey()] = tt.Meta
			ss.allTempTbls = append(ss.allTempTbls, tt)
		}
	}

	for _, r := range routines {
		ss.overlay.AddRoutine(r)
		ss.allRoutines = append(ss.allRoutines, r)
	}

	if len(vars) > 0 || len(tables) > 0 || len(routines) > 0 {
		ss.updateOverlayDigest()
	}

	if changedVar {
		ss.catStale = true
	}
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
	if isNilNode(astStmt) {
		return
	}

	if varDecl, ok := astStmt.(*googlesql.ASTVariableDeclaration); ok {
		handleVariableDeclaration(stmtSQL, om, shadowStart, varDecl, ss, res)

		return
	}

	if handled := e.recurseScriptControlStmtWASM(stmtSQL, om, shadowStart, astStmt, ss, res); handled {
		return
	}

	isSQL, err := astStmt.IsSqlStatement()
	if err != nil || !isSQL {
		return
	}

	analyzeSQLStatementWASM(stmtSQL, om, shadowStart, astStmt, flatAST, ss, res)
}

func (e *Engine) recurseScriptControlStmtWASM(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	astStmt googlesql.ASTStatementNode,
	ss *scriptState,
	res *cachedResolved,
) bool {
	switch s := astStmt.(type) {
	case *googlesql.ASTBeginEndBlock:
		e.walkBeginEndBlock(stmtSQL, om, shadowStart, s, ss, res)
		return true
	case *googlesql.ASTIfStatement:
		e.walkIfStatement(stmtSQL, om, shadowStart, s, ss, res)
		return true
	case *googlesql.ASTCaseStatement:
		e.walkCaseStatement(stmtSQL, om, shadowStart, s, ss, res)
		return true
	case *googlesql.ASTWhileStatement:
		body, _ := s.Body()
		e.walkStatementList(stmtSQL, om, shadowStart, body, ss, res)
		return true
	case *googlesql.ASTRepeatStatement:
		body, _ := s.Body()
		e.walkStatementList(stmtSQL, om, shadowStart, body, ss, res)
		return true
	case *googlesql.ASTForInStatement:
		e.walkForIn(stmtSQL, om, shadowStart, s, ss, res)
		return true
	case *googlesql.ASTLoopStatement:
		body, _ := s.Body()
		e.walkStatementList(stmtSQL, om, shadowStart, body, ss, res)
		return true
	default:
		return false
	}
}

// walkForIn analyzes the query of a FOR ... IN loop, binds the loop variable
// to a STRUCT of its output columns for the body, and walks the body.
func (e *Engine) walkForIn(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	forIn *googlesql.ASTForInStatement,
	ss *scriptState,
	res *cachedResolved,
) {
	body, _ := forIn.Body()
	unbind := e.bindForInVariable(stmtSQL, om, shadowStart, forIn, ss, res)
	e.walkStatementList(stmtSQL, om, shadowStart, body, ss, res)
	unbind()
}

func (e *Engine) bindForInVariable(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	forIn *googlesql.ASTForInStatement,
	ss *scriptState,
	res *cachedResolved,
) func() {
	noop := func() {}

	variable, _ := forIn.Variable()
	query, _ := forIn.Query()
	if isNilNode(variable) || isNilNode(query) {
		return noop
	}

	name, err := variable.GetAsString()
	qs, qe, ok := astNodeByteRange(query)
	if err != nil || name == "" || !ok || qe > len(stmtSQL) {
		return noop
	}

	// Analyze the query on its own, at its own offsets, so its errors and
	// tokens map back to the statement.
	querySQL := syntax.MaskOutside(stmtSQL, qs, qe)
	parsed, parseErr := googlesql.ParseStatement(querySQL, e.parserOpts)
	if parseErr != nil {
		return noop
	}

	queryStmt, stmtErr := parsed.Statement()
	if stmtErr != nil || isNilNode(queryStmt) {
		return noop
	}

	res.loopQueries = append(res.loopQueries, parsed)
	resolvedBefore := len(res.resolvedStmts)
	analyzeSQLStatementWASM(querySQL, om, shadowStart, queryStmt, nil, ss, res)

	var (
		recType googlesql.Googlesql_TypeNode
		typed   bool
	)
	if len(res.resolvedStmts) > resolvedBefore {
		recType, typed = catalog.LoopRecordType(ss.tf, res.resolvedStmts[len(res.resolvedStmts)-1])
	}

	if !typed {
		// The query's error, if any, is reported; references to the
		// variable in the body would only repeat it.
		prevUntyped := ss.loopUntyped
		ss.loopUntyped = append(slices.Clip(ss.loopUntyped), name)

		return func() { ss.loopUntyped = prevUntyped }
	}

	unbind, bindErr := ss.overlay.BindVariable(name, recType)
	if bindErr != nil {
		return noop
	}

	ss.catStale = true

	return func() {
		unbind()
		ss.catStale = true
	}
}

func (s *scriptState) pushBlockScope(localEnd, origEnd int) {
	s.blockScopes = append(s.blockScopes, blockScopeFrame{
		localEnd: localEnd,
		origEnd:  origEnd,
	})
}

func (s *scriptState) popBlockScope() {
	if len(s.blockScopes) == 0 {
		return
	}

	frame := s.blockScopes[len(s.blockScopes)-1]
	s.blockScopes = s.blockScopes[:len(s.blockScopes)-1]

	for _, unbind := range slices.Backward(frame.unbinds) {
		unbind()
	}

	for _, r := range slices.Backward(frame.restores) {
		if r.hadPrev {
			s.declaredVars[r.lower] = r.prev
		} else {
			delete(s.declaredVars, r.lower)
		}
	}

	if len(frame.unbinds) > 0 {
		s.catStale = true
	}
}

func (e *Engine) walkBeginEndBlock(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	blk *googlesql.ASTBeginEndBlock,
	ss *scriptState,
	res *cachedResolved,
) {
	bs, be, hasSpan := astNodeByteRange(blk)
	hl, _ := blk.HandlerList()

	bodyEnd := be
	bodyHasSpan := hasSpan
	if !isNilNode(hl) {
		if hs, _, hasHSpan := astNodeByteRange(hl); hasHSpan && (!bodyHasSpan || hs < bodyEnd) {
			bodyEnd = hs
			bodyHasSpan = true
		}
	}

	bodyOrigEnd := 0
	if bodyHasSpan {
		_, bodyOrigEnd = shadowSpanToBestOrig(om, shadowStart+bs, shadowStart+bodyEnd)
	}

	sl, _ := blk.StatementListNode()
	ss.pushBlockScope(bodyEnd, bodyOrigEnd)
	e.walkStatementList(stmtSQL, om, shadowStart, sl, ss, res)
	ss.popBlockScope()

	if isNilNode(hl) {
		return
	}

	n := astNumChildren(hl)
	for i := range n {
		if h, ok := astChild(hl, i).(*googlesql.ASTExceptionHandler); ok && !isNilNode(h) {
			hLocalEnd := be
			hOrigEnd := 0
			if hs, he, hasHSpan := astNodeByteRange(h); hasHSpan {
				hLocalEnd = he
				_, hOrigEnd = shadowSpanToBestOrig(om, shadowStart+hs, shadowStart+he)
			} else if hasSpan {
				_, hOrigEnd = shadowSpanToBestOrig(om, shadowStart+bs, shadowStart+be)
			}

			hsl, _ := h.StatementList()
			ss.pushBlockScope(hLocalEnd, hOrigEnd)
			e.walkStatementList(stmtSQL, om, shadowStart, hsl, ss, res)
			ss.popBlockScope()
		}
	}
}

func (e *Engine) walkIfStatement(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	ifStmt *googlesql.ASTIfStatement,
	ss *scriptState,
	res *cachedResolved,
) {
	thenList, _ := ifStmt.ThenList()
	e.walkStatementList(stmtSQL, om, shadowStart, thenList, ss, res)

	elseifs, _ := ifStmt.ElseifClauses()
	if !isNilNode(elseifs) {
		n := astNumChildren(elseifs)
		for i := range n {
			if ec, ok := astChild(elseifs, i).(*googlesql.ASTElseifClause); ok && !isNilNode(ec) {
				body, _ := ec.Body()
				e.walkStatementList(stmtSQL, om, shadowStart, body, ss, res)
			}
		}
	}

	elseList, _ := ifStmt.ElseList()
	e.walkStatementList(stmtSQL, om, shadowStart, elseList, ss, res)
}

func (e *Engine) walkCaseStatement(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	caseStmt *googlesql.ASTCaseStatement,
	ss *scriptState,
	res *cachedResolved,
) {
	whens, _ := caseStmt.WhenThenClauses()
	if !isNilNode(whens) {
		n := astNumChildren(whens)
		for i := range n {
			if wc, ok := astChild(whens, i).(*googlesql.ASTWhenThenClause); ok && !isNilNode(wc) {
				body, _ := wc.Body()
				e.walkStatementList(stmtSQL, om, shadowStart, body, ss, res)
			}
		}
	}

	elseList, _ := caseStmt.ElseList()
	e.walkStatementList(stmtSQL, om, shadowStart, elseList, ss, res)
}

func (e *Engine) walkStatementList(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	sl *googlesql.ASTStatementList,
	ss *scriptState,
	res *cachedResolved,
) {
	if isNilNode(sl) {
		return
	}

	n := astNumChildren(sl)
	for i := range n {
		if childStmt, ok := astChild(sl, i).(googlesql.ASTStatementNode); ok && !isNilNode(childStmt) {
			e.processParsedStatementWASM(stmtSQL, om, shadowStart, childStmt, nil, ss, res)
		}
	}
}

func handleVariableDeclaration(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	decl *googlesql.ASTVariableDeclaration,
	ss *scriptState,
	res *cachedResolved,
) {
	varList, err := decl.VariableList()
	if err != nil || isNilNode(varList) {
		return
	}

	typeSQL, typeName, resolvedType := resolveDeclaredVarType(stmtSQL, decl, ss)
	added := false
	n := astNumChildren(varList)
	for i := range n {
		id, ok := astChild(varList, i).(*googlesql.ASTIdentifier)
		if !ok || isNilNode(id) {
			continue
		}

		if registerSingleDeclaredVar(om, shadowStart, id, typeSQL, typeName, resolvedType, ss, res) {
			added = true
		}
	}

	if added {
		ss.updateOverlayDigest()
		ss.catStale = true
	}
}

func resolveDeclaredVarType(
	stmtSQL string,
	decl *googlesql.ASTVariableDeclaration,
	ss *scriptState,
) (typeSQL, typeName string, resolvedType googlesql.Googlesql_TypeNode) {
	typeNode, err := decl.Type()
	if err == nil && !isNilNode(typeNode) {
		if ts, te, ok := astNodeByteRange(typeNode); ok && te <= len(stmtSQL) {
			typeSQL = strings.TrimSpace(stmtSQL[ts:te])
		}
	}

	if typeSQL != "" {
		rt, rtErr := catalog.AnalyzeType(typeSQL, ss.analyzerOpts, ss.tf)
		if rtErr == nil && !isNilNode(rt) {
			resolvedType = rt
			typeName = formatGoogleSQLType(rt)
		}
	}
	if typeName == "" {
		typeName = typeSQL
	}

	return typeSQL, typeName, resolvedType
}

func registerSingleDeclaredVar(
	om *syntax.OffsetMap,
	shadowStart int,
	id *googlesql.ASTIdentifier,
	typeSQL, typeName string,
	resolvedType googlesql.Googlesql_TypeNode,
	ss *scriptState,
	res *cachedResolved,
) bool {
	name, err := id.GetAsString()
	if err != nil || name == "" {
		return false
	}

	ls, le, _ := astNodeByteRange(id)
	os, oe := shadowSpanToBestOrig(om, shadowStart+ls, shadowStart+le)
	info := DeclaredVarInfo{
		Name:       name,
		TypeSQL:    typeSQL,
		TypeName:   typeName,
		LocalStart: ls,
		LocalEnd:   le,
		OrigSpan:   syntax.ByteSpan{Start: os, End: oe},
	}

	inBlock := len(ss.blockScopes) > 0
	added := false
	if inBlock {
		frame := &ss.blockScopes[len(ss.blockScopes)-1]
		info.BlockScoped = true
		info.LocalScopeEnd = frame.localEnd
		info.ScopeSpan = syntax.ByteSpan{Start: os, End: frame.origEnd}

		if !isNilNode(resolvedType) {
			if unbind, bindErr := ss.overlay.BindVariable(name, resolvedType); bindErr == nil {
				frame.unbinds = append(frame.unbinds, unbind)
				added = true
			}
		}

		lower := strings.ToLower(name)
		prev, hadPrev := ss.declaredVars[lower]
		frame.restores = append(frame.restores, blockVarRestore{
			lower:   lower,
			prev:    prev,
			hadPrev: hadPrev,
		})
		ss.declaredVars[lower] = info
	} else {
		if !isNilNode(resolvedType) {
			if addErr := ss.overlay.AddVariable(name, resolvedType); addErr == nil {
				added = true
			}
		}

		ss.declaredVars[strings.ToLower(name)] = info
	}

	ss.allDeclVars = append(ss.allDeclVars, info)
	res.declaredVars = append(res.declaredVars, info)

	return added
}

func analyzeSQLStatementWASM(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	astStmt googlesql.ASTStatementNode,
	flatAST *sqlir.FlatAST,
	ss *scriptState,
	res *cachedResolved,
) {
	// Inner statements of procedural blocks (BEGIN...END, IF, CASE, FOR,
	// WHILE, LOOP, REPEAT) arrive with flatAST == nil so they get a masked
	// stmtSQL and per-statement FlatAST rooted at astStmt (preserving exact
	// byte/line offsets in the outer block). That lets CallArgumentCount,
	// RoutineFromDeclaration, and RetryWithoutStubNames operate on the inner
	// statement alone instead of the enclosing procedural block.
	if flatAST == nil {
		if s, e, ok := astNodeByteRange(astStmt); ok && e <= len(stmtSQL) {
			stmtSQL = syntax.MaskOutside(stmtSQL, s, e)
		}

		stmtTokens, stmtMask := syntax.ScanWithFlags(stmtSQL)
		flatAST, _ = sqlir.ExtractFlatASTLocked(stmtSQL, astStmt, stmtTokens, stmtMask)
	}

	cat := ss.catalog()
	// Query arguments of table-valued functions analyze first, before the
	// mark, so their misses are not the statement's.
	queryArgs := sqlir.AnalyzeTVFQueryArgs(flatAST, func(sql string) ([]catalog.ColumnMeta, bool) {
		return cat.QueryColumns(sql, ss.analyzerOpts, ss.tf)
	})
	scriptTVFs := sqlir.TVFOutputs(flatAST, cat.TableColumns, queryArgs, func(call sqlir.TVFCall) ([]catalog.ColumnMeta, bool) {
		return cat.TVFCallOutput(call, ss.analyzerOpts)
	})
	mark := cat.Mark()

	cat.SetTVFInputs(sqlir.TVFTableInputs(flatAST, cat.TableColumns, queryArgs))
	cat.SetTVFOutputs(scriptTVFs)
	cat.SetCallArguments(sqlir.CallArgumentCount(flatAST))
	out, err := googlesql.AnalyzeStatementFromParserAST(
		astStmt,
		ss.analyzerOpts,
		stmtSQL,
		cat.GoogleSQLCatalog(),
		ss.tf,
	)
	// A stub's named arguments stop GoogleSQL before the rest of the
	// statement; the retry checks that rest.
	err = sqlir.RetryWithoutStubNames(cat, mark, err, flatAST, ss.analyzerOpts, ss.tf, func(e error) catalog.ApproximationContext {
		line, col, _ := parseGoogleSQLError(e)

		return sqlir.ApproximationContext(flatAST, stmtSQL, line, col, cat.OpaqueFunctionsSince(mark), cat.TableColumnNames, queryArgs)
	})
	cat.SetTVFInputs(nil)
	cat.SetTVFOutputs(nil)
	cat.SetCallArguments(-1)

	if err != nil {
		registerRoutineFromDeclaration(flatAST, ss, res)
	}

	stmtRefs := collectStatementTableRefKeys(flatAST, ss.store.DefaultProject(), ss.store.DefaultDataset())
	stmtUnresolved, stmtPending := cat.MissedRefs(mark, stmtRefs)
	res.unresolvedRefs = appendUniqueTableRefs(res.unresolvedRefs, stmtUnresolved)
	res.pendingRefs = appendUniqueTableRefs(res.pendingRefs, stmtPending)
	if targets := cat.SuggestTargets(mark); len(targets) > 0 {
		res.suggestTargets = slices.Compact(slices.Sorted(slices.Values(append(res.suggestTargets, targets...))))
	}

	approxCtx := func() catalog.ApproximationContext {
		line, col, _ := parseGoogleSQLError(err)

		return sqlir.ApproximationContext(flatAST, stmtSQL, line, col, cat.OpaqueFunctionsSince(mark), cat.TableColumnNames, queryArgs)
	}

	if cat.IsApproximationError(mark, err, approxCtx) || catalog.IsUntypedLoopVariableError(err, ss.loopUntyped) {
		res.innerResults = append(res.innerResults, InnerAnalyzeResult{
			UnresolvedRefs: stmtUnresolved,
			PendingRefs:    stmtPending,
		})

		return
	}

	if err != nil {
		line, col, msg := parseGoogleSQLError(err)
		if res.analyzeErr == nil {
			res.analyzeErr = err
			res.errLine = line
			res.errCol = col
			res.errMsg = msg
		}

		res.innerResults = append(res.innerResults, InnerAnalyzeResult{
			AnalyzeErr:         err,
			ErrLine:            line,
			ErrCol:             col,
			ErrMsg:             msg,
			UnresolvedRefs:     stmtUnresolved,
			PendingRefs:        stmtPending,
			HasExprPlaceholder: strings.Contains(msg, "__bqpls_expr_"),
		})

		return
	}

	res.innerResults = append(res.innerResults, InnerAnalyzeResult{
		UnresolvedRefs: stmtUnresolved,
		PendingRefs:    stmtPending,
	})
	res.analyzerOut = out
	res.analyzerOuts = append(res.analyzerOuts, out)
	res.catalog = cat

	rs, rsErr := out.ResolvedStatement()
	if rsErr != nil || isNilNode(rs) {
		return
	}

	res.resolvedStmt = rs
	res.resolvedStmts = append(res.resolvedStmts, rs)
	if flatResolved, flatErr := sqlir.ExtractFlatResolvedLocked(stmtSQL, flatAST, rs, cat); flatErr == nil && flatResolved != nil {
		res.flatResolved = append(res.flatResolved, flatResolved)
		res.resolvedTokens = append(res.resolvedTokens, extractFlatResolvedTokens(flatAST, flatResolved)...)
		res.scannedTables = append(res.scannedTables, collectScannedTablesFromFlatResolved(flatResolved)...)
	}
	registerTempTableFromResolved(om, shadowStart, astStmt, rs, ss, res)
	registerRoutineFromResolved(rs, ss, res)
}

// registerRoutineFromResolved makes a function, table function, or procedure
// that rs defines visible to the statements after it.
func registerRoutineFromResolved(rs googlesql.ResolvedStatementNode, ss *scriptState, res *cachedResolved) {
	r, ok := catalog.RoutineFromResolved(rs)
	if !ok {
		return
	}

	r = r.WithFingerprint()
	ss.overlay.AddRoutine(r)
	ss.allRoutines = append(ss.allRoutines, r)
	res.routines = append(res.routines, r)
	ss.updateOverlayDigest()
}

// registerRoutineFromDeclaration makes a routine whose CREATE statement
// failed to analyze visible to later statements, with the signature the
// statement declares, so its calls are checked against that signature
// instead of failing with "function not found".
func registerRoutineFromDeclaration(flatAST *sqlir.FlatAST, ss *scriptState, res *cachedResolved) {
	r, ok := sqlir.RoutineFromDeclaration(flatAST, func(name, typeSQL string) (catalog.ColumnMeta, bool) {
		return catalog.DeclaredColumn(name, typeSQL, ss.analyzerOpts, ss.tf)
	})
	if !ok {
		return
	}

	r = r.WithFingerprint()
	ss.overlay.AddRoutine(r)
	ss.allRoutines = append(ss.allRoutines, r)
	res.routines = append(res.routines, r)
	ss.updateOverlayDigest()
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

func collectStatementTableRefKeys(flatAST *sqlir.FlatAST, defProj, defDS string) map[string]struct{} {
	if flatAST == nil {
		return nil
	}

	refs := flatAST.Scope().TableRefs()
	if len(refs) == 0 {
		return nil
	}

	keys := make(map[string]struct{}, len(refs))
	for _, tr := range refs {
		ref := tableRefFromPath(normalizeASTTableParts(tr.Parts), defProj, defDS)
		if ref.Table != "" {
			keys[strings.ToLower(ref.FullName())] = struct{}{}
		}
	}

	return keys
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

func registerTempTableFromResolved(
	om *syntax.OffsetMap,
	shadowStart int,
	astStmt googlesql.ASTStatementNode,
	rs googlesql.ResolvedStatementNode,
	ss *scriptState,
	res *cachedResolved,
) {
	if alterStmt, ok := rs.(*googlesql.ResolvedAlterTableStmt); ok && !isNilNode(alterStmt) {
		applyAlterTableToOverlay(alterStmt, ss, res)
		return
	}

	namePath, cols, isTemp, isReplace, ok := extractCreateTableColumns(rs)
	if !ok {
		return
	}

	ref := tableRefFromPath(namePath, ss.store.DefaultProject(), ss.store.DefaultDataset())
	if ref.Table == "" {
		return
	}

	meta := buildTempTableMeta(ref, cols, isTemp)
	if isTemp {
		if err := ss.overlay.AddTempTable(ref, cols); err != nil {
			return
		}
	} else {
		if !isReplace {
			if _, exists := ss.store.GetTable(ref); exists {
				return
			}
		}
		if err := ss.overlay.AddTableMeta(meta); err != nil {
			return
		}
	}

	if ss.overlayTables == nil {
		ss.overlayTables = make(map[string]*catalog.TableMeta)
	}
	ss.overlayTables[ref.NormalizedKey()] = meta

	var localSpan, origSpan syntax.ByteSpan
	if nameNode := ddlTargetNameNode(astStmt); !isNilNode(nameNode) {
		if ls, le, ok := astNodeByteRange(nameNode); ok {
			os, oe := shadowSpanToBestOrig(om, shadowStart+ls, shadowStart+le)
			localSpan = syntax.ByteSpan{Start: ls, End: le}
			origSpan = syntax.ByteSpan{Start: os, End: oe}
		}
	}

	info := TempTableInfo{Ref: ref, Meta: meta, LocalSpan: localSpan, OrigSpan: origSpan}
	ss.allTempTbls = append(ss.allTempTbls, info)
	res.tempTables = append(res.tempTables, info)
	ss.updateOverlayDigest()
}

func applyAlterTableToOverlay(
	stmt *googlesql.ResolvedAlterTableStmt,
	ss *scriptState,
	res *cachedResolved,
) {
	namePath, _ := stmt.NamePath()
	ref := tableRefFromPath(namePath, ss.store.DefaultProject(), ss.store.DefaultDataset())
	if ref.Table == "" {
		return
	}

	key := ref.NormalizedKey()
	base := ss.overlayTables[key]
	if base == nil {
		if tm, ok := ss.store.GetTable(ref); ok {
			base = tm
		}
	}
	if base == nil {
		return
	}

	actions, err := stmt.AlterActionList()
	if err != nil || len(actions) == 0 {
		return
	}

	cols := slices.Clone(base.Schema)
	changed := false
	for _, act := range actions {
		var ok bool
		cols, ok = applyAlterColumnAction(ref, cols, act)
		if ok {
			changed = true
		}
	}
	if !changed {
		return
	}

	updated := base.Clone()
	updated.Schema = cols
	updated.IsOverlay = true
	if ss.overlayTables == nil {
		ss.overlayTables = make(map[string]*catalog.TableMeta)
	}
	ss.overlayTables[key] = updated
	if err := ss.overlay.AddTableMeta(updated); err != nil {
		return
	}

	info := TempTableInfo{Ref: ref, Meta: updated}
	ss.allTempTbls = append(ss.allTempTbls, info)
	res.tempTables = append(res.tempTables, info)
	ss.updateOverlayDigest()
}

func applyAlterColumnAction(
	ref catalog.TableRef,
	cols []catalog.ColumnMeta,
	act googlesql.ResolvedAlterActionNode,
) ([]catalog.ColumnMeta, bool) {
	switch a := act.(type) {
	case *googlesql.ResolvedAddColumnAction:
		cd, err := a.ColumnDefinition()
		if err != nil || isNilNode(cd) {
			return cols, false
		}
		nm, _ := cd.Name()
		tp, _ := cd.Type()
		if nm == "" || slices.ContainsFunc(cols, func(c catalog.ColumnMeta) bool {
			return strings.EqualFold(c.Name, nm)
		}) {
			return cols, false
		}
		addedMeta := catalog.NewOverlayTableMeta(ref, []catalog.OverlayColumn{{Name: nm, Type: tp}}, false)
		if len(addedMeta.Schema) == 0 {
			return cols, false
		}
		return append(cols, addedMeta.Schema[0]), true
	case *googlesql.ResolvedDropColumnAction:
		nm, _ := a.Name()
		if nm == "" {
			return cols, false
		}
		prevLen := len(cols)
		cols = slices.DeleteFunc(cols, func(c catalog.ColumnMeta) bool {
			return strings.EqualFold(c.Name, nm)
		})
		return cols, len(cols) != prevLen
	default:
		return cols, false
	}
}

func extractCreateTableColumns(rs googlesql.ResolvedStatementNode) (namePath []string, cols []catalog.OverlayColumn, isTemp, isReplace, ok bool) {
	switch stmt := rs.(type) {
	case *googlesql.ResolvedCreateTableAsSelectStmt:
		scope, scopeErr := stmt.CreateScope()
		isTemp = scopeErr == nil && scope == googlesql.ResolvedCreateStatementEnums_CreateScopeCreateTemp
		mode, modeErr := stmt.CreateMode()
		isReplace = modeErr == nil && mode == googlesql.ResolvedCreateStatementEnums_CreateModeCreateOrReplace
		namePath, _ = stmt.NamePath()
		outCols, _ := stmt.OutputColumnList()
		for _, oc := range outCols {
			if isNilNode(oc) {
				continue
			}
			nm, _ := oc.Name()
			rc, _ := oc.Column()
			if !isNilNode(rc) {
				tp, _ := rc.Type()
				cols = append(cols, catalog.OverlayColumn{Name: nm, Type: tp})
			}
		}

		return namePath, cols, isTemp, isReplace, true
	case *googlesql.ResolvedCreateTableStmt:
		scope, scopeErr := stmt.CreateScope()
		isTemp = scopeErr == nil && scope == googlesql.ResolvedCreateStatementEnums_CreateScopeCreateTemp
		mode, modeErr := stmt.CreateMode()
		isReplace = modeErr == nil && mode == googlesql.ResolvedCreateStatementEnums_CreateModeCreateOrReplace
		namePath, _ = stmt.NamePath()
		colDefs, _ := stmt.ColumnDefinitionList()
		for _, cd := range colDefs {
			if isNilNode(cd) {
				continue
			}
			nm, _ := cd.Name()
			tp, _ := cd.Type()
			cols = append(cols, catalog.OverlayColumn{Name: nm, Type: tp})
		}

		return namePath, cols, isTemp, isReplace, true
	default:
		return nil, nil, false, false, false
	}
}

func ddlTargetNameNode(astStmt googlesql.ASTStatementNode) googlesql.ASTNode {
	if ct, ok := astStmt.(*googlesql.ASTCreateTableStatement); ok && !isNilNode(ct) {
		n, _ := ct.Name()

		return n
	}

	return astStmt
}

func tableRefFromPath(parts []string, defaultProj, defaultDS string) catalog.TableRef {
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
			_, _ = store.GetTable(ref)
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

func buildTempTableMeta(ref catalog.TableRef, cols []catalog.OverlayColumn, isTemp bool) *catalog.TableMeta {
	meta := &catalog.TableMeta{
		Ref:       ref,
		Type:      catalog.TableTypeTable,
		IsTemp:    isTemp,
		IsOverlay: true,
	}

	for _, col := range cols {
		meta.Schema = append(meta.Schema, googleSQLTypeToColumnMeta(col.Name, col.Type))
	}

	return meta
}

func googleSQLTypeToColumnMeta(name string, t googlesql.Googlesql_TypeNode) catalog.ColumnMeta {
	col := catalog.ColumnMeta{Name: name, Type: "STRING", Mode: catalog.ModeNullable}
	if isNilNode(t) {
		return col
	}

	if ok, err := t.IsArray(); err == nil && ok {
		if elem, elemErr := t.GetElementType(); elemErr == nil {
			inner := googleSQLTypeToColumnMeta(name, elem)
			inner.Mode = catalog.ModeRepeated

			return inner
		}
	}

	if ok, err := t.IsStruct(); err == nil && ok {
		return structTypeToColumnMeta(name, t)
	}

	if ok, err := t.IsRange(); err == nil && ok {
		return rangeTypeToColumnMeta(name, t)
	}

	if s := formatGoogleSQLType(t); s != "" && s != "UNKNOWN" {
		col.Type = strings.ToUpper(s)
	}

	return col
}

func structTypeToColumnMeta(name string, t googlesql.Googlesql_TypeNode) catalog.ColumnMeta {
	col := catalog.ColumnMeta{Name: name, Type: "STRUCT", Mode: catalog.ModeNullable}
	st, err := t.AsStruct()
	if err != nil || st == nil {
		return col
	}

	fields, err := st.Fields()
	if err != nil {
		return col
	}

	for _, f := range fields {
		col.Fields = append(col.Fields, googleSQLTypeToColumnMeta(f.Name, f.Type_))
	}

	return col
}

func rangeTypeToColumnMeta(name string, t googlesql.Googlesql_TypeNode) catalog.ColumnMeta {
	col := catalog.ColumnMeta{Name: name, Type: "RANGE", Mode: catalog.ModeNullable}
	rt, err := t.AsRange()
	if err != nil || rt == nil {
		return col
	}

	elem, err := rt.ElementType()
	if err != nil {
		return col
	}

	elemMeta := googleSQLTypeToColumnMeta("", elem)
	col.RangeElementType = &catalog.RangeElementType{Type: elemMeta.Type}

	return col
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
		c := e.getOrParseASTLocked(entry, stmtSQL, sha256String(hasher, stmtSQL, hashScratch[:]), false)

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

// StatementAtByte returns the AnalyzedStatement whose OrigSpan contains origOff.
func (s *DocumentSnapshot) StatementAtByte(origOff int) (*AnalyzedStatement, bool) {
	if s == nil {
		return nil, false
	}

	for _, st := range s.Statements {
		if origOff >= st.OrigSpan.Start && origOff <= st.OrigSpan.End {
			return st, true
		}
	}

	return nil, false
}
