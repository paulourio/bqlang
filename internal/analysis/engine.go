package analysis

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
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
	maxIdleStmtCacheEntries = 8
	maxDeltaHistory         = 4
)

var googleSQLErrLocRe = regexp.MustCompile(`\[at (\d+):(\d+)\]`)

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
}

type docEntry struct {
	mu                 sync.Mutex
	uri                string
	version            int
	text               string
	cfg                DocumentConfig
	hasExplicitOptions bool

	lineIdx     *syntax.LineIndex
	tokens      []syntax.Token
	triggerMask syntax.TokenTriggerMask
	projected   syntax.ProjectedSQL
	dirty       bool // text changed since tokens and projected were built
	// scannedLen is the length of the text tokens were scanned from, and
	// sameHead and sameTail how many of its first and last bytes the
	// current text still shares with it, so a rescan can start near the
	// edits (syntax.RescanEdit).
	scannedLen, sameHead, sameTail int
	// semCache is the last semantic-token build, and semHead and semTail
	// how many of the first and last bytes of the text it was built from
	// the current text still shares, so the next build can splice it.
	semCache         *semanticTokenCache
	semHead, semTail int

	astCache      map[[32]byte]*cachedAST
	astOrder      [][32]byte
	resolvedCache map[resolvedCacheKey]*cachedResolved
	resolvedOrder []resolvedCacheKey
	passAST       map[[32]byte]struct{}
	passResolved  map[resolvedCacheKey]struct{}

	analyzedGen     uint64
	analyzedCostGen uint64
	snapshot        *DocumentSnapshot
	lkgTokens       []ByteSemanticToken
	deltaHistory    []tokenDeltaEntry
}

type tokenDeltaEntry struct {
	resultID string
	data     []uint32
}

type cachedAST struct {
	sql            string
	parserOut      *googlesql.ParserOutput
	astStmt        googlesql.ASTStatementNode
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
	Name       string
	TypeSQL    string
	TypeName   string
	LocalStart int
	LocalEnd   int
	OrigSpan   syntax.ByteSpan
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
	URI                string
	Version            int
	Text               string
	FilePath           string
	Options            *bqconfig.LSPOptions
	DefaultOptions     *bqconfig.LSPOptions
	HasExplicitOptions bool
	PrintOptions       *formatter.PrintOptions
	LoadedConfig       *bqconfig.LoadedConfig
	ClientLint         *bqconfig.LintOptions
	ClientLintDefined  bqconfig.LintDefinedFields
	ClientLSP          *bqconfig.LSPOptions
	ClientLSPDefined   bqconfig.LSPDefinedFields
	Store              *catalog.Store
	LineIndex          *syntax.LineIndex
	Tokens             []syntax.Token
	TriggerMask        syntax.TokenTriggerMask
	Projected          syntax.ProjectedSQL
	Statements         []*AnalyzedStatement
	Branches           []BranchAnalysis
	// lintBranches holds the secondary branches parsed for Branches, in the
	// form CheckPrepared takes, so linting does not parse them again.
	lintBranches []linter.PreparedBranch
	DeclaredVars []DeclaredVarInfo
	TempTables   []TempTableInfo
	// Routines lists the functions, table functions, and procedures the
	// script defines, in statement order.
	Routines          []catalog.ScriptRoutine
	HasPendingTables  bool
	HasUnresolvedRefs bool
	AllByteTokens     []ByteSemanticToken
	AbsTokens         []AbsSemanticToken
	TokensEncoded     []uint32
	Diagnostics       []Diagnostic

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

	cp := *opts
	cp.SchemaDirs = slices.Clone(opts.SchemaDirs)
	cp.ProjectCacheTTLSeconds = maps.Clone(opts.ProjectCacheTTLSeconds)

	return &cp
}

func cloneOptionalLSPOptions(opts *bqconfig.LSPOptions) *bqconfig.LSPOptions {
	if opts == nil {
		return nil
	}

	return cloneLSPOptions(opts)
}

func clonePrintOptions(opts *formatter.PrintOptions) *formatter.PrintOptions {
	if opts == nil {
		return formatter.DefaultPrintOptions()
	}

	cp := *opts

	return &cp
}

