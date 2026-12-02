package linter

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"sort"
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
	"github.com/paulourio/bqlang/linter/rules"
)

// Option configures a Linter instance during New.
type Option func(*Linter) error

// WithConfigLoader configures the .bqlang/config.toml loader.
func WithConfigLoader(loader *bqconfig.Loader) Option {
	return func(l *Linter) error {
		l.loader = loader

		return nil
	}
}

// WithDefaultConfig sets the fallback configuration used when no loader or
// per-call Config is provided.
func WithDefaultConfig(cfg *bqconfig.LoadedConfig) Option {
	return func(l *Linter) error {
		l.defaultCfg = cfg

		return nil
	}
}

// WithStore attaches a caller-owned catalog.Store for semantic resolution.
func WithStore(store *catalog.Store) Option {
	return func(l *Linter) error {
		l.store = store

		return nil
	}
}

// WithResolve overrides the default catalog resolution mode.
func WithResolve(mode bqconfig.ResolveMode) Option {
	return func(l *Linter) error {
		l.resolveMode = mode
		l.resolveSet = true

		return nil
	}
}

// WithOverrides configures default CLI-level rule/severity overrides.
func WithOverrides(overrides *bqconfig.LintOverrides) Option {
	return func(l *Linter) error {
		l.overrides = overrides

		return nil
	}
}

// WithClientConfig configures IDE/LSP client-level settings in 5-level precedence.
func WithClientConfig(
	lintOpts *bqconfig.LintOptions,
	lintDef bqconfig.LintDefinedFields,
	lspOpts *bqconfig.LSPOptions,
	lspDef bqconfig.LSPDefinedFields,
) Option {
	return func(l *Linter) error {
		l.clientLint = lintOpts
		l.clientLintDefined = lintDef
		l.clientLSP = lspOpts
		l.clientLSPDefined = lspDef

		return nil
	}
}

// cliOnlyRuleCodes lists rules that only run in batch CLI sessions (bqlint,
// bqpls check). BQL003 reformats whole files through bqfmt, which is noise in
// an editor that already formats on save, so bqpls serve never enables it.
var cliOnlyRuleCodes = map[string]bool{"BQL003": true}

// WithCLIOnlyRules permits CLI-only rules such as BQL003 (format-drift) to be
// enabled by configuration or selectors. Editor sessions omit it.
func WithCLIOnlyRules() Option {
	return func(l *Linter) error {
		l.cliOnlyRules = true

		return nil
	}
}

// WithStmtCache attaches an in-run statement FlatAST deduplication cache to Linter.
func WithStmtCache(cache *StmtArenaCache) Option {
	return func(l *Linter) error {
		l.stmtCache = cache

		return nil
	}
}

// CheckOptions supplies per-check overrides and configuration inputs.
type CheckOptions struct {
	Filename          string
	Config            *bqconfig.LoadedConfig
	Overrides         *bqconfig.LintOverrides
	ClientLint        *bqconfig.LintOptions
	ClientLintDefined bqconfig.LintDefinedFields
	ClientLSP         *bqconfig.LSPOptions
	ClientLSPDefined  bqconfig.LSPDefinedFields
	Resolve           *bqconfig.ResolveMode
	Store             *catalog.Store
	StmtCache         *StmtArenaCache
}

// CheckResult holds diagnostics from CheckWithMeta along with unique referenced
// catalog tables, ML models, and stored procedures extracted from the parsed statements.
type CheckResult struct {
	Diagnostics []Diagnostic
	TableRefs   []catalog.TableRef
	ModelRefs   []catalog.TableRef
	RoutineRefs []catalog.TableRef
}

// InnerAnalyzeErr captures a semantic error from an inner statement inside a
// procedural block (BEGIN...END, IF, CASE, loops).
type InnerAnalyzeErr struct {
	Err                error
	Line               int
	Col                int
	Message            string
	HasExprPlaceholder bool
	UnresolvedRefs     []catalog.TableRef
	PendingRefs        []catalog.TableRef
}

// PreparedStatement holds pre-parsed and optionally pre-analyzed IR for one
// top-level statement in PreparedInput.
type PreparedStatement struct {
	ShadowSpan         syntax.ByteSpan
	OrigSpan           syntax.ByteSpan
	SQL                string
	ParseErr           error
	ParseErrLine       int
	ParseErrCol        int
	ParseErrMsg        string
	AnalyzeErr         error
	AnalyzeErrLine     int
	AnalyzeErrCol      int
	AnalyzeErrMsg      string
	InnerAnalyzeErrs   []InnerAnalyzeErr
	FlatAST            *sqlir.FlatAST
	Resolved           []*sqlir.FlatResolved
	HasExprPlaceholder bool
	UnresolvedRefs     []catalog.TableRef
	PendingRefs        []catalog.TableRef
}

// PreparedInput carries pre-extracted syntax and flat IR arenas for
// lock-free linting via CheckPrepared and FixPrepared.
type PreparedInput struct {
	Filename     string
	Source       string
	LineIndex    *syntax.LineIndex
	Tokens       []syntax.Token
	TriggerMask  syntax.TokenTriggerMask
	Projected    syntax.ProjectedSQL
	Statements   []PreparedStatement
	BranchErrors []BranchSyntaxError
	// Branches holds the secondary {% elif %} / {% else %} branches of
	// Projected, parsed for report-only linting. When nil while
	// Projected.Branches is not empty, CheckPrepared parses them itself.
	Branches          []PreparedBranch
	Config            *bqconfig.LoadedConfig
	Overrides         *bqconfig.LintOverrides
	ClientLint        *bqconfig.LintOptions
	ClientLintDefined bqconfig.LintDefinedFields
	ClientLSP         *bqconfig.LSPOptions
	ClientLSPDefined  bqconfig.LSPDefinedFields
}

// Linter evaluates SQL diagnostics and autofixes using pure-Go flat IR and
// optional WASM parsing/resolution.
type Linter struct {
	registry          *ruleRegistry
	loader            *bqconfig.Loader
	defaultCfg        *bqconfig.LoadedConfig
	store             *catalog.Store
	resolveMode       bqconfig.ResolveMode
	resolveSet        bool
	overrides         *bqconfig.LintOverrides
	clientLint        *bqconfig.LintOptions
	clientLintDefined bqconfig.LintDefinedFields
	clientLSP         *bqconfig.LSPOptions
	clientLSPDefined  bqconfig.LSPDefinedFields
	stmtCache         *StmtArenaCache
	cliOnlyRules      bool
	ruleTables        ruleTableCache
	stmtLint          stmtLintCache
	lastDiagCount     atomic.Int64
	builtinOnce       sync.Once
	builtinCfg        *bqconfig.LoadedConfig

	parserOnce   sync.Once
	parserOpts   *googlesql.ParserOptions
	parserErr    error
	analyzerOnce sync.Once
	analyzerOpts *googlesql.AnalyzerOptions
	sysVarTF     *googlesql.TypeFactory
	analyzerErr  error

	// branchStatementRuns counts the statements of secondary Jinja branches
	// that runBranchRules lints, and noBranchRunSharing makes it lint each
	// one once per branch, as before; tests use both.
	branchStatementRuns atomic.Uint64
	noBranchRunSharing  bool
}

// New constructs a Linter configured with opts.
func New(opts ...Option) (*Linter, error) {
	l := &Linter{
		registry:    globalRegistry,
		resolveMode: bqconfig.ResolveModeFalse,
	}

	for _, opt := range opts {
		if opt == nil {
			continue
		}

		if err := opt(l); err != nil {
			return nil, err
		}
	}

	return l, nil
}

// Close releases resources held by l without closing caller-provided stores.
func (l *Linter) Close() error {
	if l != nil {
		l.ResetCaches()
	}

	return nil
}

// ClearStatementCache drops all cached per-statement lint findings held by l
// so steady-state retained memory drops to zero (for example when closing
// editor documents).
func (l *Linter) ClearStatementCache() {
	if l == nil {
		return
	}

	l.stmtLint.clear()
}

// ResetCaches clears all in-memory caches held by l (the per-statement lint
// cache and resolved rule-table cache) without modifying caller-provided caches
// or stores.
func (l *Linter) ResetCaches() {
	if l == nil {
		return
	}

	l.stmtLint.clear()
	l.ruleTables.clear()
	l.lastDiagCount.Store(0)
}

// Check lints src in memory and returns deterministically sorted diagnostics.
// When effective resolution is false or no catalog.Store is configured, zero
// catalog/cache.db files are opened or queried.
func (l *Linter) Check(ctx context.Context, src string, opts CheckOptions) ([]Diagnostic, error) {
	res, err := l.CheckWithMeta(ctx, src, opts)
	if err != nil {
		return nil, err
	}

	return res.Diagnostics, nil
}

// CheckWithMeta lints src in memory and returns diagnostics alongside unique
// external table references extracted from the parsed statements.
func (l *Linter) CheckWithMeta(ctx context.Context, src string, opts CheckOptions) (CheckResult, error) {
	if l == nil {
		return CheckResult{}, errors.New("linter: nil Linter")
	}

	if err := ctx.Err(); err != nil {
		return CheckResult{}, err
	}

	parsed, err := l.ParseInput(ctx, src, opts)
	if err != nil {
		return CheckResult{}, err
	}

	prepared, err := l.AnalyzeParsed(ctx, parsed, parsed.eff.store)
	if err != nil {
		return CheckResult{}, err
	}

	diags, err := l.checkPreparedWithConfig(ctx, prepared, parsed.eff)
	if err != nil {
		return CheckResult{}, err
	}

	var (
		refs        []catalog.TableRef
		modelRefs   []catalog.TableRef
		routineRefs []catalog.TableRef
	)
	if parsed.eff.resolve && parsed.eff.store != nil {
		defProj := parsed.eff.store.DefaultProject()
		defDS := parsed.eff.store.DefaultDataset()
		refs = CollectPreparedTableRefs(prepared, defProj, defDS)
		modelRefs = CollectPreparedModelRefs(prepared, defProj, defDS)
		routineRefs = CollectPreparedRoutineRefs(prepared, defProj, defDS)
	}

	return CheckResult{
		Diagnostics: diags,
		TableRefs:   refs,
		ModelRefs:   modelRefs,
		RoutineRefs: routineRefs,
	}, nil
}

