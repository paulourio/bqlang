package rules

import (
	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// Applicability describes how safely a fix may be applied automatically.
type Applicability uint8

// Supported Applicability values matching linter.Applicability.
const (
	ApplicabilityNone Applicability = iota
	ApplicabilityDisplayOnly
	ApplicabilityUnsafe
	ApplicabilitySafe
)

// DiagnosticTag classifies diagnostic metadata for LSP 3.17 consumers.
type DiagnosticTag uint8

// Supported DiagnosticTag values matching linter.DiagnosticTag.
const (
	TagUnnecessary DiagnosticTag = 1
	TagDeprecated  DiagnosticTag = 2
)

// EditSpec describes a single UTF-8 byte replacement proposed by a rule.
type EditSpec struct {
	Start   int
	End     int
	NewText string
}

// FixSpec describes a candidate autofix or IDE quick-fix proposed by a rule.
type FixSpec struct {
	Description    string
	Applicability  Applicability
	IsolationLevel uint32
	Cosmetic       bool
	Edits          []EditSpec
	// SourceSpans lists statement-local byte spans whose text from projected
	// SQL was spliced into Edits[*].NewText. The fixer checks them against
	// Jinja safety invariant I2 so hidden {# ... #} or {% ... %} tokens blanked
	// out in Projected.SQL are never silently overwritten or duplicated.
	SourceSpans []syntax.ByteSpan
}

// Finding represents a raw rule diagnostic before span mapping and severity resolution.
type Finding struct {
	Code       string
	Span       syntax.ByteSpan
	IsOrigSpan bool
	Message    string
	Severity   bqconfig.Severity
	Tags       []DiagnosticTag
	Fixes      []FixSpec
}

// RuleBinding connects a registered rule code to its pure-Go evaluation handlers.
//
// RequiredTokens and RequiredKinds form the rule's pre-filter: the linter
// skips the rule wherever a required lexical trigger or node kind is absent,
// so together they must name only facts without which the rule provably
// reports nothing. AST and statement rules test them per statement, script
// rules against the union over the script's parsed statements, and lexical
// rules test RequiredTokens against the whole document.
type RuleBinding struct {
	Code           string
	RequiredTokens syntax.TokenTriggerMask
	ASTKinds       []googlesql.ASTNodeKind
	RequiredKinds  []googlesql.ASTNodeKind
	CheckLexical   func(ctx *LexicalContext)
	CheckASTNode   func(ctx *ASTContext, nodeIdx uint32)
	CheckStmt      func(ctx *StmtContext)
	CheckScript    func(ctx *ScriptContext)
	// RunOnAnalyzeError lets a ResolutionRequired CheckStmt rule run on a
	// statement whose resolution was attempted against a complete catalog
	// but failed, so it can interpret StmtContext.AnalyzeErrors.
	RunOnAnalyzeError bool
}

// AnalyzeError is a GoogleSQL analyzer error for a statement whose referenced
// tables were all present in the catalog, located at a byte offset of
// StmtContext.StmtSQL.
type AnalyzeError struct {
	Offset  int
	Message string
}

// LexicalContext provides document-level lexical inputs to TierLexical rules.
type LexicalContext struct {
	FilePath    string
	Source      string
	Tokens      []syntax.Token
	TriggerMask syntax.TokenTriggerMask
	PrintOpts   *formatter.PrintOptions
	RuleOptsFn  func(code string) bqconfig.RuleOptions
	CurrentCode string
	ReportFn    func(Finding)
}

// Report emits a Finding tagged with the current rule code if unset.
func (c *LexicalContext) Report(f Finding) {
	if c == nil || c.ReportFn == nil {
		return
	}

	if f.Code == "" {
		f.Code = c.CurrentCode
	}

	f.IsOrigSpan = true
	c.ReportFn(f)
}

// RuleOptions returns normalized [lint.rules.*] configuration for code.
func (c *LexicalContext) RuleOptions(code string) bqconfig.RuleOptions {
	if c == nil || c.RuleOptsFn == nil {
		return nil
	}

	return c.RuleOptsFn(code)
}

// ASTContext provides per-statement flat IR inputs to single-pass AST node handlers.
// It intentionally omits FilePath because per-statement findings are cached
// across files by statement SQL and config digest.
type ASTContext struct {
	StmtSQL      string
	FlatAST      *sqlir.FlatAST
	FlatResolved *sqlir.FlatResolved
	PrintOpts    *formatter.PrintOptions
	RuleOptsFn   func(code string) bqconfig.RuleOptions
	// JinjaControlFlow reports that the statement's original source contains
	// a Jinja block tag ({% if %}, {% for %}, ...), so clauses may be appended
	// or removed at render time.
	JinjaControlFlow bool
	// ScriptVars holds the lower-cased names of variables DECLAREd by earlier
	// statements of the script (nil when unknown).
	ScriptVars map[string]struct{}
	// ScriptTempTables holds the temporary tables and, under TempFunctionKey,
	// the temporary functions created by earlier statements of the script
	// (nil when unknown). Reset clears it; set it after Reset.
	ScriptTempTables map[string]struct{}
	currentCode      string
	reportFn         func(Finding)
	decodedMask      astOptBit
	decodedCustom    *astDecodedOpts
}

// NewASTContext constructs an ASTContext bound to a single statement and finding sink.
func NewASTContext(
	stmtSQL string,
	flatAST *sqlir.FlatAST,
	flatResolved *sqlir.FlatResolved,
	printOpts *formatter.PrintOptions,
	ruleOptsFn func(code string) bqconfig.RuleOptions,
	reportFn func(Finding),
) *ASTContext {
	return &ASTContext{
		StmtSQL:      stmtSQL,
		FlatAST:      flatAST,
		FlatResolved: flatResolved,
		PrintOpts:    printOpts,
		RuleOptsFn:   ruleOptsFn,
		reportFn:     reportFn,
	}
}

// Reset reinitializes c for a new statement without allocating a new ASTContext.
func (c *ASTContext) Reset(
	stmtSQL string,
	flatAST *sqlir.FlatAST,
	flatResolved *sqlir.FlatResolved,
	printOpts *formatter.PrintOptions,
	ruleOptsFn func(code string) bqconfig.RuleOptions,
	jinjaControlFlow bool,
	scriptVars map[string]struct{},
	reportFn func(Finding),
) {
	c.StmtSQL = stmtSQL
	c.FlatAST = flatAST
	c.FlatResolved = flatResolved
	c.PrintOpts = printOpts
	c.RuleOptsFn = ruleOptsFn
	c.JinjaControlFlow = jinjaControlFlow
	c.ScriptVars = scriptVars
	c.ScriptTempTables = nil
	c.currentCode = ""
	c.reportFn = reportFn
	c.decodedMask = 0
	if c.decodedCustom != nil && c.decodedCustom.customMask != 0 {
		*c.decodedCustom = astDecodedOpts{}
	}
}

// SetCurrentCode sets the rule code attributed to subsequent Report calls.
func (c *ASTContext) SetCurrentCode(code string) {
	if c != nil {
		c.currentCode = code
	}
}

// Report emits a Finding tagged with the current rule code if unset.
func (c *ASTContext) Report(f Finding) {
	if c == nil || c.reportFn == nil {
		return
	}

	if f.Code == "" {
		f.Code = c.currentCode
	}

	c.reportFn(f)
}

// RuleOptions returns normalized [lint.rules.*] configuration for code.
func (c *ASTContext) RuleOptions(code string) bqconfig.RuleOptions {
	if c == nil || c.RuleOptsFn == nil {
		return nil
	}

	return c.RuleOptsFn(code)
}

type scanTargetEntry struct {
	scans  []sqlir.TableScanInfo
	states map[uint32]*sqlir.ScanFilterState
}

// StmtContext provides statement-level AST and FlatResolved arenas to rules.
// It intentionally omits FilePath because per-statement findings are cached
// across files by statement SQL and config digest.
type StmtContext struct {
	StmtSQL            string
	FlatAST            *sqlir.FlatAST
	Resolved           []*sqlir.FlatResolved
	ScriptTempTables   map[string]struct{}
	ScriptVars         map[string]struct{}
	HasExprPlaceholder bool
	UnresolvedRefs     []catalog.TableRef
	PendingRefs        []catalog.TableRef
	// AnalyzeErrors lists the analyzer errors of a resolution attempt over a
	// complete catalog (errors caused by missing tables or Jinja
	// placeholders are excluded).
	AnalyzeErrors []AnalyzeError
	PrintOpts     *formatter.PrintOptions
	RuleOptsFn    func(code string) bqconfig.RuleOptions
	CurrentCode   string
	ReportFn      func(Finding)
	lastScanFR    *sqlir.FlatResolved
	lastScanEntry scanTargetEntry
	scanCache     map[*sqlir.FlatResolved]scanTargetEntry
}

// ResetScanCache clears per-statement scan target memoization so c may be reused
// across statements without retaining references to previous FlatResolved arenas.
func (c *StmtContext) ResetScanCache() {
	if c == nil {
		return
	}

	c.lastScanFR = nil
	c.lastScanEntry = scanTargetEntry{}
	if len(c.scanCache) > 0 {
		clear(c.scanCache)
	}
}

// Report emits a Finding tagged with the current rule code if unset.
func (c *StmtContext) Report(f Finding) {
	if c == nil || c.ReportFn == nil {
		return
	}

	if f.Code == "" {
		f.Code = c.CurrentCode
	}

	c.ReportFn(f)
}

// RuleOptions returns normalized [lint.rules.*] configuration for code.
func (c *StmtContext) RuleOptions(code string) bqconfig.RuleOptions {
	if c == nil || c.RuleOptsFn == nil {
		return nil
	}

	return c.RuleOptsFn(code)
}

// ScanTargets returns cached sqlir.AnalyzeScanTargets results for fr so
// multiple rules (BQP001-BQP003) share a single evaluation per FlatResolved.
func (c *StmtContext) ScanTargets(fr *sqlir.FlatResolved) ([]sqlir.TableScanInfo, map[uint32]*sqlir.ScanFilterState) {
	if fr == nil {
		return nil, nil
	}

	if c != nil {
		if c.lastScanFR == fr {
			return c.lastScanEntry.scans, c.lastScanEntry.states
		}

		if c.scanCache != nil {
			if cached, ok := c.scanCache[fr]; ok {
				return cached.scans, cached.states
			}
		}
	}

	scans, states := sqlir.AnalyzeScanTargets(fr)
	if c != nil {
		entry := scanTargetEntry{scans: scans, states: states}
		if c.lastScanFR == nil {
			c.lastScanFR = fr
			c.lastScanEntry = entry
		} else {
			if c.scanCache == nil {
				c.scanCache = make(map[*sqlir.FlatResolved]scanTargetEntry, len(c.Resolved))
			}

			c.scanCache[fr] = entry
		}
	}

	return scans, states
}

// ScriptStmt holds prepared IR for a single statement within ScriptContext.
type ScriptStmt struct {
	SQL        string
	ShadowSpan syntax.ByteSpan
	OrigSpan   syntax.ByteSpan
	FlatAST    *sqlir.FlatAST
	Resolved   []*sqlir.FlatResolved
}

// ScriptContext provides script-wide inputs across all statements in a document.
type ScriptContext struct {
	FilePath    string
	Source      string
	Tokens      []syntax.Token
	TriggerMask syntax.TokenTriggerMask
	OffsetMap   *syntax.OffsetMap
	Statements  []ScriptStmt
	PrintOpts   *formatter.PrintOptions
	RuleOptsFn  func(code string) bqconfig.RuleOptions
	CurrentCode string
	ReportFn    func(Finding)
}

// Report emits a Finding tagged with the current rule code if unset.
func (c *ScriptContext) Report(f Finding) {
	if c == nil || c.ReportFn == nil {
		return
	}

	if f.Code == "" {
		f.Code = c.CurrentCode
	}

	c.ReportFn(f)
}

// RuleOptions returns normalized [lint.rules.*] configuration for code.
func (c *ScriptContext) RuleOptions(code string) bqconfig.RuleOptions {
	if c == nil || c.RuleOptsFn == nil {
		return nil
	}

	return c.RuleOptsFn(code)
}

// BuiltinRules returns all implemented rule bindings in canonical registration order.
func BuiltinRules() []RuleBinding {
	out := make([]RuleBinding, 0, 109)
	out = append(out, bqPerfRuleBindings()...)
	out = append(out, bqCorrectnessRuleBindings()...)
	out = append(out, bqMLRuleBindings()...)
	out = append(out, bqGraphRuleBindings()...)
	out = append(out, aliasingRuleBindings()...)
	out = append(out, ambiguousRuleBindings()...)
	out = append(out, conventionRuleBindings()...)
	out = append(out, jinjaRuleBindings()...)
	out = append(out, referencesRuleBindings()...)
	out = append(out, structureRuleBindings()...)
	out = append(out, m3SQLFluffARuleBindings()...)
	out = append(out, m3SQLFluffBRuleBindings()...)
	out = append(out, m3IdiomsRuleBindings()...)
	out = append(out, m3BQPerfRuleBindings()...)
	out = append(out, m3BQCorrectnessRuleBindings()...)
	out = append(out, m4NamingRuleBindings()...)

	return out
}