func cloneLintOptions(opts *bqconfig.LintOptions) *bqconfig.LintOptions {
	if opts == nil {
		return nil
	}

	cp := *opts
	cp.Select = slices.Clone(opts.Select)
	cp.ExtendSelect = slices.Clone(opts.ExtendSelect)
	cp.Ignore = slices.Clone(opts.Ignore)
	cp.ExtendIgnore = slices.Clone(opts.ExtendIgnore)
	cp.Fixable = slices.Clone(opts.Fixable)
	cp.Unfixable = slices.Clone(opts.Unfixable)
	cp.Exclude = slices.Clone(opts.Exclude)
	cp.ExtendExclude = slices.Clone(opts.ExtendExclude)
	cp.Severity = maps.Clone(opts.Severity)
	cp.PerFileIgnores = cloneStringSliceMap(opts.PerFileIgnores)
	cp.Rules = cloneRuleOptionsMap(opts.Rules)

	return &cp
}

func cloneStringSliceMap(src map[string][]string) map[string][]string {
	if src == nil {
		return nil
	}

	out := make(map[string][]string, len(src))
	for k, v := range src {
		out[k] = slices.Clone(v)
	}

	return out
}

func cloneRuleOptionsMap(src map[string]bqconfig.RuleOptions) map[string]bqconfig.RuleOptions {
	if src == nil {
		return nil
	}

	out := make(map[string]bqconfig.RuleOptions, len(src))
	for k, v := range src {
		if v == nil {
			out[k] = nil
			continue
		}

		ro := make(bqconfig.RuleOptions, len(v))
		for rk, rv := range v {
			switch s := rv.(type) {
			case []string:
				ro[rk] = slices.Clone(s)
			case []any:
				ro[rk] = slices.Clone(s)
			default:
				ro[rk] = rv
			}
		}
		out[k] = ro
	}

	return out
}

func cloneLoadedConfig(cfg *bqconfig.LoadedConfig) *bqconfig.LoadedConfig {
	if cfg == nil {
		return nil
	}

	cp := *cfg
	if cfg.PrintOptions != nil {
		cp.PrintOptions = clonePrintOptions(cfg.PrintOptions)
	}
	if cfg.LSP != nil {
		cp.LSP = cloneLSPOptions(cfg.LSP)
	}
	if cfg.Lint != nil {
		cp.Lint = cloneLintOptions(cfg.Lint)
	}

	return &cp
}

type normalizedConfig struct {
	doc                DocumentConfig
	hasExplicitOptions bool
}

