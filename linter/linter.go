package linter

import (
	"context"
	"errors"
	"fmt"
	"reflect"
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
	fallbackResolve   *bqconfig.ResolveMode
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
type InnerAnalyzeErr = sqlir.InnerAnalyzeResult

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
	HasSemicolon       bool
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
	Store             *catalog.Store
	ResolveMode       bqconfig.ResolveMode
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
	if (parsed.eff.resolve || parsed.anyStmtResolve) && parsed.eff.store != nil {
		defProj, defDS := effectiveDefaultProjectDataset(parsed.eff, parsed.eff.store)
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

	var resolvePtr *bqconfig.ResolveMode
	if input.ResolveMode != "" {
		rm := input.ResolveMode
		resolvePtr = &rm
	}

	eff, err := l.resolveEffectiveConfig(CheckOptions{
		Filename:          input.Filename,
		Config:            input.Config,
		Overrides:         input.Overrides,
		ClientLint:        input.ClientLint,
		ClientLintDefined: input.ClientLintDefined,
		ClientLSP:         input.ClientLSP,
		ClientLSPDefined:  input.ClientLSPDefined,
		Store:             input.Store,
		fallbackResolve:   resolvePtr,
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
	resolveMode      bqconfig.ResolveMode
	store            *catalog.Store
	checkOpts        CheckOptions
}

func (l *Linter) resolveEffectiveConfig(opts CheckOptions) (effectiveConfig, error) {
	cfg, err := l.pickLoadedConfig(opts)
	if err != nil {
		return effectiveConfig{}, err
	}

	return l.resolveEffectiveConfigForLoaded(opts, cfg), nil
}

func (l *Linter) resolveEffectiveConfigForLoaded(opts CheckOptions, cfg *bqconfig.LoadedConfig) effectiveConfig {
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
		resolveMode:      resolveMode,
		store:            store,
		checkOpts:        opts,
	}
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

	if opts.fallbackResolve != nil {
		return *opts.fallbackResolve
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
	return l.prepareInputWithMode(ctx, src, opts, eff, true)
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

func analyzePreparedStatementLocked(
	stmtSQL string,
	astStmt googlesql.ASTStatementNode,
	flatAST *sqlir.FlatAST,
	sa *sqlir.ScriptAnalyzer,
	ps *PreparedStatement,
) {
	var res sqlir.ScriptStatementResult
	sa.ProcessStatementLocked(sqlir.ScriptStatementInput{
		SQL:     stmtSQL,
		ASTStmt: astStmt,
		FlatAST: flatAST,
	}, &res)

	ps.AnalyzeErr = res.AnalyzeErr
	ps.AnalyzeErrLine = res.AnalyzeErrLine
	ps.AnalyzeErrCol = res.AnalyzeErrCol
	ps.AnalyzeErrMsg = res.AnalyzeErrMsg
	ps.InnerAnalyzeErrs = res.InnerResults
	ps.Resolved = res.FlatResolved
	ps.HasExprPlaceholder = res.HasExprPlaceholder
	ps.UnresolvedRefs = res.UnresolvedRefs
	ps.PendingRefs = res.PendingRefs
}

func (l *Linter) checkPreparedWithConfig(
	ctx context.Context,
	input PreparedInput,
	eff effectiveConfig,
) ([]Diagnostic, error) {
	diags, _, _, _, err := l.checkPreparedWithDirectives(ctx, input, eff)

	return diags, err
}

func (l *Linter) checkPreparedWithDirectives(
	ctx context.Context,
	input PreparedInput,
	eff effectiveConfig,
) ([]Diagnostic, effectiveConfig, map[int]effectiveConfig, *bqconfig.DirectiveOverlay, error) {
	if err := ctx.Err(); err != nil {
		return nil, effectiveConfig{}, nil, nil, err
	}

	if err := syntax.CheckSourceSize(len(input.Source)); err != nil {
		return nil, effectiveConfig{}, nil, nil, err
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

	var (
		dirOverlay *bqconfig.DirectiveOverlay
		stmtEffs   map[int]effectiveConfig
	)

	if mask.Has(syntax.MaskHasDirective) {
		dirOverlay = eff.loaded.ResolveDirectivesWithTokens(
			input.Source,
			tokens,
			mask,
			li,
			projectedStatementSpans(input),
		)
		if dirOverlay.File != eff.loaded {
			eff = l.resolveEffectiveConfigForLoaded(eff.checkOpts, dirOverlay.File)
		}

		if len(dirOverlay.Statements) > 0 {
			stmtEffs = make(map[int]effectiveConfig, len(dirOverlay.Statements))
			for stmtIdx, stmtCfg := range dirOverlay.Statements {
				stmtEffs[stmtIdx] = l.resolveEffectiveConfigForLoaded(eff.checkOpts, stmtCfg)
			}
		}
	}

	noqa := ParseSuppressions(input.Source, tokens, mask, li, nil)
	initCap := min(len(input.Statements), 64)
	if hint := int(l.lastDiagCount.Load()); hint > initCap {
		maxHint := min(len(input.Statements)*4+16, 16384)
		initCap = min(hint, maxHint)
	}

	out := make([]Diagnostic, 0, initCap)
	out = appendCompilerDiagnostics(out, input, eff, stmtEffs, dirOverlay, li, tokens)

	if noqa.FileSkipped() {
		noqa.MarkFileSkipUsed()
		sortDiagnostics(out)

		return out, eff, stmtEffs, dirOverlay, nil
	}

	if eff.enabledRules.IsEmpty() && !anyStmtRulesEnabled(stmtEffs) {
		sortDiagnostics(out)

		return out, eff, stmtEffs, dirOverlay, nil
	}

	out = l.runLintRules(ctx, out, input, eff, stmtEffs, dirOverlay, li, tokens, mask, noqa)
	// runLintRules stops early when ctx is cancelled. Its findings are then
	// partial, and a caller that cached or published them would report a
	// file as cleaner than it is.
	if err := ctx.Err(); err != nil {
		return nil, effectiveConfig{}, nil, nil, err
	}

	sortDiagnostics(out)
	l.lastDiagCount.Store(int64(len(out)))

	return out, eff, stmtEffs, dirOverlay, nil
}

func projectedStatementSpans(input PreparedInput) []syntax.StatementSpan {
	if len(input.Statements) == 0 {
		if input.Projected.OffsetMap != nil || input.TriggerMask.Has(syntax.MaskHasJinja) {
			return []syntax.StatementSpan{}
		}

		return nil
	}

	out := make([]syntax.StatementSpan, len(input.Statements))
	for i := range input.Statements {
		st := &input.Statements[i]
		span := st.OrigSpan
		if span.End <= span.Start && st.ShadowSpan.End > st.ShadowSpan.Start && input.Projected.OffsetMap == nil {
			span = st.ShadowSpan
		}

		out[i] = syntax.StatementSpan{
			Start:        span.Start,
			End:          span.End,
			HasSemicolon: st.HasSemicolon,
		}
	}

	return out
}

func effectiveAtOffset(
	base effectiveConfig,
	stmtEffs map[int]effectiveConfig,
	dirOverlay *bqconfig.DirectiveOverlay,
	origOffset int,
) effectiveConfig {
	if len(stmtEffs) == 0 || dirOverlay == nil {
		return base
	}

	if si := dirOverlay.StatementAtOffset(origOffset); si >= 0 {
		if ov, ok := stmtEffs[si]; ok {
			return ov
		}
	}

	return base
}

func effectiveDefaultProjectDataset(eff effectiveConfig, store *catalog.Store) (string, string) {
	var defProj, defDS string
	if store != nil {
		defProj = store.DefaultProject()
		defDS = store.DefaultDataset()
	}

	if eff.precInput.ClientLSP != nil {
		if eff.precInput.ClientLSPDefined.DefaultProject {
			defProj = eff.precInput.ClientLSP.DefaultProject
		}

		if eff.precInput.ClientLSPDefined.DefaultDataset {
			defDS = eff.precInput.ClientLSP.DefaultDataset
		}
	}

	if eff.loaded != nil && eff.loaded.LSP != nil {
		if eff.loaded.LSPDefined.DefaultProject {
			defProj = eff.loaded.LSP.DefaultProject
		}

		if eff.loaded.LSPDefined.DefaultDataset {
			defDS = eff.loaded.LSP.DefaultDataset
		}
	}

	return defProj, defDS
}

func anyStmtRulesEnabled(stmtEffs map[int]effectiveConfig) bool {
	for _, se := range stmtEffs {
		if !se.enabledRules.IsEmpty() {
			return true
		}
	}

	return false
}

func anyStmtResolves(stmtEffs map[int]effectiveConfig) bool {
	for _, se := range stmtEffs {
		if se.resolve {
			return true
		}
	}

	return false
}

func unionEnabledRules(eff effectiveConfig, stmtEffs map[int]effectiveConfig) effectiveConfig {
	if len(stmtEffs) == 0 {
		return eff
	}

	out := eff
	for _, se := range stmtEffs {
		out.enabledRules = out.enabledRules.Or(se.enabledRules)
	}

	return out
}

func (l *Linter) runLintRules(
	ctx context.Context,
	out []Diagnostic,
	input PreparedInput,
	eff effectiveConfig,
	stmtEffs map[int]effectiveConfig,
	dirOverlay *bqconfig.DirectiveOverlay,
	li *syntax.LineIndex,
	tokens []syntax.Token,
	mask syntax.TokenTriggerMask,
	noqa *SuppressionIndex,
) []Diagnostic {
	ruleOptsFn := ruleOptsFuncFor(eff)

	var printOpts *formatter.PrintOptions
	if eff.loaded != nil {
		printOpts = eff.loaded.PrintOptions
	}

	emit := func(st *PreparedStatement, f rules.Finding) {
		findingEff := eff
		if len(stmtEffs) > 0 && dirOverlay != nil {
			os, _ := mapFindingSpan(input, st, f.Span, f.IsOrigSpan)
			findingEff = effectiveAtOffset(eff, stmtEffs, dirOverlay, os)
		}

		if d, ok := l.findingToDiagnostic(input, li, noqa, findingEff, st, f); ok {
			out = append(out, d)
		}
	}

	allEnabledEff := unionEnabledRules(eff, stmtEffs)

	l.runLexicalRules(input, allEnabledEff, tokens, mask, printOpts, ruleOptsFn, emit)
	out = l.runCachedStatementPass(ctx, out, input, eff, stmtEffs, li, noqa, printOpts, ruleOptsFn)
	out = l.runBranchRules(out, input, eff, stmtEffs, dirOverlay, li, noqa, printOpts, ruleOptsFn)
	l.runScriptRules(input, eff, stmtEffs, dirOverlay, printOpts, ruleOptsFn, emit)
	out = l.appendNoqaDiagnostics(out, input, eff, stmtEffs, dirOverlay, li, mask, noqa)
	out = l.appendDirectiveDiagnostics(out, input, eff, dirOverlay, li)

	return out
}

func ruleOptsFuncFor(eff effectiveConfig) func(string) bqconfig.RuleOptions {
	return func(code string) bqconfig.RuleOptions {
		if eff.lint != nil {
			ruleOpts, _ := eff.lint.RuleConfig(code)

			return ruleOpts
		}

		return nil
	}
}

func (l *Linter) runCachedStatementPass(
	ctx context.Context,
	out []Diagnostic,
	input PreparedInput,
	eff effectiveConfig,
	stmtEffs map[int]effectiveConfig,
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

		curEff, curPrintOpts, curRuleOptsFn := effectiveForStatement(eff, stmtEffs, i, printOpts, ruleOptsFn)
		if !curEff.enabledRules.IsEmpty() {
			out = l.appendStatementFindings(
				kh,
				out,
				input,
				curEff,
				st,
				li,
				noqa,
				scriptTempTables,
				scriptVars,
				scriptTempDigest,
				scriptVarDigest,
				curPrintOpts,
				curRuleOptsFn,
				&scratch,
			)
		}

		nextTemps, tempsChanged := updateScriptTempTables(scriptTempTables, st.FlatAST)
		if tempsChanged {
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

func effectiveForStatement(
	base effectiveConfig,
	stmtEffs map[int]effectiveConfig,
	stmtIdx int,
	basePrintOpts *formatter.PrintOptions,
	baseRuleOptsFn func(string) bqconfig.RuleOptions,
) (effectiveConfig, *formatter.PrintOptions, func(string) bqconfig.RuleOptions) {
	ovEff, ok := stmtEffs[stmtIdx]
	if !ok {
		return base, basePrintOpts, baseRuleOptsFn
	}

	po := basePrintOpts
	if ovEff.loaded != nil {
		po = ovEff.loaded.PrintOptions
	}

	return ovEff, po, ruleOptsFuncFor(ovEff)
}

func (l *Linter) appendStatementFindings(
	kh *stmtKeyHasher,
	out []Diagnostic,
	input PreparedInput,
	eff effectiveConfig,
	st *PreparedStatement,
	li *syntax.LineIndex,
	noqa *SuppressionIndex,
	scriptTempTables map[string]struct{},
	scriptVars map[string]struct{},
	scriptTempDigest [32]byte,
	scriptVarDigest [32]byte,
	printOpts *formatter.PrintOptions,
	ruleOptsFn func(string) bqconfig.RuleOptions,
	scratch *stmtEvalScratch,
) []Diagnostic {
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
		scratch,
	)
	if len(findings) == 0 {
		return out
	}

	stmtStart := len(out)
	for j := range findings {
		if d, ok := l.findingToDiagnostic(input, li, noqa, eff, st, findings[j]); ok {
			out = append(out, d)
		}
	}

	reconcileAL05WithRF02(out[stmtStart:], eff.fixableRules)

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
	if eff.resolve && (st.AnalyzeErr != nil || len(st.InnerAnalyzeErrs) > 0) {
		analyzeErrs = stmtAnalyzeErrors(st)
	}

	effSt := st
	if !eff.resolve && len(st.Resolved) > 0 {
		copySt := *st
		copySt.Resolved = nil
		effSt = &copySt
	}

	key, cacheable := buildStmtLintCacheKey(
		kh,
		eff.stmtConfigDigest,
		input.Source,
		effSt,
		jinjaCF,
		scriptTempDigest,
		scriptVarDigest,
		analyzeErrs,
	)

	if cacheable {
		if cached, hit := l.stmtLint.get(key, effSt.Resolved); hit {
			return cached
		}
	}

	scratch.rawFindings = scratch.rawFindings[:0]
	scratch.hasOrigSpan = false
	l.runStatementRulesWithState(
		eff, effSt, scriptTempTables, scriptVars, printOpts, ruleOptsFn,
		jinjaCF, analyzeErrs, &scratch.astCtx, &scratch.stmtCtx, scratch.collector(),
	)

	if cacheable && !scratch.hasOrigSpan {
		l.stmtLint.put(key, effSt.Resolved, scratch.rawFindings)
	}

	return scratch.rawFindings
}

func isRuleActiveInEffective(eff effectiveConfig, id RuleID) bool {
	return eff.enabledRules.Has(id) && eff.severities[id] != bqconfig.SeverityOff
}

func isRuleActiveAnywhere(eff effectiveConfig, stmtEffs map[int]effectiveConfig, id RuleID) bool {
	if isRuleActiveInEffective(eff, id) {
		return true
	}

	for _, se := range stmtEffs {
		if isRuleActiveInEffective(se, id) {
			return true
		}
	}

	return false
}

func (l *Linter) appendNoqaDiagnostics(
	out []Diagnostic,
	input PreparedInput,
	eff effectiveConfig,
	stmtEffs map[int]effectiveConfig,
	dirOverlay *bqconfig.DirectiveOverlay,
	li *syntax.LineIndex,
	mask syntax.TokenTriggerMask,
	noqa *SuppressionIndex,
) []Diagnostic {
	if !mask.HasAny(syntax.MaskHasNoqa|syntax.MaskHasDirective) || noqa == nil || noqa.FileSkipped() {
		return out
	}

	out = l.appendBQL001Diagnostics(out, input, eff, stmtEffs, dirOverlay, li, noqa)
	out = l.appendBQL002Diagnostics(out, input, eff, stmtEffs, dirOverlay, li, noqa)

	return out
}

func (l *Linter) appendBQL001Diagnostics(
	out []Diagnostic,
	input PreparedInput,
	eff effectiveConfig,
	stmtEffs map[int]effectiveConfig,
	dirOverlay *bqconfig.DirectiveOverlay,
	li *syntax.LineIndex,
	noqa *SuppressionIndex,
) []Diagnostic {
	idBQL001, ok := lookupRuleID("BQL001")
	if !ok || !isRuleActiveAnywhere(eff, stmtEffs, idBQL001) || l.registry.bindings[idBQL001].CheckLexical != nil {
		return out
	}

	m := &l.registry.rules[idBQL001]
	srcLen := len(input.Source)

	unverifiable, blanketUnverifiable := l.unverifiableNoqaRules(input, eff)
	branchUnverifiable, branchBlanketUnverifiable := l.secondaryBranchUnverifiableNoqaRules(input, eff, unverifiable, blanketUnverifiable)

	var dirUnverFn func(*NoqaDirective) (RuleSet, bool)
	if len(stmtEffs) > 0 && dirOverlay != nil {
		dirUnverFn = func(d *NoqaDirective) (RuleSet, bool) {
			targetOff := clampOffset(noqa.directiveTargetOffset(d), srcLen)
			dirEff := effectiveAtOffset(eff, stmtEffs, dirOverlay, targetOff)

			return l.unverifiableNoqaRules(input, dirEff)
		}
	}

	unused := noqa.unusedDirectivesForRunWith(
		unverifiable,
		blanketUnverifiable,
		input.Projected.Branches,
		branchUnverifiable,
		branchBlanketUnverifiable,
		dirUnverFn,
	)
	for _, u := range unused {
		os := clampOffset(u.Span.Start, srcLen)
		oe := clampOffset(max(u.Span.End, os), srcLen)

		targetOff := clampOffset(u.targetOffset, srcLen)
		dirEff := effectiveAtOffset(eff, stmtEffs, dirOverlay, targetOff)
		if !isRuleActiveInEffective(dirEff, idBQL001) {
			continue
		}

		out = append(out, buildBQL001Diagnostic(input, li, m, u, dirEff.severities[idBQL001], os, oe, srcLen))
	}

	return out
}

func buildBQL001Diagnostic(
	input PreparedInput,
	li *syntax.LineIndex,
	m *RuleMeta,
	u UnusedNoqa,
	sev bqconfig.Severity,
	os, oe, srcLen int,
) Diagnostic {
	if sev == "" {
		sev = bqconfig.SeverityWarning
	}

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

	return Diagnostic{
		Code:     m.Code,
		Slug:     m.Slug,
		Category: m.Category,
		Severity: sev,
		Start:    os,
		End:      oe,
		Range:    toLinterRange(li.RangeAt(os, oe)),
		Message:  fmt.Sprintf("unused suppression directive %q", u.Raw),
		RuleTags: slices.Clone(m.Tags),
		DocURL:   m.DocURL,
		Fixes:    fixes,
		NoqaEdit: nil,
	}
}

func (l *Linter) appendBQL002Diagnostics(
	out []Diagnostic,
	input PreparedInput,
	eff effectiveConfig,
	stmtEffs map[int]effectiveConfig,
	dirOverlay *bqconfig.DirectiveOverlay,
	li *syntax.LineIndex,
	noqa *SuppressionIndex,
) []Diagnostic {
	idBQL002, ok := lookupRuleID("BQL002")
	if !ok || !isRuleActiveAnywhere(eff, stmtEffs, idBQL002) || l.registry.bindings[idBQL002].CheckLexical != nil {
		return out
	}

	m := &l.registry.rules[idBQL002]
	srcLen := len(input.Source)

	for _, e := range noqa.UnknownEntries() {
		os := clampOffset(e.Span.Start, srcLen)
		oe := clampOffset(max(e.Span.End, os), srcLen)

		dirEff := effectiveAtOffset(eff, stmtEffs, dirOverlay, os)
		if !isRuleActiveInEffective(dirEff, idBQL002) {
			continue
		}

		sev := dirEff.severities[idBQL002]
		if sev == "" {
			sev = bqconfig.SeverityWarning
		}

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

	return out
}

func (l *Linter) appendDirectiveDiagnostics(
	out []Diagnostic,
	input PreparedInput,
	eff effectiveConfig,
	dirOverlay *bqconfig.DirectiveOverlay,
	li *syntax.LineIndex,
) []Diagnostic {
	if dirOverlay == nil || len(dirOverlay.Problems) == 0 {
		return out
	}

	idBQL004, ok := lookupRuleID("BQL004")
	if !ok || !eff.enabledRules.Has(idBQL004) || eff.severities[idBQL004] == bqconfig.SeverityOff {
		return out
	}

	m := &l.registry.rules[idBQL004]
	sev := eff.severities[idBQL004]
	if sev == "" {
		sev = bqconfig.SeverityWarning
	}

	srcLen := len(input.Source)
	for _, p := range dirOverlay.Problems {
		os := clampOffset(p.Start, srcLen)
		oe := clampOffset(max(p.End, os), srcLen)
		r := li.RangeAt(os, oe)

		out = append(out, Diagnostic{
			Code:     m.Code,
			Slug:     m.Slug,
			Category: m.Category,
			Severity: sev,
			Start:    os,
			End:      oe,
			Range:    toLinterRange(r),
			Message:  p.Message,
			RuleTags: slices.Clone(m.Tags),
			DocURL:   m.DocURL,
			Fixes:    nil,
			NoqaEdit: nil,
		})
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

func dropStatementIsTable(payload string) bool {
	obj, _, _ := strings.Cut(strings.TrimSpace(payload), "|")

	return strings.EqualFold(obj, "TABLE")
}

func sessionTempTableName(cleaned []string) (string, bool) {
	switch len(cleaned) {
	case 2:
		if strings.EqualFold(cleaned[0], "_session") {
			return cleaned[1], true
		}
	case 3:
		if strings.EqualFold(cleaned[1], "_session") {
			return cleaned[2], true
		}
	}

	return "", false
}

func tempTableNameKeys(parts []string) (lowerPath, sessionAlias string) {
	cleaned := splitCleanedTableParts(parts)
	if len(cleaned) == 0 {
		return "", ""
	}

	if len(cleaned) == 1 {
		lowerPath = strings.ToLower(cleaned[0])
		sessionAlias = "_session." + lowerPath

		return lowerPath, sessionAlias
	}

	if name, ok := sessionTempTableName(cleaned); ok {
		sessionAlias = strings.ToLower(name)
		lowerPath = "_session." + sessionAlias

		return lowerPath, sessionAlias
	}

	lowerParts := make([]string, len(cleaned))
	for i, p := range cleaned {
		lowerParts[i] = strings.ToLower(p)
	}

	return strings.Join(lowerParts, "."), ""
}

func (m tempTableMutation) bareName() string {
	if m.sessionAlias == "" {
		return ""
	}

	if strings.HasPrefix(m.lowerPath, "_session.") {
		return m.sessionAlias
	}

	return m.lowerPath
}

type tempTableMutation struct {
	create       bool
	lowerPath    string
	sessionAlias string
}

func extractTempTableMutation(flatAST *sqlir.FlatAST, uid uint32) (tempTableMutation, bool) {
	var (
		isCreate    bool
		requireSess bool
	)
	switch flatAST.Kind(uid) {
	case googlesql.ASTNodeKindAstCreateTableStatement:
		isCreate = true
		requireSess = flatAST.Nodes[uid].Flags&sqlir.FlagTemp == 0
	case googlesql.ASTNodeKindAstDropStatement:
		if !dropStatementIsTable(flatAST.Payload(uid)) {
			return tempTableMutation{}, false
		}
	case googlesql.ASTNodeKindAstCreateFunctionStatement:
		return tempFunctionMutation(flatAST, uid)
	default:
		return tempTableMutation{}, false
	}

	pathID := flatAST.ChildByKind(uid, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return tempTableMutation{}, false
	}

	parts := flatAST.PathParts(pathID)
	if requireSess {
		if _, ok := sessionTempTableName(splitCleanedTableParts(parts)); !ok {
			return tempTableMutation{}, false
		}
	}

	lp, sa := tempTableNameKeys(parts)
	if lp == "" {
		return tempTableMutation{}, false
	}

	return tempTableMutation{create: isCreate, lowerPath: lp, sessionAlias: sa}, true
}

// tempFunctionMutation records a one-part CREATE TEMP FUNCTION name, the
// only kind of function that can shadow a built-in, under
// rules.TempFunctionKey. Functions are never removed: a later DROP leaves the
// name volatile, which only withholds a fix.
func tempFunctionMutation(flatAST *sqlir.FlatAST, uid uint32) (tempTableMutation, bool) {
	declID := flatAST.ChildByKind(uid, googlesql.ASTNodeKindAstFunctionDeclaration)
	if declID == sqlir.InvalidNode {
		return tempTableMutation{}, false
	}

	pathID := flatAST.ChildByKind(declID, googlesql.ASTNodeKindAstPathExpression)
	if pathID == sqlir.InvalidNode {
		return tempTableMutation{}, false
	}

	parts := flatAST.PathParts(pathID)
	if len(parts) != 1 {
		return tempTableMutation{}, false
	}

	return tempTableMutation{create: true, lowerPath: rules.TempFunctionKey(strings.ToUpper(parts[0]))}, true
}

// updateScriptTempTables applies CREATE TEMP TABLE and DROP TABLE events in
// node-index (source) order across flatAST, returning the updated temp-table
// name set and whether the set changed relative to existing.
func updateScriptTempTables(existing map[string]struct{}, flatAST *sqlir.FlatAST) (map[string]struct{}, bool) {
	if flatAST == nil {
		return existing, false
	}

	if !flatAST.HasKind(googlesql.ASTNodeKindAstCreateTableStatement) &&
		!flatAST.HasKind(googlesql.ASTNodeKindAstDropStatement) &&
		!flatAST.HasKind(googlesql.ASTNodeKindAstCreateFunctionStatement) {
		return existing, false
	}

	var (
		next    map[string]struct{}
		changed bool
	)

	for id := range flatAST.Nodes {
		mut, ok := extractTempTableMutation(flatAST, uint32(id))
		if !ok {
			continue
		}

		cur := existing
		if next != nil {
			cur = next
		}

		if !tempTableMutationChangesSet(cur, mut) {
			continue
		}

		if next == nil {
			next = make(map[string]struct{}, len(existing)+4)
			for k := range existing {
				next[k] = struct{}{}
			}
		}

		applyTempTableMutation(next, mut)
		changed = true
	}

	if !changed {
		return existing, false
	}

	return next, true
}

func tempTableMutationChangesSet(cur map[string]struct{}, mut tempTableMutation) bool {
	_, hasLP := cur[mut.lowerPath]
	hasSA := false
	if mut.sessionAlias != "" {
		_, hasSA = cur[mut.sessionAlias]
	}

	if mut.create {
		return !hasLP || (mut.sessionAlias != "" && !hasSA)
	}

	return hasLP || hasSA
}

func applyTempTableMutation(set map[string]struct{}, mut tempTableMutation) {
	if mut.create {
		set[mut.lowerPath] = struct{}{}
		if mut.sessionAlias != "" {
			set[mut.sessionAlias] = struct{}{}
		}

		return
	}

	delete(set, mut.lowerPath)
	if mut.sessionAlias != "" {
		delete(set, mut.sessionAlias)
	}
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
		astCtx  rules.ASTContext
		stmtCtx rules.StmtContext
	)

	var analyzeErrs []rules.AnalyzeError
	if eff.resolve && (st.AnalyzeErr != nil || len(st.InnerAnalyzeErrs) > 0) {
		analyzeErrs = stmtAnalyzeErrors(st)
	}

	effSt := st
	if !eff.resolve && len(st.Resolved) > 0 {
		copySt := *st
		copySt.Resolved = nil
		effSt = &copySt
	}

	l.runStatementRulesWithState(
		eff,
		effSt,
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
	eff effectiveConfig,
	st *PreparedStatement,
	scriptTempTables, scriptVars map[string]struct{},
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
	if !eff.resolve || len(st.Resolved) == 0 {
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
	if eff.resolve && len(st.Resolved) > 0 && !isProceduralContainerKind(st.FlatAST.Kind(0)) {
		primaryResolved = st.Resolved[0]
	}

	astCtx.Reset(
		st.SQL,
		st.FlatAST,
		primaryResolved,
		printOpts,
		ruleOptsFn,
		jinjaControlFlow,
		scriptVars,
		reportFn,
	)
	astCtx.ScriptTempTables = scriptTempTables
	l.registry.dispatcher.Dispatch(astCtx, st.FlatAST, stmtActive)
}

func (l *Linter) runStatementRulesWithState(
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
		eff, st, scriptTempTables, scriptVars, printOpts, ruleOptsFn, jinjaControlFlow, astCtx, reportFn,
	)

	stmtHandlers := eff.enabledRules
	if l.registry == globalRegistry {
		stmtHandlers = stmtHandlers.And(l.registry.hasStmtHandler)
		if stmtHandlers.IsEmpty() {
			return
		}
	}

	stmtCtx.StmtSQL = st.SQL
	stmtCtx.FlatAST = st.FlatAST
	if eff.resolve {
		stmtCtx.Resolved = st.Resolved
	} else {
		stmtCtx.Resolved = nil
	}
	stmtCtx.ScriptTempTables = scriptTempTables
	stmtCtx.ScriptVars = scriptVars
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
		if m.ResolutionMode == ResolutionRequired && (!eff.resolve || (len(st.Resolved) == 0 &&
			(!b.RunOnAnalyzeError || len(stmtCtx.AnalyzeErrors) == 0))) {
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
		return int(input.Tokens[i].End) > st.OrigSpan.Start
	})
	for _, tok := range input.Tokens[idx:] {
		if int(tok.Start) >= st.OrigSpan.End {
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
	stmtEffs map[int]effectiveConfig,
	dirOverlay *bqconfig.DirectiveOverlay,
	printOpts *formatter.PrintOptions,
	ruleOptsFn func(string) bqconfig.RuleOptions,
	emit func(*PreparedStatement, rules.Finding),
) {
	allEff := unionEnabledRules(eff, stmtEffs)
	active := allEff.enabledRules
	if l.registry == globalRegistry {
		active = active.And(l.registry.hasScriptHandler)
		if active.IsEmpty() {
			return
		}
	}

	if (!eff.resolve && !anyStmtResolves(stmtEffs)) || !hasAnyResolved(input.Statements) {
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
			holder, scriptStmts = buildScriptStmts(input.Statements, eff, stmtEffs, dirOverlay)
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

func buildScriptStmts(
	stmts []PreparedStatement,
	eff effectiveConfig,
	stmtEffs map[int]effectiveConfig,
	dirOverlay *bqconfig.DirectiveOverlay,
) (*[]rules.ScriptStmt, []rules.ScriptStmt) {
	holder, scriptStmts := acquireScriptStmts(len(stmts))
	for i := range stmts {
		st := &stmts[i]
		stEff := eff
		if len(stmtEffs) > 0 && dirOverlay != nil {
			if ov, ok := stmtEffs[i]; ok {
				stEff = ov
			}
		}

		var resolved []*sqlir.FlatResolved
		if stEff.resolve {
			resolved = st.Resolved
		}

		scriptStmts[i] = rules.ScriptStmt{
			SQL:        st.SQL,
			ShadowSpan: st.ShadowSpan,
			OrigSpan:   st.OrigSpan,
			FlatAST:    st.FlatAST,
			Resolved:   resolved,
		}
	}

	return holder, scriptStmts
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
	eff effectiveConfig,
	stmtEffs map[int]effectiveConfig,
	dirOverlay *bqconfig.DirectiveOverlay,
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

		stmtEff := effectiveAtOffset(eff, stmtEffs, dirOverlay, st.OrigSpan.Start)
		if !stmtEff.resolve {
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

	if tok, _, ok := syntax.TokenAt(tokens, off); ok && !tok.IsTrivia() && int(tok.End) > int(tok.Start) {
		return int(tok.Start), int(tok.End), li.RangeAt(int(tok.Start), int(tok.End))
	}

	if tok, _, ok := syntax.TokenBefore(tokens, off); ok && !tok.IsTrivia() && int(tok.End) > int(tok.Start) {
		return int(tok.Start), int(tok.End), li.RangeAt(int(tok.Start), int(tok.End))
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