// CheckPrepared evaluates all enabled rules over pre-parsed/pre-resolved arenas
// without acquiring wasm.WithLock or opening catalog files.
func (l *Linter) CheckPrepared(ctx context.Context, input PreparedInput) ([]Diagnostic, error) {
	if l == nil {
		return nil, errors.New("linter: nil Linter")
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	eff, err := l.resolveEffectiveConfig(CheckOptions{
		Filename:          input.Filename,
		Config:            input.Config,
		Overrides:         input.Overrides,
		ClientLint:        input.ClientLint,
		ClientLintDefined: input.ClientLintDefined,
		ClientLSP:         input.ClientLSP,
		ClientLSPDefined:  input.ClientLSPDefined,
	})
	if err != nil {
		return nil, err
	}

	return l.checkPreparedWithConfig(ctx, input, eff)
}

type effectiveConfig struct {
	loaded       *bqconfig.LoadedConfig
	lint         *bqconfig.LintOptions
	precInput    bqconfig.PrecedenceInput
	enabledRules RuleSet
	// modeGated holds rules the configuration enables but this linter cannot
	// run in the current mode (CLI-only rules outside the CLI, resolution-only
	// rules without resolution). BQL001 must not call their noqa unused.
	modeGated        RuleSet
	fixableRules     RuleSet
	severities       [MaxRules]bqconfig.Severity
	stmtConfigDigest [32]byte
	resolve          bool
	store            *catalog.Store
}

func (l *Linter) resolveEffectiveConfig(opts CheckOptions) (effectiveConfig, error) {
	cfg, err := l.pickLoadedConfig(opts)
	if err != nil {
		return effectiveConfig{}, err
	}

	prec := cfg.PrecedenceInput(opts.Filename)
	l.applyOverridesAndClient(&prec, opts)

	store := opts.Store
	if store == nil {
		store = l.store
	}

	resolveMode := l.effectiveResolveMode(opts, cfg, prec)
	shouldResolve := (resolveMode == bqconfig.ResolveModeTrue || resolveMode == bqconfig.ResolveModeAuto) && store != nil

	mergedLint := cfg.Lint
	if prec.ClientLint != nil && prec.ClientLintDefined.Any() {
		mergedLint = bqconfig.MergeLintOptions(cfg.Lint, cfg.LintDefined, prec.ClientLint, prec.ClientLintDefined)
	}

	key := newRuleTableKey(cfg, prec, shouldResolve)
	table, ok := l.ruleTables.get(key)
	if !ok {
		table = l.resolveRuleTable(prec, shouldResolve)
		table.stmtRuleDigest = computeStmtRuleDigest(table.enabled, mergedLint)
		l.ruleTables.put(key, table)
	}

	var printOpts *formatter.PrintOptions
	if cfg != nil {
		printOpts = cfg.PrintOptions
	}

	return effectiveConfig{
		loaded:           cfg,
		lint:             mergedLint,
		precInput:        prec,
		enabledRules:     table.enabled,
		modeGated:        table.modeGated,
		fixableRules:     table.fixable,
		severities:       table.sevs,
		stmtConfigDigest: combineStmtConfigDigest(table.stmtRuleDigest, printOpts),
		resolve:          shouldResolve,
		store:            store,
	}, nil
}

// resolveRuleTable resolves every implemented registry rule against prec.
func (l *Linter) resolveRuleTable(prec bqconfig.PrecedenceInput, shouldResolve bool) *ruleTable {
	t := &ruleTable{}

	for i := range l.registry.rules {
		m := &l.registry.rules[i]
		if !m.Implemented {
			continue
		}

		res := bqconfig.ResolveRule(l.registry.specs[i], prec)
		t.sevs[m.ID] = res.Severity
		switch {
		case !res.Enabled:
		case !l.cliOnlyRules && cliOnlyRuleCodes[m.Code]:
			t.modeGated = t.modeGated.With(m.ID)
		default:
			t.enabled = t.enabled.With(m.ID)
			if m.ResolutionMode == ResolutionRequired && !shouldResolve {
				t.modeGated = t.modeGated.With(m.ID)
			}
		}

		if res.Fixable {
			t.fixable = t.fixable.With(m.ID)
		}
	}

	return t
}

func (l *Linter) pickLoadedConfig(opts CheckOptions) (*bqconfig.LoadedConfig, error) {
	if opts.Config != nil {
		return opts.Config, nil
	}

	if l.loader != nil {
		cfg, err := l.loader.ConfigFor(opts.Filename, opts.Filename == "")
		if err != nil {
			return nil, err
		}

		if cfg != nil {
			return cfg, nil
		}
	}

	if l.defaultCfg != nil {
		return l.defaultCfg, nil
	}

	// One shared built-in configuration, so its rule table is resolved once.
	// Nothing modifies a picked configuration.
	l.builtinOnce.Do(func() { l.builtinCfg = bqconfig.DefaultLoadedConfig() })

	return l.builtinCfg, nil
}

func (l *Linter) applyOverridesAndClient(prec *bqconfig.PrecedenceInput, opts CheckOptions) {
	if opts.Overrides != nil {
		prec.CLI = opts.Overrides
	} else if l.overrides != nil {
		prec.CLI = l.overrides
	}

	if opts.ClientLint != nil || opts.ClientLintDefined.Any() {
		prec.ClientLint = opts.ClientLint
		prec.ClientLintDefined = opts.ClientLintDefined
	} else {
		prec.ClientLint = l.clientLint
		prec.ClientLintDefined = l.clientLintDefined
	}

	if opts.ClientLSP != nil || opts.ClientLSPDefined.Any() {
		prec.ClientLSP = opts.ClientLSP
		prec.ClientLSPDefined = opts.ClientLSPDefined
	} else {
		prec.ClientLSP = l.clientLSP
		prec.ClientLSPDefined = l.clientLSPDefined
	}
}

func (l *Linter) effectiveResolveMode(
	opts CheckOptions,
	cfg *bqconfig.LoadedConfig,
	prec bqconfig.PrecedenceInput,
) bqconfig.ResolveMode {
	if opts.Resolve != nil {
		return *opts.Resolve
	}

	if prec.CLI != nil && prec.CLI.Resolve != nil {
		return *prec.CLI.Resolve
	}

	if cfg != nil && cfg.Lint != nil && cfg.LintDefined.Resolve {
		return cfg.Lint.Resolve
	}

	if prec.ClientLint != nil && prec.ClientLintDefined.Resolve {
		return prec.ClientLint.Resolve
	}

	if l.resolveSet {
		return l.resolveMode
	}

	return bqconfig.ResolveModeFalse
}

func (l *Linter) ensureParserOptions() (*googlesql.ParserOptions, error) {
	l.parserOnce.Do(func() {
		if err := wasm.Init(); err != nil {
			l.parserErr = err

			return
		}

		l.parserOpts, l.parserErr = wasm.NewParserOptions()
	})

	return l.parserOpts, l.parserErr
}

func (l *Linter) ensureAnalyzerOptions() (*googlesql.AnalyzerOptions, error) {
	l.analyzerOnce.Do(func() {
		if err := wasm.Init(); err != nil {
			l.analyzerErr = err

			return
		}

		l.analyzerOpts, l.sysVarTF, l.analyzerErr = wasm.NewAnalyzerOptions()
	})

	return l.analyzerOpts, l.analyzerErr
}

func (l *Linter) prepareInput(
	ctx context.Context,
	src string,
	opts CheckOptions,
	eff effectiveConfig,
) (PreparedInput, error) {
	return l.prepareInputWithMode(ctx, src, opts, eff, eff.resolve)
}

func precCLI(p bqconfig.PrecedenceInput) *bqconfig.LintOverrides {
	return p.CLI
}

func parseSingleStatementLocked(
	stmtSQL string,
	parserOpts *googlesql.ParserOptions,
) (*googlesql.ParserOutput, googlesql.ASTStatementNode, error) {
	resume, err := googlesql.NewParseResumeLocationFromString(stmtSQL)
	if err != nil {
		return nil, nil, err
	}

	out, err := googlesql.ParseNextScriptStatement(resume, parserOpts)
	if err != nil {
		if !syntax.HasGoogleSQLErrorLocation(err) {
			if _, scriptErr := googlesql.ParseScript(stmtSQL, parserOpts, bqlang.DefaultErrorMessageOptions()); scriptErr != nil {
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

type resolveScriptState struct {
	store         *catalog.Store
	tf            *googlesql.TypeFactory
	overlay       *catalog.ScriptOverlay
	overlayTables map[string]*catalog.TableMeta
	analyzerOpts  *googlesql.AnalyzerOptions
	parserOpts    *googlesql.ParserOptions
	cat           *catalog.Catalog
	// loopUntyped names the variables of enclosing FOR ... IN loops whose
	// query failed to analyze; see catalog.IsUntypedLoopVariableError.
	loopUntyped []string
	// blockScopes tracks per-block BindVariable unbind callbacks for
	// BEGIN ... END bodies and EXCEPTION WHEN ERROR THEN handlers.
	blockScopes [][]func()
}

func (s *resolveScriptState) pushBlockScope() {
	s.blockScopes = append(s.blockScopes, nil)
}

func (s *resolveScriptState) popBlockScope() {
	if len(s.blockScopes) == 0 {
		return
	}

	frame := s.blockScopes[len(s.blockScopes)-1]
	s.blockScopes = s.blockScopes[:len(s.blockScopes)-1]

	for _, unbind := range slices.Backward(frame) {
		unbind()
	}

	if len(frame) > 0 {
		s.rebuildCatalog()
	}
}

func newResolveScriptState(store *catalog.Store, analyzerOpts *googlesql.AnalyzerOptions) (*resolveScriptState, error) {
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

	return &resolveScriptState{
		store:        store,
		tf:           tf,
		overlay:      overlay,
		analyzerOpts: analyzerOpts,
		cat:          cat,
	}, nil
}

func (s *resolveScriptState) rebuildCatalog() {
	if cat, err := catalog.NewCatalogForAnalysis(s.store, nil, s.overlay); err == nil {
		s.cat = cat
	}
}

func processResolvedStatementLocked(
	stmtSQL string,
	astStmt googlesql.ASTStatementNode,
	flatAST *sqlir.FlatAST,
	ss *resolveScriptState,
	ps *PreparedStatement,
) {
	processStatementLocked(stmtSQL, astStmt, flatAST, false, ss, ps)
}

func processStatementLocked(
	stmtSQL string,
	astStmt googlesql.ASTStatementNode,
	flatAST *sqlir.FlatAST,
	isInner bool,
	ss *resolveScriptState,
	ps *PreparedStatement,
) {
	if isNilNode(astStmt) {
		return
	}

	if varDecl, ok := astStmt.(*googlesql.ASTVariableDeclaration); ok {
		registerDeclaredVarsLocked(stmtSQL, varDecl, ss)

		return
	}

	if recurseControlStmtLocked(stmtSQL, astStmt, flatAST, ss, ps) {
		return
	}

	isSQL, err := astStmt.IsSqlStatement()
	if err != nil || !isSQL {
		return
	}

	nodeSQL := stmtSQL
	nodeFlat := flatAST
	if isInner {
		nodeSQL, nodeFlat = extractInnerStatementFlatASTLocked(stmtSQL, astStmt, flatAST)
	}

	_ = analyzeSQLNodeLocked(nodeSQL, astStmt, nodeFlat, ss, ps)
}

// extractInnerStatementFlatASTLocked masks stmtSQL outside astStmt's byte
// range (preserving line/column offsets) and extracts a FlatAST rooted at
// astStmt so CALL argument counts, stub named-argument retries, TVF arguments,
// and routine declarations operate on the inner statement rather than its
// enclosing procedural block.
func extractInnerStatementFlatASTLocked(
	stmtSQL string,
	astStmt googlesql.ASTStatementNode,
	fallback *sqlir.FlatAST,
) (string, *sqlir.FlatAST) {
	so, eo, ok := astByteRangeLocked(astStmt)
	if !ok || eo > len(stmtSQL) {
		return stmtSQL, fallback
	}

	innerSQL := syntax.MaskOutside(stmtSQL, so, eo)
	innerTokens, innerMask := syntax.ScanWithFlags(innerSQL)
	if extracted, err := sqlir.ExtractFlatASTLocked(innerSQL, astStmt, innerTokens, innerMask); err == nil && extracted != nil {
		return innerSQL, extracted
	}

	return innerSQL, fallback
}

func recurseControlStmtLocked(
	stmtSQL string,
	astStmt googlesql.ASTStatementNode,
	flatAST *sqlir.FlatAST,
	ss *resolveScriptState,
	ps *PreparedStatement,
) bool {
	switch s := astStmt.(type) {
	case *googlesql.ASTBeginEndBlock:
		walkBeginEndLocked(stmtSQL, s, flatAST, ss, ps)

		return true
	case *googlesql.ASTIfStatement:
		walkIfStmtLocked(stmtSQL, s, flatAST, ss, ps)

		return true
	case *googlesql.ASTCaseStatement:
		walkCaseStmtLocked(stmtSQL, s, flatAST, ss, ps)

		return true
	case *googlesql.ASTWhileStatement:
		body, _ := s.Body()
		walkStmtListLocked(stmtSQL, body, flatAST, ss, ps)

		return true
	case *googlesql.ASTRepeatStatement:
		body, _ := s.Body()
		walkStmtListLocked(stmtSQL, body, flatAST, ss, ps)

		return true
	case *googlesql.ASTForInStatement:
		walkForInLocked(stmtSQL, s, flatAST, ss, ps)

		return true
	case *googlesql.ASTLoopStatement:
		body, _ := s.Body()
		walkStmtListLocked(stmtSQL, body, flatAST, ss, ps)

		return true
	default:
		return false
	}
}

// walkForInLocked analyzes the query of a FOR ... IN loop, binds the loop
// variable to a STRUCT of its output columns for the body, and walks the body.
func walkForInLocked(
	stmtSQL string,
	forIn *googlesql.ASTForInStatement,
	flatAST *sqlir.FlatAST,
	ss *resolveScriptState,
	ps *PreparedStatement,
) {
	body, _ := forIn.Body()
	unbind := bindForInVariableLocked(stmtSQL, forIn, flatAST, ss, ps)
	walkStmtListLocked(stmtSQL, body, flatAST, ss, ps)
	unbind()
}

func bindForInVariableLocked(
	stmtSQL string,
	forIn *googlesql.ASTForInStatement,
	flatAST *sqlir.FlatAST,
	ss *resolveScriptState,
	ps *PreparedStatement,
) func() {
	noop := func() {}

	variable, _ := forIn.Variable()
	query, _ := forIn.Query()
	if ss.parserOpts == nil || isNilNode(variable) || isNilNode(query) {
		return noop
	}

	name, err := variable.GetAsString()
	qs, qe, ok := astByteRangeLocked(query)
	if err != nil || name == "" || !ok || qe > len(stmtSQL) {
		return noop
	}

	// Analyze the query on its own, at its own offsets, so its errors map
	// back to the statement.
	querySQL := syntax.MaskOutside(stmtSQL, qs, qe)
	parsed, parseErr := googlesql.ParseStatement(querySQL, ss.parserOpts)
	if parseErr != nil {
		return noop
	}

	queryStmt, stmtErr := parsed.Statement()
	if stmtErr != nil || isNilNode(queryStmt) {
		return noop
	}

	queryTokens, queryMask := syntax.ScanWithFlags(querySQL)
	queryFlat := flatAST
	if extracted, extractErr := sqlir.ExtractFlatASTLocked(querySQL, queryStmt, queryTokens, queryMask); extractErr == nil && extracted != nil {
		queryFlat = extracted
	}

	out := analyzeSQLNodeLocked(querySQL, queryStmt, queryFlat, ss, ps)

	var (
		recType googlesql.Googlesql_TypeNode
		typed   bool
	)
	if out != nil {
		if rs, rsErr := out.ResolvedStatement(); rsErr == nil && !isNilNode(rs) {
			recType, typed = catalog.LoopRecordType(ss.tf, rs)
		}
	}

	runtime.KeepAlive(out)
	runtime.KeepAlive(parsed)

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

	ss.rebuildCatalog()

	return func() {
		unbind()
		ss.rebuildCatalog()
	}
}

func astByteRangeLocked(n googlesql.ASTNode) (start, end int, ok bool) {
	loc, err := n.Location()
	if err != nil || loc == nil {
		return 0, 0, false
	}

	sp, sErr := loc.Start()
	ep, eErr := loc.End()
	if sErr != nil || eErr != nil || sp == nil || ep == nil {
		return 0, 0, false
	}

	so, soErr := sp.GetByteOffset()
	eo, eoErr := ep.GetByteOffset()
	if soErr != nil || eoErr != nil || so < 0 || eo < so {
		return 0, 0, false
	}

	return int(so), int(eo), true
}

func walkBeginEndLocked(
	stmtSQL string,
	blk *googlesql.ASTBeginEndBlock,
	flatAST *sqlir.FlatAST,
	ss *resolveScriptState,
	ps *PreparedStatement,
) {
	sl, _ := blk.StatementListNode()
	ss.pushBlockScope()
	walkStmtListLocked(stmtSQL, sl, flatAST, ss, ps)
	ss.popBlockScope()

	hl, _ := blk.HandlerList()
	if isNilNode(hl) {
		return
	}

	walkASTChildrenByKindLocked(hl, func(child googlesql.ASTNode) {
		if h, ok := child.(*googlesql.ASTExceptionHandler); ok && !isNilNode(h) {
			hsl, _ := h.StatementList()
			ss.pushBlockScope()
			walkStmtListLocked(stmtSQL, hsl, flatAST, ss, ps)
			ss.popBlockScope()
		}
	})
}

func walkIfStmtLocked(
	stmtSQL string,
	ifStmt *googlesql.ASTIfStatement,
	flatAST *sqlir.FlatAST,
	ss *resolveScriptState,
	ps *PreparedStatement,
) {
	thenList, _ := ifStmt.ThenList()
	walkStmtListLocked(stmtSQL, thenList, flatAST, ss, ps)

	if elseifs, _ := ifStmt.ElseifClauses(); !isNilNode(elseifs) {
		walkASTChildrenByKindLocked(elseifs, func(child googlesql.ASTNode) {
			if ec, ok := child.(*googlesql.ASTElseifClause); ok && !isNilNode(ec) {
				body, _ := ec.Body()
				walkStmtListLocked(stmtSQL, body, flatAST, ss, ps)
			}
		})
	}

	elseList, _ := ifStmt.ElseList()
	walkStmtListLocked(stmtSQL, elseList, flatAST, ss, ps)
}

func walkCaseStmtLocked(
	stmtSQL string,
	caseStmt *googlesql.ASTCaseStatement,
	flatAST *sqlir.FlatAST,
	ss *resolveScriptState,
	ps *PreparedStatement,
) {
	if whens, _ := caseStmt.WhenThenClauses(); !isNilNode(whens) {
		walkASTChildrenByKindLocked(whens, func(child googlesql.ASTNode) {
			if wc, ok := child.(*googlesql.ASTWhenThenClause); ok && !isNilNode(wc) {
				body, _ := wc.Body()
				walkStmtListLocked(stmtSQL, body, flatAST, ss, ps)
			}
		})
	}

	elseList, _ := caseStmt.ElseList()
	walkStmtListLocked(stmtSQL, elseList, flatAST, ss, ps)
}

func walkASTChildrenByKindLocked(parent googlesql.ASTNode, fn func(googlesql.ASTNode)) {
	n, err := parent.NumChildren()
	if err != nil || n <= 0 {
		return
	}

	for i := range n {
		child, childErr := parent.Child(i)
		if childErr == nil && !isNilNode(child) {
			fn(child)
		}
	}
}

func walkStmtListLocked(
	stmtSQL string,
	sl *googlesql.ASTStatementList,
	flatAST *sqlir.FlatAST,
	ss *resolveScriptState,
	ps *PreparedStatement,
) {
	if isNilNode(sl) {
		return
	}

	walkASTChildrenByKindLocked(sl, func(child googlesql.ASTNode) {
		if childStmt, ok := child.(googlesql.ASTStatementNode); ok && !isNilNode(childStmt) {
			processStatementLocked(stmtSQL, childStmt, flatAST, true, ss, ps)
		}
	})
}

func registerDeclaredVarsLocked(stmtSQL string, decl *googlesql.ASTVariableDeclaration, ss *resolveScriptState) {
	varList, err := decl.VariableList()
	if err != nil || isNilNode(varList) {
		return
	}

	typeSQL := extractDeclTypeSQLLocked(stmtSQL, decl)
	if typeSQL == "" {
		return
	}

	resolvedType, rtErr := catalog.AnalyzeType(typeSQL, ss.analyzerOpts, ss.tf)
	if rtErr != nil || isNilNode(resolvedType) {
		return
	}

	inBlock := len(ss.blockScopes) > 0
	added := false
	walkASTChildrenByKindLocked(varList, func(child googlesql.ASTNode) {
		id, ok := child.(*googlesql.ASTIdentifier)
		if !ok || isNilNode(id) {
			return
		}

		if name, nErr := id.GetAsString(); nErr == nil && name != "" {
			if inBlock {
				if unbind, bindErr := ss.overlay.BindVariable(name, resolvedType); bindErr == nil {
					top := len(ss.blockScopes) - 1
					ss.blockScopes[top] = append(ss.blockScopes[top], unbind)
					added = true
				}
			} else if ss.overlay.AddVariable(name, resolvedType) == nil {
				added = true
			}
		}
	})

	if added {
		ss.rebuildCatalog()
	}
}

func extractDeclTypeSQLLocked(stmtSQL string, decl *googlesql.ASTVariableDeclaration) string {
	typeNode, err := decl.Type()
	if err != nil || isNilNode(typeNode) {
		return ""
	}

	loc, err := typeNode.Location()
	if err != nil || loc == nil {
		return ""
	}

	sp, sErr := loc.Start()
	ep, eErr := loc.End()
	if sErr != nil || eErr != nil || sp == nil || ep == nil {
		return ""
	}

	so, _ := sp.GetByteOffset()
	eo, _ := ep.GetByteOffset()
	if so < 0 || eo < so || int(eo) > len(stmtSQL) {
		return ""
	}

	return strings.TrimSpace(stmtSQL[so:eo])
}

func analyzeSQLNodeLocked(
	stmtSQL string,
	astStmt googlesql.ASTStatementNode,
	flatAST *sqlir.FlatAST,
	ss *resolveScriptState,
	ps *PreparedStatement,
) *googlesql.AnalyzerOutput {
	if strings.Contains(stmtSQL, "__bqpls_expr_") {
		ps.HasExprPlaceholder = true

		return nil
	}

	// Query arguments of table-valued functions analyze first, before the
	// mark, so their misses are not the statement's.
	queryArgs := sqlir.AnalyzeTVFQueryArgs(flatAST, func(sql string) ([]catalog.ColumnMeta, bool) {
		return ss.cat.QueryColumns(sql, ss.analyzerOpts, ss.tf)
	})
	scriptTVFs := sqlir.TVFOutputs(flatAST, ss.cat.TableColumns, queryArgs, func(call sqlir.TVFCall) ([]catalog.ColumnMeta, bool) {
		return ss.cat.TVFCallOutput(call, ss.analyzerOpts)
	})
	mark := ss.cat.Mark()

	ss.cat.SetTVFInputs(sqlir.TVFTableInputs(flatAST, ss.cat.TableColumns, queryArgs))
	ss.cat.SetTVFOutputs(scriptTVFs)
	ss.cat.SetCallArguments(sqlir.CallArgumentCount(flatAST))
	out, err := googlesql.AnalyzeStatementFromParserAST(
		astStmt,
		ss.analyzerOpts,
		stmtSQL,
		ss.cat.GoogleSQLCatalog(),
		ss.tf,
	)
	// A stub's named arguments stop GoogleSQL before the rest of the
	// statement; the retry checks that rest.
	err = sqlir.RetryWithoutStubNames(ss.cat, mark, err, flatAST, ss.analyzerOpts, ss.tf, func(e error) catalog.ApproximationContext {
		line, col, _ := parseGoogleSQLError(e)

		return sqlir.ApproximationContext(flatAST, stmtSQL, line, col, ss.cat.OpaqueFunctionsSince(mark), ss.cat.TableColumnNames, queryArgs)
	})
	ss.cat.SetTVFInputs(nil)
	ss.cat.SetTVFOutputs(nil)
	ss.cat.SetCallArguments(-1)

	if err != nil && ss.overlay != nil {
		// A routine whose CREATE fails still declares its signature; later
		// calls are checked against it instead of failing as not found.
		if r, ok := sqlir.RoutineFromDeclaration(flatAST, func(name, typeSQL string) (catalog.ColumnMeta, bool) {
			return catalog.DeclaredColumn(name, typeSQL, ss.analyzerOpts, ss.tf)
		}); ok {
			ss.overlay.AddRoutine(r)
		}
	}

	stmtRefs := collectStatementTableRefKeysLocked(astStmt, ss.store.DefaultProject(), ss.store.DefaultDataset())
	stmtUnresolved, stmtPending := ss.cat.MissedRefs(mark, stmtRefs)
	ps.UnresolvedRefs = appendUniqueRefs(ps.UnresolvedRefs, stmtUnresolved)
	ps.PendingRefs = appendUniqueRefs(ps.PendingRefs, stmtPending)

	approxCtx := func() catalog.ApproximationContext {
		line, col, _ := parseGoogleSQLError(err)

		return sqlir.ApproximationContext(flatAST, stmtSQL, line, col, ss.cat.OpaqueFunctionsSince(mark), ss.cat.TableColumnNames, queryArgs)
	}

	if ss.cat.IsApproximationError(mark, err, approxCtx) || catalog.IsUntypedLoopVariableError(err, ss.loopUntyped) {
		ps.InnerAnalyzeErrs = append(ps.InnerAnalyzeErrs, InnerAnalyzeErr{
			UnresolvedRefs: stmtUnresolved,
			PendingRefs:    stmtPending,
		})

		return nil
	}

	if err != nil {
		line, col, msg := parseGoogleSQLError(err)
		if ps.AnalyzeErr == nil {
			ps.AnalyzeErr = err
			ps.AnalyzeErrLine = line
			ps.AnalyzeErrCol = col
			ps.AnalyzeErrMsg = msg
		}

		ps.InnerAnalyzeErrs = append(ps.InnerAnalyzeErrs, InnerAnalyzeErr{
			Err:                err,
			Line:               line,
			Col:                col,
			Message:            msg,
			HasExprPlaceholder: strings.Contains(msg, "__bqpls_expr_"),
			UnresolvedRefs:     stmtUnresolved,
			PendingRefs:        stmtPending,
		})

		return nil
	}

	ps.InnerAnalyzeErrs = append(ps.InnerAnalyzeErrs, InnerAnalyzeErr{
		UnresolvedRefs: stmtUnresolved,
		PendingRefs:    stmtPending,
	})

	fr, frErr := sqlir.ExtractFlatResolvedOutputLocked(stmtSQL, flatAST, out, ss.cat)
	if frErr == nil && fr != nil {
		ps.Resolved = append(ps.Resolved, fr)
	}

	registerTempTableFromOutputLocked(out, ss)
	registerRoutineFromOutputLocked(out, ss)

	return out
}

// registerRoutineFromOutputLocked makes a function, table function, or
// procedure that out defines visible to the statements after it.
func registerRoutineFromOutputLocked(out *googlesql.AnalyzerOutput, ss *resolveScriptState) {
	if out == nil || ss == nil || ss.overlay == nil {
		return
	}

	rs, err := out.ResolvedStatement()
	if err != nil || isNilNode(rs) {
		return
	}

	if r, ok := catalog.RoutineFromResolved(rs); ok {
		ss.overlay.AddRoutine(r)
	}
}

func registerTempTableFromOutputLocked(out *googlesql.AnalyzerOutput, ss *resolveScriptState) {
	if out == nil || ss == nil || ss.overlay == nil || ss.store == nil {
		return
	}

	rs, err := out.ResolvedStatement()
	if err != nil || isNilNode(rs) {
		return
	}

	if alterStmt, isAlter := rs.(*googlesql.ResolvedAlterTableStmt); isAlter {
		applyAlterTableToOverlayLocked(alterStmt, ss)

		return
	}

	namePath, cols, isTemp, isReplace, ok := extractResolvedCreateTableLocked(rs)
	if !ok {
		return
	}

	ref := catalog.TableRefFromPath(namePath, ss.store.DefaultProject(), ss.store.DefaultDataset())
	if ref.Table == "" {
		return
	}

	if isTemp {
		_ = ss.overlay.AddTempTable(ref, cols)
		if ss.overlayTables == nil {
			ss.overlayTables = make(map[string]*catalog.TableMeta)
		}

		ss.overlayTables[ref.NormalizedKey()] = catalog.NewOverlayTableMeta(ref, cols, true)

		return
	}

	if !isReplace {
		if _, exists := ss.store.GetTable(ref); exists {
			return
		}
	}

	meta := catalog.NewOverlayTableMeta(ref, cols, false)
	_ = ss.overlay.AddTableMeta(meta)
	if ss.overlayTables == nil {
		ss.overlayTables = make(map[string]*catalog.TableMeta)
	}

	ss.overlayTables[ref.NormalizedKey()] = meta
}

func applyAlterTableToOverlayLocked(stmt *googlesql.ResolvedAlterTableStmt, ss *resolveScriptState) {
	namePath, _ := stmt.NamePath()
	ref := catalog.TableRefFromPath(namePath, ss.store.DefaultProject(), ss.store.DefaultDataset())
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
		cols, ok = applyAlterColumnActionLocked(ref, cols, act)
		if ok {
			changed = true
		}
	}

	if !changed {
		return
	}

	updated := *base
	updated.Schema = cols
	if ss.overlayTables == nil {
		ss.overlayTables = make(map[string]*catalog.TableMeta)
	}

	ss.overlayTables[key] = &updated
	_ = ss.overlay.AddTableMeta(&updated)
}

func applyAlterColumnActionLocked(
	ref catalog.TableRef,
	cols []catalog.ColumnMeta,
	act googlesql.ResolvedAlterActionNode,
) ([]catalog.ColumnMeta, bool) {
	switch a := act.(type) {
	case *googlesql.ResolvedAddColumnAction:
		return applyAddColumnActionLocked(ref, cols, a)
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

func applyAddColumnActionLocked(
	ref catalog.TableRef,
	cols []catalog.ColumnMeta,
	a *googlesql.ResolvedAddColumnAction,
) ([]catalog.ColumnMeta, bool) {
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
}

func extractResolvedCreateTableLocked(
	rs googlesql.ResolvedStatementNode,
) (namePath []string, cols []catalog.OverlayColumn, isTemp, isReplace, ok bool) {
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

func (l *Linter) checkPreparedWithConfig(
	ctx context.Context,
	input PreparedInput,
	eff effectiveConfig,
) ([]Diagnostic, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	li := input.LineIndex
	if li == nil {
		li = syntax.NewLineIndex(input.Source)
	}

	tokens := input.Tokens
	mask := input.TriggerMask
	if tokens == nil && input.Source != "" {
		tokens, mask = syntax.ScanWithFlags(input.Source)
		input.Tokens = tokens
		input.TriggerMask = mask
	} else if mask == 0 && len(tokens) > 0 {
		mask = syntax.ComputeTriggerMask(input.Source, tokens)
		input.TriggerMask = mask
	}

	noqa := ParseSuppressions(input.Source, tokens, mask, li, nil)
	initCap := min(len(input.Statements), 64)
	if hint := int(l.lastDiagCount.Load()); hint > initCap {
		maxHint := min(len(input.Statements)*4+16, 16384)
		initCap = min(hint, maxHint)
	}

	out := make([]Diagnostic, 0, initCap)
	out = appendCompilerDiagnostics(out, input, li, tokens)

	if noqa.FileSkipped() {
		noqa.MarkFileSkipUsed()
		sortDiagnostics(out)

		return out, nil
	}

	if eff.enabledRules.IsEmpty() {
		sortDiagnostics(out)

		return out, nil
	}

	out = l.runLintRules(ctx, out, input, eff, li, tokens, mask, noqa)
	// runLintRules stops early when ctx is cancelled. Its findings are then
	// partial, and a caller that cached or published them would report a
	// file as cleaner than it is.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sortDiagnostics(out)
	l.lastDiagCount.Store(int64(len(out)))

	return out, nil
}

func (l *Linter) runLintRules(
	ctx context.Context,
	out []Diagnostic,
	input PreparedInput,
	eff effectiveConfig,
	li *syntax.LineIndex,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	noqa *SuppressionIndex,
) []Diagnostic {
	ruleOptsFn := func(code string) bqconfig.RuleOptions {
		if eff.lint != nil {
			ruleOpts, _ := eff.lint.RuleConfig(code)

			return ruleOpts
		}

		return nil
	}

	var printOpts *formatter.PrintOptions
	if eff.loaded != nil {
		printOpts = eff.loaded.PrintOptions
	}

	emit := func(st *PreparedStatement, f rules.Finding) {
		if d, ok := l.findingToDiagnostic(input, li, noqa, eff, st, f); ok {
			out = append(out, d)
		}
	}

	l.runLexicalRules(input, eff, tokens, mask, printOpts, ruleOptsFn, emit)
	out = l.runCachedStatementPass(ctx, out, input, eff, li, noqa, printOpts, ruleOptsFn)
	out = l.runBranchRules(out, input, eff, li, noqa, printOpts, ruleOptsFn)
	l.runScriptRules(input, eff, printOpts, ruleOptsFn, emit)
	out = l.appendNoqaDiagnostics(out, input, eff, li, mask, noqa)

	return out
}

func (l *Linter) runCachedStatementPass(
	ctx context.Context,
	out []Diagnostic,
	input PreparedInput,
	eff effectiveConfig,
	li *syntax.LineIndex,
	noqa *SuppressionIndex,
	printOpts *formatter.PrintOptions,
	ruleOptsFn func(string) bqconfig.RuleOptions,
) []Diagnostic {
	if len(input.Statements) == 0 {
		return out
	}

	kh := acquireStmtKeyHasher()
	defer releaseStmtKeyHasher(kh)

	var (
		scriptTempTables map[string]struct{}
		scriptVars       map[string]struct{}
		scriptTempDigest [32]byte
		scriptVarDigest  [32]byte
		scratch          stmtEvalScratch
	)

	for i := range input.Statements {
		if ctx.Err() != nil {
			return out
		}

		st := &input.Statements[i]
		if st.ParseErr != nil {
			continue
		}

		findings := l.evalCachedStatementFindings(
			kh,
			input,
			eff,
			st,
			scriptTempTables,
			scriptVars,
			scriptTempDigest,
			scriptVarDigest,
			printOpts,
			ruleOptsFn,
			&scratch,
		)

		if len(findings) > 0 {
			stmtStart := len(out)
			for j := range findings {
				if d, ok := l.findingToDiagnostic(input, li, noqa, eff, st, findings[j]); ok {
					out = append(out, d)
				}
			}

			reconcileAL05WithRF02(out[stmtStart:], eff.fixableRules)
		}

		nextTemps := collectCreatedTempTables(scriptTempTables, st.FlatAST)
		if len(nextTemps) != len(scriptTempTables) {
			scriptTempTables = nextTemps
			scriptTempDigest = digestNameSet(kh, scriptTempTables)
		}

		nextVars := collectDeclaredVars(scriptVars, st.FlatAST)
		if len(nextVars) != len(scriptVars) {
			scriptVars = nextVars
			scriptVarDigest = digestNameSet(kh, scriptVars)
		}
	}

	return out
}

type stmtEvalScratch struct {
	rawFindings []rules.Finding
	hasOrigSpan bool
	astCtx      rules.ASTContext
	stmtCtx     rules.StmtContext
	collectFn   func(rules.Finding)
}

func (s *stmtEvalScratch) collector() func(rules.Finding) {
	if s.collectFn == nil {
		s.collectFn = func(f rules.Finding) {
			if f.IsOrigSpan {
				s.hasOrigSpan = true
			}

			s.rawFindings = append(s.rawFindings, f)
		}
	}

	return s.collectFn
}

func (l *Linter) evalCachedStatementFindings(
	kh *stmtKeyHasher,
	input PreparedInput,
	eff effectiveConfig,
	st *PreparedStatement,
	scriptTempTables, scriptVars map[string]struct{},
	scriptTempDigest, scriptVarDigest [32]byte,
	printOpts *formatter.PrintOptions,
	ruleOptsFn func(string) bqconfig.RuleOptions,
	scratch *stmtEvalScratch,
) []rules.Finding {
	jinjaCF := stmtHasJinjaBlockTag(input, st)
	var analyzeErrs []rules.AnalyzeError
	if st.AnalyzeErr != nil || len(st.InnerAnalyzeErrs) > 0 {
		analyzeErrs = stmtAnalyzeErrors(st)
	}

	key, cacheable := buildStmtLintCacheKey(
		kh,
		eff.stmtConfigDigest,
		input.Source,
		st,
		jinjaCF,
		scriptTempDigest,
		scriptVarDigest,
		analyzeErrs,
	)

	if cacheable {
		if cached, hit := l.stmtLint.get(key, st.Resolved); hit {
			return cached
		}
	}

	scratch.rawFindings = scratch.rawFindings[:0]
	scratch.hasOrigSpan = false
	l.runStatementRulesWithState(
		input.Filename, eff, st, scriptTempTables, scriptVars, printOpts, ruleOptsFn,
		jinjaCF, analyzeErrs, &scratch.astCtx, &scratch.stmtCtx, scratch.collector(),
	)

	if cacheable && !scratch.hasOrigSpan {
		l.stmtLint.put(key, st.Resolved, scratch.rawFindings)
	}

	return scratch.rawFindings
}

func (l *Linter) appendNoqaDiagnostics(
	out []Diagnostic,
	input PreparedInput,
	eff effectiveConfig,
	li *syntax.LineIndex,
	mask syntax.TokenTriggerMask,
	noqa *SuppressionIndex,
) []Diagnostic {
	if !mask.Has(syntax.MaskHasNoqa) || noqa == nil || noqa.FileSkipped() {
		return out
	}

	srcLen := len(input.Source)

	if idBQL001, ok := lookupRuleID("BQL001"); ok &&
		eff.enabledRules.Has(idBQL001) &&
		eff.severities[idBQL001] != bqconfig.SeverityOff &&
		l.registry.bindings[idBQL001].CheckLexical == nil {
		m := &l.registry.rules[idBQL001]
		sev := eff.severities[idBQL001]
		if sev == "" {
			sev = bqconfig.SeverityWarning
		}

		unverifiable, blanketUnverifiable := l.unverifiableNoqaRules(input, eff)
		branchUnverifiable, branchBlanketUnverifiable := l.secondaryBranchUnverifiableNoqaRules(input, eff, unverifiable, blanketUnverifiable)
		unused := noqa.unusedDirectivesForRun(
			unverifiable,
			blanketUnverifiable,
			input.Projected.Branches,
			branchUnverifiable,
			branchBlanketUnverifiable,
		)
		for _, u := range unused {
			os := clampOffset(u.Span.Start, srcLen)
			oe := clampOffset(max(u.Span.End, os), srcLen)
			r := li.RangeAt(os, oe)

			var fixes []Fix
			if u.RemoveEdit.Start >= 0 && u.RemoveEdit.End > u.RemoveEdit.Start && u.RemoveEdit.End <= srcLen &&
				!editViolatesJinjaI2(input, "BQL001", u.RemoveEdit) {
				fixes = []Fix{{
					Description:   "Remove unused noqa directive",
					Applicability: ApplicabilitySafe,
					Cosmetic:      true,
					Edits:         []Edit{u.RemoveEdit},
				}}
			}

			out = append(out, Diagnostic{
				Code:     m.Code,
				Slug:     m.Slug,
				Category: m.Category,
				Severity: sev,
				Start:    os,
				End:      oe,
				Range:    toLinterRange(r),
				Message:  fmt.Sprintf("unused suppression directive %q", u.Raw),
				RuleTags: slices.Clone(m.Tags),
				DocURL:   m.DocURL,
				Fixes:    fixes,
				NoqaEdit: nil,
			})
		}
	}

	if idBQL002, ok := lookupRuleID("BQL002"); ok &&
		eff.enabledRules.Has(idBQL002) &&
		eff.severities[idBQL002] != bqconfig.SeverityOff &&
		l.registry.bindings[idBQL002].CheckLexical == nil {
		m := &l.registry.rules[idBQL002]
		sev := eff.severities[idBQL002]
		if sev == "" {
			sev = bqconfig.SeverityWarning
		}

		for _, e := range noqa.UnknownEntries() {
			os := clampOffset(e.Span.Start, srcLen)
			oe := clampOffset(max(e.Span.End, os), srcLen)
			r := li.RangeAt(os, oe)

			out = append(out, Diagnostic{
				Code:     m.Code,
				Slug:     m.Slug,
				Category: m.Category,
				Severity: sev,
				Start:    os,
				End:      oe,
				Range:    toLinterRange(r),
				Message:  fmt.Sprintf("unknown rule code %q in suppression directive", e.Raw),
				RuleTags: slices.Clone(m.Tags),
				DocURL:   m.DocURL,
				Fixes:    nil,
				NoqaEdit: nil,
			})
		}
	}

	return out
}

// unverifiableNoqaRules returns the rules whose absence of findings in this
// run does not prove a suppression unused, and whether that also holds for
// blanket suppressions. A rule is unverifiable when the configuration
// disables it or sets it off (another config, override, or the IDE may enable
// it), when this mode cannot run it, or, for resolution-only rules, when some
// statement went unresolved. Blankets cover only enabled rules, so they are
// unverifiable only when an enabled rule could not run.
func (l *Linter) unverifiableNoqaRules(input PreparedInput, eff effectiveConfig) (RuleSet, bool) {
	gated := eff.modeGated
	if eff.resolve && hasUnresolvedStatement(input) {
		gated = gated.Or(l.registry.resolutionRequired.And(eff.enabledRules))
	}

	out := l.registry.allSet.AndNot(eff.enabledRules).Or(gated)
	eff.enabledRules.ForEach(func(id RuleID) bool {
		if eff.severities[id] == bqconfig.SeverityOff {
			out = out.With(id)
		}

		return true
	})

	return out, !gated.IsEmpty()
}

// secondaryBranchUnverifiableNoqaRules adds enabled resolution-only rules to
// the unverifiable set for directives targeting secondary Jinja branches, whose
// statements are parsed for report-only linting and never semantically resolved.
func (l *Linter) secondaryBranchUnverifiableNoqaRules(
	input PreparedInput,
	eff effectiveConfig,
	base RuleSet,
	baseBlanket bool,
) (RuleSet, bool) {
	if len(input.Projected.Branches) == 0 {
		return base, baseBlanket
	}

	resEnabled := l.registry.resolutionRequired.And(eff.enabledRules)
	if resEnabled.IsEmpty() {
		return base, baseBlanket
	}

	return base.Or(resEnabled), true
}

func hasUnresolvedStatement(input PreparedInput) bool {
	for i := range input.Statements {
		st := &input.Statements[i]
		if strings.TrimSpace(st.SQL) == "" {
			continue
		}

		if len(st.Resolved) == 0 ||
			st.AnalyzeErr != nil ||
			len(st.Resolved) < len(st.InnerAnalyzeErrs) ||
			st.HasExprPlaceholder ||
			len(st.UnresolvedRefs) > 0 ||
			len(st.PendingRefs) > 0 {
			return true
		}
	}

	return false
}

func isProceduralContainerKind(kind googlesql.ASTNodeKind) bool {
	switch kind {
	case googlesql.ASTNodeKindAstBeginEndBlock,
		googlesql.ASTNodeKindAstIfStatement,
		googlesql.ASTNodeKindAstCaseStatement,
		googlesql.ASTNodeKindAstWhileStatement,
		googlesql.ASTNodeKindAstRepeatStatement,
		googlesql.ASTNodeKindAstForInStatement:
		return true
	default:
		return false
	}
}

func hasAllTempTableKeys(existing map[string]struct{}, temps []sqlir.TempTableEntry) bool {
	for _, tt := range temps {
		if tt.LowerPath == "" {
			continue
		}

		if _, ok := existing[tt.LowerPath]; !ok {
			return false
		}

		if len(tt.Parts) == 1 {
			if _, ok := existing["_session."+tt.LowerPath]; !ok {
				return false
			}
		} else if len(tt.Parts) == 2 && strings.EqualFold(tt.Parts[0], "_session") {
			if _, ok := existing[strings.ToLower(tt.Parts[1])]; !ok {
				return false
			}
		}
	}

	return true
}

func collectCreatedTempTables(existing map[string]struct{}, flatAST *sqlir.FlatAST) map[string]struct{} {
	if flatAST == nil || !flatAST.HasKind(googlesql.ASTNodeKindAstCreateTableStatement) {
		return existing
	}

	temps := flatAST.Scope().TempTables()
	if len(temps) == 0 || hasAllTempTableKeys(existing, temps) {
		return existing
	}

	next := make(map[string]struct{}, len(existing)+len(temps)*2)
	for k := range existing {
		next[k] = struct{}{}
	}

	for _, tt := range temps {
		if tt.LowerPath == "" {
			continue
		}

		next[tt.LowerPath] = struct{}{}
		if len(tt.Parts) == 1 {
			next["_session."+tt.LowerPath] = struct{}{}
		} else if len(tt.Parts) == 2 && strings.EqualFold(tt.Parts[0], "_session") {
			next[strings.ToLower(tt.Parts[1])] = struct{}{}
		}
	}

	return next
}

// collectDeclaredVars returns existing extended with the lower-cased names of
// the variables DECLAREd in flatAST, so later statements' rules can tell
// script variables from columns.
func collectDeclaredVars(existing map[string]struct{}, flatAST *sqlir.FlatAST) map[string]struct{} {
	if flatAST == nil || !flatAST.HasKind(googlesql.ASTNodeKindAstVariableDeclaration) {
		return existing
	}

	vars := flatAST.Scope().DeclaredVars()
	if len(vars) == 0 {
		return existing
	}

	needsCopy := false
	for _, v := range vars {
		if _, ok := existing[v.LowerName]; !ok {
			needsCopy = true

			break
		}
	}

	if !needsCopy {
		return existing
	}

	next := make(map[string]struct{}, len(existing)+len(vars))
	for k := range existing {
		next[k] = struct{}{}
	}

	for _, v := range vars {
		next[v.LowerName] = struct{}{}
	}

	return next
}

func (l *Linter) runLexicalRules(
	input PreparedInput,
	eff effectiveConfig,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	printOpts *formatter.PrintOptions,
	ruleOptsFn func(string) bqconfig.RuleOptions,
	emit func(*PreparedStatement, rules.Finding),
) {
	lexActive := eff.enabledRules
	if l.registry == globalRegistry {
		lexActive = lexActive.And(l.registry.hasLexicalHandler)
		if lexActive.IsEmpty() {
			return
		}
	}

	lexCtx := &rules.LexicalContext{
		FilePath:    input.Filename,
		Source:      input.Source,
		Tokens:      tokens,
		TriggerMask: mask,
		PrintOpts:   printOpts,
		RuleOptsFn:  ruleOptsFn,
		ReportFn:    func(f rules.Finding) { emit(nil, f) },
	}

	lexActive.ForEach(func(id RuleID) bool {
		b := &l.registry.bindings[id]
		if b.CheckLexical == nil || !mask.Has(b.RequiredTokens) {
			return true
		}

		lexCtx.CurrentCode = l.registry.rules[id].Code
		b.CheckLexical(lexCtx)

		return true
	})
}

func (l *Linter) runStatementRules(
	input PreparedInput,
	eff effectiveConfig,
	st *PreparedStatement,
	scriptTempTables, scriptVars map[string]struct{},
	printOpts *formatter.PrintOptions,
	ruleOptsFn func(string) bqconfig.RuleOptions,
	emit func(*PreparedStatement, rules.Finding),
) {
	var (
		astCtx      rules.ASTContext
		stmtCtx     rules.StmtContext
		analyzeErrs []rules.AnalyzeError
	)

	if st.AnalyzeErr != nil || len(st.InnerAnalyzeErrs) > 0 {
		analyzeErrs = stmtAnalyzeErrors(st)
	}

	l.runStatementRulesWithState(
		input.Filename,
		eff,
		st,
		scriptTempTables,
		scriptVars,
		printOpts,
		ruleOptsFn,
		stmtHasJinjaBlockTag(input, st),
		analyzeErrs,
		&astCtx,
		&stmtCtx,
		func(f rules.Finding) { emit(st, f) },
	)
}

func (l *Linter) runStatementASTRules(
	filename string,
	eff effectiveConfig,
	st *PreparedStatement,
	scriptVars map[string]struct{},
	printOpts *formatter.PrintOptions,
	ruleOptsFn func(string) bqconfig.RuleOptions,
	jinjaControlFlow bool,
	astCtx *rules.ASTContext,
	reportFn func(rules.Finding),
) {
	if st.FlatAST == nil {
		return
	}

	astActive := eff.enabledRules
	if len(st.Resolved) == 0 {
		astActive = astActive.AndNot(l.registry.resolutionRequired)
	}

	stmtActive := l.registry.dispatcher.PruneStatement(
		astActive,
		st.FlatAST.TriggerMask,
		&st.FlatAST.KindPresent,
	)
	if stmtActive.IsEmpty() {
		return
	}

	var primaryResolved *sqlir.FlatResolved
	if len(st.Resolved) > 0 && !isProceduralContainerKind(st.FlatAST.Kind(0)) {
		primaryResolved = st.Resolved[0]
	}

	astCtx.Reset(
		filename,
		st.SQL,
		st.FlatAST,
		primaryResolved,
		printOpts,
		ruleOptsFn,
		jinjaControlFlow,
		scriptVars,
		reportFn,
	)
	l.registry.dispatcher.Dispatch(astCtx, st.FlatAST, stmtActive)
}

func (l *Linter) runStatementRulesWithState(
	filename string,
	eff effectiveConfig,
	st *PreparedStatement,
	scriptTempTables, scriptVars map[string]struct{},
	printOpts *formatter.PrintOptions,
	ruleOptsFn func(string) bqconfig.RuleOptions,
	jinjaControlFlow bool,
	analyzeErrs []rules.AnalyzeError,
	astCtx *rules.ASTContext,
	stmtCtx *rules.StmtContext,
	reportFn func(rules.Finding),
) {
	l.runStatementASTRules(
		filename, eff, st, scriptVars, printOpts, ruleOptsFn, jinjaControlFlow, astCtx, reportFn,
	)

	stmtHandlers := eff.enabledRules
	if l.registry == globalRegistry {
		stmtHandlers = stmtHandlers.And(l.registry.hasStmtHandler)
		if stmtHandlers.IsEmpty() {
			return
		}
	}

	stmtCtx.FilePath = filename
	stmtCtx.StmtSQL = st.SQL
	stmtCtx.FlatAST = st.FlatAST
	stmtCtx.Resolved = st.Resolved
	stmtCtx.ScriptTempTables = scriptTempTables
	stmtCtx.HasExprPlaceholder = st.HasExprPlaceholder
	stmtCtx.UnresolvedRefs = st.UnresolvedRefs
	stmtCtx.PendingRefs = st.PendingRefs
	stmtCtx.AnalyzeErrors = analyzeErrs
	stmtCtx.PrintOpts = printOpts
	stmtCtx.RuleOptsFn = ruleOptsFn
	stmtCtx.ReportFn = reportFn
	stmtCtx.ResetScanCache()

	stmtHandlers.ForEach(func(id RuleID) bool {
		b := &l.registry.bindings[id]
		if b.CheckStmt == nil {
			return true
		}

		m := &l.registry.rules[id]
		if m.ResolutionMode == ResolutionRequired && len(st.Resolved) == 0 &&
			(!b.RunOnAnalyzeError || len(stmtCtx.AnalyzeErrors) == 0) {
			return true
		}

		if st.FlatAST != nil && !l.registry.admits(id, st.FlatAST.TriggerMask, &st.FlatAST.KindPresent) {
			return true
		}

		stmtCtx.CurrentCode = m.Code
		b.CheckStmt(stmtCtx)

		return true
	})

	stmtCtx.ResetScanCache()
}

// stmtHasJinjaBlockTag reports whether st's original span contains a Jinja
// block tag ({% ... %}), the marker of render-time control flow.
func stmtHasJinjaBlockTag(input PreparedInput, st *PreparedStatement) bool {
	if !input.TriggerMask.Has(syntax.MaskHasJinja) || len(input.Tokens) == 0 {
		return false
	}

	idx := sort.Search(len(input.Tokens), func(i int) bool {
		return input.Tokens[i].End > st.OrigSpan.Start
	})
	for _, tok := range input.Tokens[idx:] {
		if tok.Start >= st.OrigSpan.End {
			break
		}

		if tok.Kind == syntax.TokenJinjaBlockOpen {
			return true
		}
	}

	return false
}

const maxPooledScriptStmts = 8192

var scriptStmtSlicePool = sync.Pool{}

func acquireScriptStmts(n int) (*[]rules.ScriptStmt, []rules.ScriptStmt) {
	if v, ok := scriptStmtSlicePool.Get().(*[]rules.ScriptStmt); ok && v != nil {
		buf := *v
		if cap(buf) >= n {
			return v, buf[:n]
		}
	}

	buf := make([]rules.ScriptStmt, n)

	return &buf, buf
}

func releaseScriptStmts(holder *[]rules.ScriptStmt, buf []rules.ScriptStmt) {
	if holder == nil || cap(buf) > maxPooledScriptStmts {
		return
	}

	clear(buf)
	*holder = buf[:0]
	scriptStmtSlicePool.Put(holder)
}

func (l *Linter) runScriptRules(
	input PreparedInput,
	eff effectiveConfig,
	printOpts *formatter.PrintOptions,
	ruleOptsFn func(string) bqconfig.RuleOptions,
	emit func(*PreparedStatement, rules.Finding),
) {
	active := eff.enabledRules
	if l.registry == globalRegistry {
		active = active.And(l.registry.hasScriptHandler)
		if active.IsEmpty() {
			return
		}
	}

	if !hasAnyResolved(input.Statements) {
		active = active.AndNot(l.registry.resolutionRequired)
		if active.IsEmpty() {
			return
		}
	}

	scriptMask, scriptKinds := scriptTriggers(input.Statements)
	var (
		holder      *[]rules.ScriptStmt
		scriptStmts []rules.ScriptStmt
		built       bool
		scCtx       rules.ScriptContext
	)

	reportFn := func(f rules.Finding) { emit(nil, f) }

	active.ForEach(func(id RuleID) bool {
		b := &l.registry.bindings[id]
		if b.CheckScript == nil || !l.registry.admits(id, scriptMask, &scriptKinds) {
			return true
		}

		if !built {
			holder, scriptStmts = acquireScriptStmts(len(input.Statements))
			for i := range input.Statements {
				st := &input.Statements[i]
				scriptStmts[i] = rules.ScriptStmt{
					SQL:        st.SQL,
					ShadowSpan: st.ShadowSpan,
					OrigSpan:   st.OrigSpan,
					FlatAST:    st.FlatAST,
					Resolved:   st.Resolved,
				}
			}
			scCtx = rules.ScriptContext{
				FilePath:    input.Filename,
				Source:      input.Source,
				Tokens:      input.Tokens,
				TriggerMask: input.TriggerMask,
				OffsetMap:   input.Projected.OffsetMap,
				Statements:  scriptStmts,
				PrintOpts:   printOpts,
				RuleOptsFn:  ruleOptsFn,
				ReportFn:    reportFn,
			}
			built = true
		}

		scCtx.CurrentCode = l.registry.rules[id].Code
		b.CheckScript(&scCtx)

		return true
	})

	if built {
		releaseScriptStmts(holder, scriptStmts)
	}
}

// scriptTriggers returns the union of the lexical triggers and node kinds of
// the parsed statements. A script rule sees every statement, so its
// pre-filter is tested against this union.
func scriptTriggers(stmts []PreparedStatement) (syntax.TokenTriggerMask, [8]uint64) {
	var (
		mask  syntax.TokenTriggerMask
		kinds [8]uint64
	)

	for i := range stmts {
		if a := stmts[i].FlatAST; a != nil {
			mask |= a.TriggerMask
			for w := range kinds {
				kinds[w] |= a.KindPresent[w]
			}
		}
	}

	return mask, kinds
}

func hasAnyResolved(stmts []PreparedStatement) bool {
	for i := range stmts {
		if len(stmts[i].Resolved) > 0 {
			return true
		}
	}

	return false
}

func (l *Linter) findingToDiagnostic(
	input PreparedInput,
	li *syntax.LineIndex,
	noqa *SuppressionIndex,
	eff effectiveConfig,
	st *PreparedStatement,
	f rules.Finding,
) (Diagnostic, bool) {
	id, ok := lookupRuleID(f.Code)
	if !ok || !eff.enabledRules.Has(id) {
		return Diagnostic{}, false
	}

	m := &l.registry.rules[id]
	sev := eff.severities[id]
	if f.Severity.IsValid() && f.Severity != bqconfig.SeverityOff {
		sev = f.Severity
	}

	if sev == bqconfig.SeverityOff {
		return Diagnostic{}, false
	}

	if sev == "" {
		sev = bqconfig.SeverityWarning
	}

	os, oe := mapFindingSpan(input, st, f.Span, f.IsOrigSpan)
	r := li.RangeAt(os, oe)

	if noqa.matchAndMarkByID(id, m.Code, r.Start.Line) {
		return Diagnostic{}, false
	}

	var tags []DiagnosticTag
	if len(f.Tags) > 0 {
		tags = make([]DiagnosticTag, len(f.Tags))
		for i, t := range f.Tags {
			tags[i] = DiagnosticTag(t)
		}
	} else if len(m.Tags) > 0 {
		tags = slices.Clone(m.Tags)
	}

	fixes := mapFindingFixes(input, st, m.Code, f)

	return Diagnostic{
		Code:     m.Code,
		Slug:     m.Slug,
		Category: m.Category,
		Severity: sev,
		Start:    os,
		End:      oe,
		Range:    toLinterRange(r),
		Message:  f.Message,
		RuleTags: tags,
		DocURL:   m.DocURL,
		Fixes:    fixes,
		NoqaEdit: noqa.ComputeNoqaEdit(m.Code, r.Start.Line),
	}, true
}

func mapFindingSpan(
	input PreparedInput,
	st *PreparedStatement,
	span syntax.ByteSpan,
	isOrig bool,
) (origStart, origEnd int) {
	srcLen := len(input.Source)
	if isOrig || st == nil {
		os := clampOffset(span.Start, srcLen)
		oe := clampOffset(max(span.End, os), srcLen)

		return os, oe
	}

	sStart := st.ShadowSpan.Start + span.Start
	sEnd := st.ShadowSpan.Start + span.End
	if input.Projected.OffsetMap != nil {
		os, oe, ok := input.Projected.OffsetMap.ShadowRangeToOrig(sStart, sEnd)
		if ok {
			return os, oe
		}

		// Even across non-contiguous Jinja placeholders, use mapped bounds when ordered,
		// falling back to OrigSpan when mapping degenerates.
		if oe > os && os >= 0 && oe <= srcLen {
			return os, oe
		}
	} else if sEnd <= srcLen && sStart >= 0 && sEnd >= sStart {
		return sStart, sEnd
	}

	os := clampOffset(st.OrigSpan.Start, srcLen)
	oe := min(os+1, srcLen)

	return os, oe
}

func appendCompilerDiagnostics(
	out []Diagnostic,
	input PreparedInput,
	li *syntax.LineIndex,
	tokens []syntax.Token,
) []Diagnostic {
	for i := range input.Statements {
		st := &input.Statements[i]
		if st.ParseErr != nil {
			line, col, msg := parseErrDetails(st.ParseErr, st.ParseErrLine, st.ParseErrCol, st.ParseErrMsg)
			if d, ok := buildCompilerDiag(input, li, tokens, st, line, col, msg, "syntax"); ok {
				out = append(out, d)
			}

			continue
		}

		out = appendSemanticDiagnostics(out, input, li, tokens, st)
	}

	for _, br := range input.BranchErrors {
		if strings.Contains(br.Message, "__bqpls_expr_") {
			continue
		}

		os, oe, r := tokenRangeAtOffset(li, tokens, input.Source, br.OrigOffset)
		out = append(out, Diagnostic{
			Code:     "syntax",
			Severity: bqconfig.SeverityError,
			Start:    os,
			End:      oe,
			Range:    toLinterRange(r),
			Message:  br.Message,
			NoqaEdit: nil,
		})
	}

	return out
}

func appendSemanticDiagnostics(
	out []Diagnostic,
	input PreparedInput,
	li *syntax.LineIndex,
	tokens []syntax.Token,
	st *PreparedStatement,
) []Diagnostic {
	if len(st.InnerAnalyzeErrs) == 0 {
		if st.AnalyzeErr != nil {
			line, col, msg := parseErrDetails(st.AnalyzeErr, st.AnalyzeErrLine, st.AnalyzeErrCol, st.AnalyzeErrMsg)
			if !shouldSuppressRefs(st.HasExprPlaceholder, msg, st.PendingRefs, st.UnresolvedRefs) {
				if d, ok := buildCompilerDiag(input, li, tokens, st, line, col, msg, "semantic"); ok {
					out = append(out, d)
				}
			}
		}

		return out
	}

	for _, ir := range st.InnerAnalyzeErrs {
		if ir.Err == nil && ir.Message == "" {
			continue
		}

		line, col, msg := parseErrDetails(ir.Err, ir.Line, ir.Col, ir.Message)
		if shouldSuppressRefs(ir.HasExprPlaceholder, msg, ir.PendingRefs, ir.UnresolvedRefs) {
			continue
		}

		if d, ok := buildCompilerDiag(input, li, tokens, st, line, col, msg, "semantic"); ok {
			out = append(out, d)
		}
	}

	return out
}

// stmtAnalyzeErrors returns st's analyzer errors that appendSemanticDiagnostics
// reports, located as byte offsets of st.SQL.
func stmtAnalyzeErrors(st *PreparedStatement) []rules.AnalyzeError {
	var (
		out []rules.AnalyzeError
		li  *syntax.LineIndex
	)

	add := func(err error, line, col int, msg string, hasPlaceholder bool, pending, unresolved []catalog.TableRef) {
		if err == nil && msg == "" {
			return
		}

		line, col, msg = parseErrDetails(err, line, col, msg)
		if line <= 0 || shouldSuppressRefs(hasPlaceholder, msg, pending, unresolved) {
			return
		}

		if li == nil {
			li = syntax.NewLineIndex(st.SQL)
		}

		out = append(out, rules.AnalyzeError{Offset: li.ByteOffsetFromGoogleSQL(line, col), Message: msg})
	}

	if len(st.InnerAnalyzeErrs) == 0 {
		add(st.AnalyzeErr, st.AnalyzeErrLine, st.AnalyzeErrCol, st.AnalyzeErrMsg,
			st.HasExprPlaceholder, st.PendingRefs, st.UnresolvedRefs)

		return out
	}

	for _, ir := range st.InnerAnalyzeErrs {
		add(ir.Err, ir.Line, ir.Col, ir.Message, ir.HasExprPlaceholder, ir.PendingRefs, ir.UnresolvedRefs)
	}

	return out
}

func shouldSuppressRefs(
	hasPlaceholder bool,
	errMsg string,
	pendingRefs, unresolvedRefs []catalog.TableRef,
) bool {
	if hasPlaceholder || strings.Contains(errMsg, "__bqpls_expr_") {
		return true
	}

	return len(pendingRefs) > 0 || len(unresolvedRefs) > 0
}

func buildCompilerDiag(
	input PreparedInput,
	li *syntax.LineIndex,
	tokens []syntax.Token,
	st *PreparedStatement,
	errLine, errCol int,
	errMsg, code string,
) (Diagnostic, bool) {
	if strings.Contains(errMsg, "__bqpls_expr_") {
		return Diagnostic{}, false
	}

	origOff := st.OrigSpan.Start
	if errLine > 0 {
		stmtIdx := syntax.NewLineIndex(st.SQL)
		localOff := stmtIdx.ByteOffsetFromGoogleSQL(errLine, errCol)
		if input.Projected.OffsetMap != nil {
			mapped, ok := input.Projected.OffsetMap.ShadowByteToOrig(st.ShadowSpan.Start + localOff)
			if !ok {
				return Diagnostic{}, false
			}

			origOff = mapped
		} else {
			origOff = st.ShadowSpan.Start + localOff
		}
	}

	os, oe, r := tokenRangeAtOffset(li, tokens, input.Source, origOff)

	return Diagnostic{
		Code:     code,
		Severity: bqconfig.SeverityError,
		Start:    os,
		End:      oe,
		Range:    toLinterRange(r),
		Message:  errMsg,
		NoqaEdit: nil,
	}, true
}

func tokenRangeAtOffset(
	li *syntax.LineIndex,
	tokens []syntax.Token,
	text string,
	off int,
) (start, end int, r syntax.Range) {
	off = clampOffset(off, len(text))

	if tok, _, ok := syntax.TokenAt(tokens, off); ok && !tok.IsTrivia() && tok.End > tok.Start {
		return tok.Start, tok.End, li.RangeAt(tok.Start, tok.End)
	}

	if tok, _, ok := syntax.TokenBefore(tokens, off); ok && !tok.IsTrivia() && tok.End > tok.Start {
		return tok.Start, tok.End, li.RangeAt(tok.Start, tok.End)
	}

	end = min(off+1, len(text))

	return off, end, li.RangeAt(off, end)
}

func sortDiagnostics(diags []Diagnostic) {
	sort.Slice(diags, func(i, j int) bool {
		a, b := diags[i], diags[j]
		if a.Range.Start.Line != b.Range.Start.Line {
			return a.Range.Start.Line < b.Range.Start.Line
		}

		if a.Range.Start.Character != b.Range.Start.Character {
			return a.Range.Start.Character < b.Range.Start.Character
		}

		if a.End != b.End {
			return a.End < b.End
		}

		if a.Code != b.Code {
			return a.Code < b.Code
		}

		return a.Message < b.Message
	})
}

func toLinterRange(r syntax.Range) Range {
	return Range{
		Start: Position{Line: r.Start.Line, Character: r.Start.Character},
		End:   Position{Line: r.End.Line, Character: r.End.Character},
	}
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

func clampOffset(off, maxLen int) int {
	if off < 0 {
		return 0
	}

	if off > maxLen {
		return maxLen
	}

	return off
}

func parseErrDetails(err error, line, col int, msg string) (outLine, outCol int, outMsg string) {
	if err == nil {
		return line, col, msg
	}

	if msg != "" && line > 0 {
		return line, col, msg
	}

	pLine, pCol, pMsg := parseGoogleSQLError(err)
	if line == 0 {
		line = pLine
		col = pCol
	}

	if msg == "" {
		msg = pMsg
	}

	return line, col, msg
}

func parseGoogleSQLError(err error) (line, col int, msg string) {
	return syntax.ParseGoogleSQLError(err)
}

func isNilNode(v any) bool {
	if v == nil {
		return true
	}

	rv := reflect.ValueOf(v)

	return rv.Kind() == reflect.Pointer && rv.IsNil()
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

func collectStatementTableRefKeysLocked(astStmt googlesql.ASTNode, defProj, defDS string) map[string]struct{} {
	if isNilNode(astStmt) {
		return nil
	}

	keys := make(map[string]struct{})
	walkASTNodesLocked(astStmt, func(n googlesql.ASTNode) bool {
		pe := extractTableOrDMLPathExprLocked(n)
		if isNilNode(pe) {
			return true
		}

		parts, _ := pe.ToIdentifierVector()
		ref := catalog.TableRefFromPath(parts, defProj, defDS)
		if ref.Table != "" {
			keys[strings.ToLower(ref.FullName())] = struct{}{}
		}

		return true
	})

	return keys
}

func extractTableOrDMLPathExprLocked(n googlesql.ASTNode) *googlesql.ASTPathExpression {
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
		return dmlGeneralizedTargetPathLocked(node, node.TargetPath)
	case *googlesql.ASTDeleteStatement:
		return dmlGeneralizedTargetPathLocked(node, node.TargetPath)
	case *googlesql.ASTUpdateStatement:
		return dmlGeneralizedTargetPathLocked(node, node.TargetPath)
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

func dmlGeneralizedTargetPathLocked(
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

func walkASTNodesLocked(node googlesql.ASTNode, fn func(googlesql.ASTNode) bool) {
	if isNilNode(node) || !fn(node) {
		return
	}

	n, err := node.NumChildren()
	if err != nil || n <= 0 {
		return
	}

	for i := range n {
		child, childErr := node.Child(i)
		if childErr == nil && !isNilNode(child) {
			walkASTNodesLocked(child, fn)
		}
	}
}

func appendUniqueRefs(dst, add []catalog.TableRef) []catalog.TableRef {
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