func (e *Engine) normalizeConfig(cfg *DocumentConfig) normalizedConfig {
	out := DocumentConfig{
		Store:        e.defaultStore,
		Options:      cloneLSPOptions(e.defaultOpts),
		PrintOptions: formatter.DefaultPrintOptions(),
	}
	if cfg == nil {
		return normalizedConfig{doc: out}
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

	return normalizedConfig{
		doc:                out,
		hasExplicitOptions: hasExplicitOptions,
	}
}

// OpenDocument registers or replaces an open document and runs initial analysis.
func (e *Engine) OpenDocument(uri, text string, version int, cfg *DocumentConfig) {
	norm := e.normalizeConfig(cfg)
	lineIdx := syntax.NewLineIndex(text)
	tokens, mask := syntax.ScanWithFlags(text)
	proj := syntax.ProjectSQL(text, tokens)

	entry := &docEntry{
		uri:                uri,
		version:            version,
		text:               text,
		cfg:                norm.doc,
		hasExplicitOptions: norm.hasExplicitOptions,
		lineIdx:            lineIdx,
		tokens:             tokens,
		triggerMask:        mask,
		projected:          proj,
		scannedLen:         len(text),
		sameHead:           len(text),
		sameTail:           len(text),
		astCache:           make(map[[32]byte]*cachedAST),
		resolvedCache:      make(map[resolvedCacheKey]*cachedResolved),
	}

	entry.mu.Lock()
	e.docsMu.Lock()
	e.docs[uri] = entry
	e.docsMu.Unlock()

	e.analyzeEntryLocked(entry)
	entry.mu.Unlock()
}

// ChangeDocument applies incremental or full text changes and re-analyzes the document.
func (e *Engine) ChangeDocument(uri string, version int, changes []syntax.TextChange) error {
	entry, ok := e.lookupEntry(uri)
	if !ok {
		return ErrDocumentNotOpen
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()

	entry.applyChangesLocked(version, changes)
	e.analyzeEntryLocked(entry)

	return nil
}

// applySingleChange applies ch to curText and returns the new text, its
// line index, the shifted last-known-good tokens, and the byte range
// [start, end) of curText that ch replaced.
func applySingleChange(
	curText string,
	curIdx *syntax.LineIndex,
	lkg []ByteSemanticToken,
	ch syntax.TextChange,
) (next string, idx *syntax.LineIndex, shifted []ByteSemanticToken, start, end int) {
	if curIdx == nil {
		curIdx = syntax.NewLineIndex(curText)
	}

	if ch.Range != nil {
		start, end = curIdx.ByteRange(*ch.Range)
		lkg = shiftByteTokens(lkg, start, end, len(ch.Text))
		nextText := curText[:start] + ch.Text + curText[end:]

		return nextText, syntax.NewLineIndex(nextText), lkg, start, end
	}

	editStart, editEnd, insLen := diffReplacementBounds(curText, ch.Text)
	lkg = shiftByteTokens(lkg, editStart, editEnd, insLen)

	return ch.Text, syntax.NewLineIndex(ch.Text), lkg, editStart, editEnd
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

	entry.mu.Lock()
	defer entry.mu.Unlock()

	norm := e.normalizeConfig(cfg)
	entry.cfg = norm.doc
	entry.hasExplicitOptions = norm.hasExplicitOptions
	clear(entry.resolvedCache)
	entry.resolvedOrder = nil
	entry.snapshot = nil

	e.analyzeEntryLocked(entry)

	return nil
}

// CloseDocument removes uri and its cached analysis state from the engine.
func (e *Engine) CloseDocument(uri string) {
	e.docsMu.Lock()
	delete(e.docs, uri)
	e.docsMu.Unlock()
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

// LineIndex returns the latest UTF-16 LineIndex for uri.
func (e *Engine) LineIndex(uri string) (*syntax.LineIndex, bool) {
	entry, ok := e.lookupEntry(uri)
	if !ok {
		return nil, false
	}

	entry.mu.Lock()
	idx := entry.lineIdx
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

	entry.mu.Lock()
	defer entry.mu.Unlock()

	gen := e.catalogGen.Load()
	costGen := e.costGen.Load()
	if entry.snapshot == nil || entry.analyzedGen != gen {
		e.analyzeEntryLocked(entry)
	} else if entry.analyzedCostGen != costGen {
		cp := *entry.snapshot
		cp.cost = &costMemo{}
		cp.Diagnostics = e.computeDiagnostics(&cp)
		entry.snapshot = &cp
		entry.analyzedCostGen = costGen
	}

	return entry, entry.snapshot, nil
}

type scriptState struct {
	store        *catalog.Store
	tf           *googlesql.TypeFactory
	overlay      *catalog.ScriptOverlay
	analyzerOpts *googlesql.AnalyzerOptions
	cat          *catalog.Catalog
	declaredVars map[string]DeclaredVarInfo
	allDeclVars  []DeclaredVarInfo
	allTempTbls  []TempTableInfo
	allRoutines  []catalog.ScriptRoutine
	overlayHash  [32]byte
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

func (s *scriptState) updateOverlayDigest() {
	h := sha256.New()
	for _, dv := range s.allDeclVars {
		h.Write([]byte("V:"))
		h.Write([]byte(strings.ToLower(dv.Name)))
		h.Write([]byte("="))
		h.Write([]byte(dv.TypeSQL))
		h.Write([]byte{0})
	}

	for _, tt := range s.allTempTbls {
		h.Write([]byte("T:"))
		h.Write([]byte(strings.ToLower(tt.Ref.FullName())))
		if tt.Meta != nil {
			if tt.Meta.IsTemp {
				h.Write([]byte(":1"))
			} else {
				h.Write([]byte(":0"))
			}
			for i := range tt.Meta.Schema {
				h.Write([]byte(":"))
				h.Write([]byte(strings.ToLower(tt.Meta.Schema[i].Name)))
				h.Write([]byte("/"))
				h.Write([]byte(tt.Meta.Schema[i].SQLType()))
			}
		}
		h.Write([]byte{0})
	}

	for _, r := range s.allRoutines {
		h.Write([]byte("R:"))
		h.Write([]byte(r.Fingerprint()))
		h.Write([]byte{0})
	}

	var countBuf [8]byte
	binary.LittleEndian.PutUint64(countBuf[:], uint64(len(s.allDeclVars)+len(s.allTempTbls)+len(s.allRoutines)))
	h.Write(countBuf[:])
	copy(s.overlayHash[:], h.Sum(nil))
}

func (e *Engine) analyzeEntryLocked(entry *docEntry) {
	gen := e.catalogGen.Load()
	entry.rescanIfDirtyLocked()
	proj := entry.projected
	spans := splitProjectedStatements(proj.SQL, entry.text, entry.tokens)
	entry.beginCachePass(len(spans))

	var (
		ss            *scriptState
		stmts         []*AnalyzedStatement
		branches      []BranchAnalysis
		lintBranches  []linter.PreparedBranch
		hasPending    bool
		hasUnresolved bool
	)

	wasm.WithLock(func() {
		var err error
		ss, err = newScriptState(entry.cfg.Store, e.analyzerOpts)
		stmts = make([]*AnalyzedStatement, 0, len(spans))
		if err == nil {
			ss.catalogChanges = e.catalogChangesAt(gen)
			stmts = e.analyzeStatementsLocked(entry, proj, spans, gen, ss)
		}
		prewarmBrokenStatementTables(entry.cfg.Store, stmts)
		branches, lintBranches = e.analyzeBranchesLocked(entry, proj)
		entry.endCachePass()
		hasPending, hasUnresolved = collectCatalogStatus(ss, stmts)
		if ss != nil {
			e.catalogBuilds.Add(ss.catalogBuilds)
		}
	})

	snap := &DocumentSnapshot{
		cost:               &costMemo{},
		bounds:             &boundsMemo{},
		split:              projectedSplit{sql: proj.SQL, spans: spans},
		URI:                entry.uri,
		Version:            entry.version,
		Text:               entry.text,
		FilePath:           entry.cfg.FilePath,
		Options:            entry.cfg.Options,
		DefaultOptions:     cloneLSPOptions(e.defaultOpts),
		HasExplicitOptions: entry.hasExplicitOptions,
		PrintOptions:       entry.cfg.PrintOptions,
		LoadedConfig:       entry.cfg.LoadedConfig,
		ClientLint:         entry.cfg.ClientLint,
		ClientLintDefined:  entry.cfg.ClientLintDefined,
		ClientLSP:          entry.cfg.ClientLSP,
		ClientLSPDefined:   entry.cfg.ClientLSPDefined,
		Store:              entry.cfg.Store,
		LineIndex:          entry.lineIdx,
		Tokens:             entry.tokens,
		TriggerMask:        entry.triggerMask,
		Projected:          proj,
		Statements:         stmts,
		Branches:           branches,
		lintBranches:       lintBranches,
		DeclaredVars:       ssVars(ss),
		TempTables:         ssTables(ss),
		Routines:           ssRoutines(ss),
		HasPendingTables:   hasPending,
		HasUnresolvedRefs:  hasUnresolved,
	}

	entry.semCache = buildSemanticTokens(snap, entry.lkgTokens, entry.semCache, entry.semHead, entry.semTail)
	entry.semHead, entry.semTail = len(entry.text), len(entry.text)
	snap.Diagnostics = e.computeDiagnostics(snap)

	if len(snap.AllByteTokens) > 0 && allStatementsParsed(stmts) {
		entry.lkgTokens = slicesCloneByteTokens(snap.AllByteTokens)
	} else if len(snap.AllByteTokens) > 0 && len(entry.lkgTokens) == 0 {
		entry.lkgTokens = slicesCloneByteTokens(snap.AllByteTokens)
	}

	entry.analyzedGen = gen
	entry.analyzedCostGen = e.costGen.Load()
	entry.snapshot = snap

	wasm.MaybeNudgeGC()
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

func slicesCloneByteTokens(in []ByteSemanticToken) []ByteSemanticToken {
	if len(in) == 0 {
		return nil
	}

	out := make([]ByteSemanticToken, len(in))
	copy(out, in)

	return out
}

func (e *Engine) analyzeStatementsLocked(
	entry *docEntry,
	proj syntax.ProjectedSQL,
	spans []syntax.StatementSpan,
	gen uint64,
	ss *scriptState,
) []*AnalyzedStatement {
	stmts := make([]*AnalyzedStatement, 0, len(spans))

	for _, sp := range spans {
		stmtSQL := proj.SQL[sp.Start:sp.End]
		if strings.TrimSpace(stmtSQL) == "" {
			continue
		}

		stmtHash := sha256.Sum256([]byte(stmtSQL))
		cachedAST := e.getOrParseASTLocked(entry, stmtSQL, stmtHash)
		origStart, origEnd := shadowSpanToBestOrig(proj.OffsetMap, sp.Start, sp.End)

		// SQL takes the cache entry's copy of the same text, not stmtSQL:
		// resolved results derive strings from it and outlive this pass.
		st := &AnalyzedStatement{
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

		if cachedAST.parseErr == nil && !isNilNode(cachedAST.astStmt) {
			if rKey, cached := e.analyzeCachedStatementLocked(entry, proj.OffsetMap, sp.Start, st, gen, ss); cached {
				entry.markResolvedActive(rKey)
			}
		}

		stmts = append(stmts, st)
	}

	return stmts
}

func pruneStmtCacheLocked[K comparable, V any](
	cache map[K]V,
	order []K,
	active map[K]struct{},
	maxIdle int,
) []K {
	if len(order) == 0 {
		return order
	}

	idleCount := 0
	for _, k := range order {
		if _, isActive := active[k]; !isActive {
			idleCount++
		}
	}

	if idleCount <= maxIdle {
		return order
	}

	toDrop := idleCount - maxIdle
	kept := make([]K, 0, len(order)-toDrop)
	for _, k := range order {
		if _, isActive := active[k]; !isActive && toDrop > 0 {
			delete(cache, k)
			toDrop--
			continue
		}

		kept = append(kept, k)
	}

	return kept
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
	entry.markASTActive(stmtHash)
	if c, ok := entry.astCache[stmtHash]; ok {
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
		parserTokens = extractASTTokens(stmtSQL, astStmt)
		dryRunEligible = isDryRunEligibleAST(astStmt)
		stmtKind = classifyASTStatement(astStmt)
		astTableRefs = collectASTTablePartsList(astStmt)
		stmtTokens, stmtMask := syntax.ScanWithFlags(stmtSQL)
		flatAST, _ = sqlir.ExtractFlatASTLocked(stmtSQL, astStmt, stmtTokens, stmtMask)
	}

	c := &cachedAST{
		sql:            stmtSQL,
		parserOut:      out,
		astStmt:        astStmt,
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
		if !googleSQLErrLocRe.MatchString(err.Error()) {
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
) (resolvedCacheKey, bool) {
	key := resolvedCacheKey{
		stmtHash:       st.Hash,
		overlayDigest:  ss.overlayHash,
		defaultProject: entry.cfg.Options.DefaultProject,
		defaultDataset: entry.cfg.Options.DefaultDataset,
	}

	if cached, ok := entry.resolvedCache[key]; ok && !ss.catalogChanges.stale(cached) &&
		!ss.anyUnresolvedNowCached(cached.unresolvedRefs) {
		applyCachedResolvedToStmt(st, cached)
		st.DeclaredVars, st.TempTables = reprojectDeclarations(om, shadowStart, cached.declaredVars, cached.tempTables)
		replayScriptOverlay(ss, st.DeclaredVars, st.TempTables, cached.routines)

		return key, true
	}

	if strings.Contains(st.SQL, "__bqpls_expr_") {
		st.HasExprPlaceholder = true

		return resolvedCacheKey{}, false
	}

	e.freshAnalyses.Add(1)
	res := &cachedResolved{}
	e.processParsedStatementWASM(st.SQL, om, shadowStart, st.ASTStmt, st.FlatAST, ss, res)
	res.analyzedGen = gen
	res.catalogDeps, res.catalogDepsAll = statementCatalogDeps(st.FlatAST, res, ss.store.DefaultProject(), ss.store.DefaultDataset())
	putResolvedCacheLocked(entry, key, res)
	applyCachedResolvedToStmt(st, res)

	return key, true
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
	st.HasExprPlaceholder = res.hasExprPlaceholder
}

func replayScriptOverlay(ss *scriptState, vars []DeclaredVarInfo, tables []TempTableInfo, routines []catalog.ScriptRoutine) {
	changedVar := false
	for _, dv := range vars {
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

	if handled := e.recurseScriptControlStmtWASM(stmtSQL, om, shadowStart, astStmt, flatAST, ss, res); handled {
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
	flatAST *sqlir.FlatAST,
	ss *scriptState,
	res *cachedResolved,
) bool {
	switch s := astStmt.(type) {
	case *googlesql.ASTBeginEndBlock:
		e.walkBeginEndBlock(stmtSQL, om, shadowStart, s, flatAST, ss, res)
		return true
	case *googlesql.ASTIfStatement:
		e.walkIfStatement(stmtSQL, om, shadowStart, s, flatAST, ss, res)
		return true
	case *googlesql.ASTCaseStatement:
		e.walkCaseStatement(stmtSQL, om, shadowStart, s, flatAST, ss, res)
		return true
	case *googlesql.ASTWhileStatement:
		body, _ := s.Body()
		e.walkStatementList(stmtSQL, om, shadowStart, body, flatAST, ss, res)
		return true
	case *googlesql.ASTRepeatStatement:
		body, _ := s.Body()
		e.walkStatementList(stmtSQL, om, shadowStart, body, flatAST, ss, res)
		return true
	case *googlesql.ASTForInStatement:
		e.walkForIn(stmtSQL, om, shadowStart, s, flatAST, ss, res)
		return true
	case *googlesql.ASTLoopStatement:
		body, _ := s.Body()
		e.walkStatementList(stmtSQL, om, shadowStart, body, flatAST, ss, res)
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
	flatAST *sqlir.FlatAST,
	ss *scriptState,
	res *cachedResolved,
) {
	body, _ := forIn.Body()
	unbind := e.bindForInVariable(stmtSQL, om, shadowStart, forIn, flatAST, ss, res)
	e.walkStatementList(stmtSQL, om, shadowStart, body, flatAST, ss, res)
	unbind()
}

func (e *Engine) bindForInVariable(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	forIn *googlesql.ASTForInStatement,
	flatAST *sqlir.FlatAST,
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
	analyzeSQLStatementWASM(querySQL, om, shadowStart, queryStmt, flatAST, ss, res)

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

func (e *Engine) walkBeginEndBlock(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	blk *googlesql.ASTBeginEndBlock,
	flatAST *sqlir.FlatAST,
	ss *scriptState,
	res *cachedResolved,
) {
	sl, _ := blk.StatementListNode()
	e.walkStatementList(stmtSQL, om, shadowStart, sl, flatAST, ss, res)

	hl, _ := blk.HandlerList()
	if isNilNode(hl) {
		return
	}

	n := astNumChildren(hl)
	for i := range n {
		if h, ok := astChild(hl, i).(*googlesql.ASTExceptionHandler); ok && !isNilNode(h) {
			hsl, _ := h.StatementList()
			e.walkStatementList(stmtSQL, om, shadowStart, hsl, flatAST, ss, res)
		}
	}
}

func (e *Engine) walkIfStatement(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	ifStmt *googlesql.ASTIfStatement,
	flatAST *sqlir.FlatAST,
	ss *scriptState,
	res *cachedResolved,
) {
	thenList, _ := ifStmt.ThenList()
	e.walkStatementList(stmtSQL, om, shadowStart, thenList, flatAST, ss, res)

	elseifs, _ := ifStmt.ElseifClauses()
	if !isNilNode(elseifs) {
		n := astNumChildren(elseifs)
		for i := range n {
			if ec, ok := astChild(elseifs, i).(*googlesql.ASTElseifClause); ok && !isNilNode(ec) {
				body, _ := ec.Body()
				e.walkStatementList(stmtSQL, om, shadowStart, body, flatAST, ss, res)
			}
		}
	}

	elseList, _ := ifStmt.ElseList()
	e.walkStatementList(stmtSQL, om, shadowStart, elseList, flatAST, ss, res)
}

func (e *Engine) walkCaseStatement(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	caseStmt *googlesql.ASTCaseStatement,
	flatAST *sqlir.FlatAST,
	ss *scriptState,
	res *cachedResolved,
) {
	whens, _ := caseStmt.WhenThenClauses()
	if !isNilNode(whens) {
		n := astNumChildren(whens)
		for i := range n {
			if wc, ok := astChild(whens, i).(*googlesql.ASTWhenThenClause); ok && !isNilNode(wc) {
				body, _ := wc.Body()
				e.walkStatementList(stmtSQL, om, shadowStart, body, flatAST, ss, res)
			}
		}
	}

	elseList, _ := caseStmt.ElseList()
	e.walkStatementList(stmtSQL, om, shadowStart, elseList, flatAST, ss, res)
}

func (e *Engine) walkStatementList(
	stmtSQL string,
	om *syntax.OffsetMap,
	shadowStart int,
	sl *googlesql.ASTStatementList,
	flatAST *sqlir.FlatAST,
	ss *scriptState,
	res *cachedResolved,
) {
	if isNilNode(sl) {
		return
	}

	n := astNumChildren(sl)
	for i := range n {
		if childStmt, ok := astChild(sl, i).(googlesql.ASTStatementNode); ok && !isNilNode(childStmt) {
			e.processParsedStatementWASM(stmtSQL, om, shadowStart, childStmt, flatAST, ss, res)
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

	added := false
	if !isNilNode(resolvedType) {
		if addErr := ss.overlay.AddVariable(name, resolvedType); addErr == nil {
			added = true
		}
	}

	ss.declaredVars[strings.ToLower(name)] = info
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

	stmtRefs := collectStatementTableRefKeys(astStmt, ss.store.DefaultProject(), ss.store.DefaultDataset())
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
	res.resolvedTokens = append(res.resolvedTokens, extractResolvedTokens(stmtSQL, rs, cat)...)
	if flatResolved, flatErr := sqlir.ExtractFlatResolvedLocked(stmtSQL, flatAST, rs, cat); flatErr == nil && flatResolved != nil {
		res.flatResolved = append(res.flatResolved, flatResolved)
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

func collectStatementTableRefKeys(astStmt googlesql.ASTNode, defProj, defDS string) map[string]struct{} {
	if isNilNode(astStmt) {
		return nil
	}

	keys := make(map[string]struct{})
	walkASTNodes(astStmt, func(n googlesql.ASTNode) bool {
		pe := extractTableOrDMLPathExpr(n)
		if isNilNode(pe) {
			return true
		}

		parts, _ := pe.ToIdentifierVector()
		ref := tableRefFromPath(normalizeASTTableParts(parts), defProj, defDS)
		if ref.Table != "" {
			keys[strings.ToLower(ref.FullName())] = struct{}{}
		}

		return true
	})

	return keys
}

func extractTableOrDMLPathExpr(n googlesql.ASTNode) *googlesql.ASTPathExpression {
	switch node := n.(type) {
	case *googlesql.ASTTablePathExpression:
		if isNilNode(node) {
			return nil
		}
		pe, err := node.PathExpr()
		if err != nil {
			return nil
		}

		return pe
	case *googlesql.ASTInsertStatement:
		return dmlGeneralizedTargetPath(node, node.TargetPath)
	case *googlesql.ASTDeleteStatement:
		return dmlGeneralizedTargetPath(node, node.TargetPath)
	case *googlesql.ASTUpdateStatement:
		return dmlGeneralizedTargetPath(node, node.TargetPath)
	case *googlesql.ASTMergeStatement:
		if isNilNode(node) {
			return nil
		}
		pe, err := node.TargetPath()
		if err != nil {
			return nil
		}

		return pe
	case *googlesql.ASTTruncateStatement:
		if isNilNode(node) {
			return nil
		}
		pe, err := node.TargetPath()
		if err != nil {
			return nil
		}

		return pe
	default:
		return nil
	}
}

func dmlGeneralizedTargetPath(
	node googlesql.ASTNode,
	getter func() (googlesql.ASTGeneralizedPathExpressionNode, error),
) *googlesql.ASTPathExpression {
	if isNilNode(node) {
		return nil
	}
	target, err := getter()
	if err != nil || isNilNode(target) {
		return nil
	}
	pe, _ := target.(*googlesql.ASTPathExpression)

	return pe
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
	namePath, cols, isTemp, ok := extractCreateTableColumns(rs)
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
		if _, exists := ss.store.GetTable(ref); exists {
			return
		}
		if err := ss.overlay.AddTableMeta(meta); err != nil {
			return
		}
	}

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

func extractCreateTableColumns(rs googlesql.ResolvedStatementNode) (namePath []string, cols []catalog.OverlayColumn, isTemp, ok bool) {
	switch stmt := rs.(type) {
	case *googlesql.ResolvedCreateTableAsSelectStmt:
		scope, scopeErr := stmt.CreateScope()
		isTemp = scopeErr == nil && scope == googlesql.ResolvedCreateStatementEnums_CreateScopeCreateTemp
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

		return namePath, cols, isTemp, true
	case *googlesql.ResolvedCreateTableStmt:
		scope, scopeErr := stmt.CreateScope()
		isTemp = scopeErr == nil && scope == googlesql.ResolvedCreateStatementEnums_CreateScopeCreateTemp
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

		return namePath, cols, isTemp, true
	default:
		return nil, nil, false, false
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

	for _, st := range stmts {
		if st == nil || st.ParseErr == nil || st.SQL == "" {
			continue
		}

		for _, ref := range extractTableRefsFromTokens(st.SQL, defProj, defDS) {
			_, _ = store.GetTable(ref)
		}
	}
}

func extractTableRefsFromTokens(sql, defProj, defDS string) []catalog.TableRef {
	toks := syntax.Scan(sql)
	nonTrivia := collectNonTriviaTokens(toks)
	var refs []catalog.TableRef

	for i := range nonTrivia {
		kw := strings.ToUpper(nonTrivia[i].Text(sql))
		if kw != "FROM" && kw != "JOIN" {
			continue
		}

		if i+1 >= len(nonTrivia) {
			continue
		}

		nextTok := nonTrivia[i+1]
		if nextTok.Kind == syntax.TokenBacktickIdent {
			raw := nextTok.Text(sql)
			if len(raw) < 2 || !strings.HasSuffix(raw, "`") {
				continue
			}
		}

		parts, _ := readDottedIdentFromTokens(sql, nonTrivia, i+1)
		if len(parts) == 0 {
			continue
		}

		ref := tableRefFromPath(parts, defProj, defDS)
		if ref.Table != "" {
			refs = append(refs, ref)
		}
	}

	return refs
}

func buildTempTableMeta(ref catalog.TableRef, cols []catalog.OverlayColumn, isTemp bool) *catalog.TableMeta {
	meta := &catalog.TableMeta{
		Ref:    ref,
		Type:   catalog.TableTypeTable,
		IsTemp: isTemp,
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

	resolved := syntax.ResolveBranches(entry.text, entry.tokens, proj.Branches, func(stmtSQL string) (*cachedAST, bool) {
		c := e.getOrParseASTLocked(entry, stmtSQL, sha256.Sum256([]byte(stmtSQL)))

		return c, c.parseErr == nil && !isNilNode(c.astStmt)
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
	if err == nil {
		return 0, 0, ""
	}

	raw := strings.TrimSpace(err.Error())
	if m := googleSQLErrLocRe.FindStringSubmatchIndex(raw); len(m) >= 6 {
		line, _ = strconv.Atoi(raw[m[2]:m[3]])
		col, _ = strconv.Atoi(raw[m[4]:m[5]])
	}

	firstLine, _, _ := strings.Cut(raw, "\n")

	return line, col, strings.TrimSpace(firstLine)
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
