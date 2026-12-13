package analysis

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/catalog"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/linter"
)

// Diagnostics returns all syntax, semantic, cost, and lint diagnostics for uri.
func (e *Engine) Diagnostics(ctx context.Context, uri string) ([]Diagnostic, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	snap, err := e.Snapshot(uri)
	if err != nil {
		return nil, err
	}

	return snap.Diagnostics(ctx)
}

// Diagnostics returns all syntax, semantic, cost, and lint diagnostics for this snapshot.
func (s *Snapshot) Diagnostics(ctx context.Context) ([]Diagnostic, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !s.valid() {
		return nil, ErrDocumentNotOpen
	}

	return cloneAnalysisDiagnostics(s.snap.Diagnostics), nil
}

func cloneAnalysisDiagnostics(diags []Diagnostic) []Diagnostic {
	if diags == nil {
		return []Diagnostic{}
	}

	out := make([]Diagnostic, len(diags))
	for i, d := range diags {
		out[i] = d
		out[i].Tags = slices.Clone(d.Tags)
		out[i].Fixes = cloneLinterFixes(d.Fixes)
		out[i].NoqaEdit = cloneLinterEdit(d.NoqaEdit)
	}

	return out
}

func (e *Engine) computeDiagnostics(snap *DocumentSnapshot) []Diagnostic {
	if snap == nil {
		return []Diagnostic{}
	}

	if snap.Options != nil && !snap.Options.DiagnosticsEnabled {
		return []Diagnostic{}
	}

	l, err := e.lintEngine()
	if err != nil {
		return []Diagnostic{}
	}

	lintDiags, err := l.CheckPrepared(context.Background(), preparedInputFor(snap))
	if err != nil {
		return []Diagnostic{}
	}

	out := fromLinterDiagnostics(lintDiags)
	out = reconcileDryRunSemanticDiagnostics(out, snap)
	out = appendCostDiagnostics(out, snap)
	if snap.StatementsTruncated {
		out = append(out, Diagnostic{
			Range:    snap.LineIndex.RangeAt(snap.TruncatedSpan.Start, snap.TruncatedSpan.End),
			Severity: SeverityWarning,
			Code:     DiagCodeStatementLimit,
			Source:   "bqpls",
			Message: fmt.Sprintf(
				"statement analysis truncated at limit of %d statements; remaining statements were not analyzed",
				e.maxParsedStatements(),
			),
		})
	}
	sortDiagnostics(out)

	return out
}

// lintEngine returns the engine's shared Linter, or a fresh one for a zero Engine.
func (e *Engine) lintEngine() (*linter.Linter, error) {
	if e != nil && e.linter != nil {
		return e.linter, nil
	}

	return linter.New()
}

// preparedInputFor projects the snapshot's already-parsed IR into linter input
// so CheckPrepared and FixPrepared reuse it instead of parsing again.
func preparedInputFor(snap *DocumentSnapshot) linter.PreparedInput {
	filename := snap.FilePath
	if filename == "" {
		filename = uriToFSPath(snap.URI)
	}

	clientLSP, clientLSPDef := preparedClientLSP(snap)

	var resolveMode bqconfig.ResolveMode
	if snap.Store != nil {
		resolveMode = bqconfig.ResolveModeTrue
	}

	return linter.PreparedInput{
		Filename:          filename,
		Source:            snap.Text,
		LineIndex:         snap.LineIndex,
		Tokens:            snap.Tokens,
		TriggerMask:       snap.TriggerMask,
		Projected:         snap.Projected,
		Statements:        buildPreparedStatements(snap.Statements),
		Branches:          snap.lintBranches,
		BranchErrors:      buildBranchSyntaxErrors(snap.Branches),
		Config:            resolvedPreparedConfig(snap),
		ClientLint:        snap.ClientLint,
		ClientLintDefined: snap.ClientLintDefined,
		ClientLSP:         clientLSP,
		ClientLSPDefined:  clientLSPDef,
		Store:             snap.Store,
		ResolveMode:       resolveMode,
	}
}

func buildPreparedStatements(stmts []*AnalyzedStatement) []linter.PreparedStatement {
	if len(stmts) == 0 {
		return nil
	}

	out := make([]linter.PreparedStatement, len(stmts))
	for i, st := range stmts {
		out[i] = linter.PreparedStatement{
			ShadowSpan:         st.ShadowSpan,
			OrigSpan:           st.OrigSpan,
			SQL:                st.SQL,
			ParseErr:           st.ParseErr,
			ParseErrLine:       st.ParseErrLine,
			ParseErrCol:        st.ParseErrCol,
			ParseErrMsg:        st.ParseErrMsg,
			AnalyzeErr:         st.AnalyzeErr,
			AnalyzeErrLine:     st.AnalyzeErrLine,
			AnalyzeErrCol:      st.AnalyzeErrCol,
			AnalyzeErrMsg:      st.AnalyzeErrMsg,
			InnerAnalyzeErrs:   st.InnerResults,
			FlatAST:            st.FlatAST,
			Resolved:           st.FlatResolved,
			HasExprPlaceholder: st.HasExprPlaceholder,
			UnresolvedRefs:     st.UnresolvedRefs,
			PendingRefs:        st.PendingRefs,
		}
	}

	return out
}

func buildBranchSyntaxErrors(branches []BranchAnalysis) []linter.BranchSyntaxError {
	var out []linter.BranchSyntaxError
	for _, br := range branches {
		if br.HasParseErr {
			out = append(out, linter.BranchSyntaxError{
				OrigOffset: br.ParseErrOrig,
				Message:    br.ParseErrMsg,
			})
		}
	}

	return out
}

func resolvedPreparedConfig(snap *DocumentSnapshot) *bqconfig.LoadedConfig {
	if snap.preparedConfig != nil {
		return snap.preparedConfig
	}

	if snap.LoadedConfig != nil {
		return snap.LoadedConfig
	}

	var lspDef bqconfig.LSPDefinedFields
	if snap.HasExplicitOptions {
		lspDef = inferredLSPDefinedFields(snap.Options)
	}

	return &bqconfig.LoadedConfig{
		PrintOptions: snap.PrintOptions,
		LSP:          snap.Options,
		LSPDefined:   lspDef,
		Lint:         bqconfig.DefaultLintOptions(),
	}
}

func preparedClientLSP(snap *DocumentSnapshot) (*bqconfig.LSPOptions, bqconfig.LSPDefinedFields) {
	if snap == nil {
		return nil, bqconfig.LSPDefinedFields{}
	}

	if snap.preparedConfig != nil || snap.preparedClientLSP != nil {
		return snap.preparedClientLSP, snap.preparedClientLSPDef
	}

	if (snap.HasExplicitOptions && snap.LoadedConfig == nil) || snap.DefaultOptions == nil {
		return snap.ClientLSP, snap.ClientLSPDefined
	}

	effLSP := bqconfig.MergeLSPOptionsOver(
		snap.DefaultOptions,
		snap.ClientLSP,
		snap.ClientLSPDefined,
		nil,
		bqconfig.LSPDefinedFields{},
	)
	effDef := snap.ClientLSPDefined
	if snap.DefaultOptions.RequirePartitionFilterSeverity.IsValid() {
		effDef.RequirePartitionFilterSeverity = true
	}
	if snap.DefaultOptions.MissingPartitionFilterSeverity.IsValid() {
		effDef.MissingPartitionFilterSeverity = true
	}
	if snap.DefaultOptions.ClusteringFilterSeverity.IsValid() {
		effDef.ClusteringFilterSeverity = true
	}

	return effLSP, effDef
}

func inferredLSPDefinedFields(opts *bqconfig.LSPOptions) bqconfig.LSPDefinedFields {
	if opts == nil {
		return bqconfig.LSPDefinedFields{}
	}

	return bqconfig.LSPDefinedFields{
		RequirePartitionFilterSeverity: opts.RequirePartitionFilterSeverity.IsValid(),
		MissingPartitionFilterSeverity: opts.MissingPartitionFilterSeverity.IsValid(),
		ClusteringFilterSeverity:       opts.ClusteringFilterSeverity.IsValid(),
	}
}

func fromLinterDiagnostics(diags []linter.Diagnostic) []Diagnostic {
	out := make([]Diagnostic, 0, len(diags))
	for _, ld := range diags {
		sev, ok := mapConfigSeverity(ld.Severity)
		if !ok {
			continue
		}

		out = append(out, Diagnostic{
			Range: syntax.Range{
				Start: syntax.Position{Line: ld.Range.Start.Line, Character: ld.Range.Start.Character},
				End:   syntax.Position{Line: ld.Range.End.Line, Character: ld.Range.End.Character},
			},
			Severity: sev,
			Code:     ld.Code,
			Slug:     ld.Slug,
			Source:   "bqpls",
			Message:  ld.Message,
			Tags:     slices.Clone(ld.RuleTags),
			DocURL:   ld.DocURL,
			Fixes:    cloneLinterFixes(ld.Fixes),
			NoqaEdit: cloneLinterEdit(ld.NoqaEdit),
		})
	}

	return out
}

func cloneLinterFixes(fixes []linter.Fix) []linter.Fix {
	if len(fixes) == 0 {
		return nil
	}

	out := make([]linter.Fix, len(fixes))
	for i, fx := range fixes {
		out[i] = fx
		out[i].Edits = slices.Clone(fx.Edits)
	}

	return out
}

func cloneLinterEdit(ed *linter.Edit) *linter.Edit {
	if ed == nil {
		return nil
	}

	cp := *ed

	return &cp
}

func uriToFSPath(rawURI string) string {
	if rawURI == "" {
		return ""
	}

	u, err := url.Parse(rawURI)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return ""
	}

	p := u.Path
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		p = "//" + u.Host + p
	}

	if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}

	return filepath.FromSlash(p)
}

func shouldSuppressAnalyzeErr(st *AnalyzedStatement) bool {
	return shouldSuppressRefs(st.HasExprPlaceholder, st.AnalyzeErrMsg, st.PendingRefs, st.UnresolvedRefs)
}

func shouldSuppressInnerErr(ir InnerAnalyzeResult) bool {
	return shouldSuppressRefs(ir.HasExprPlaceholder, ir.Message, ir.PendingRefs, ir.UnresolvedRefs)
}

func shouldSuppressRefs(
	hasPlaceholder bool,
	errMsg string,
	pendingRefs []catalog.TableRef,
	unresolvedRefs []catalog.TableRef,
) bool {
	if hasPlaceholder || strings.Contains(errMsg, "__bqpls_expr_") {
		return true
	}

	// Suppress semantic errors caused by missing table metadata (whether pending
	// an async BigQuery fetch, offline, or unconfigured in schema_dirs) so valid
	// queries against uncached external tables are not flagged as errors.
	return len(pendingRefs) > 0 || len(unresolvedRefs) > 0
}

func buildSyntaxOrSemanticDiag(
	snap *DocumentSnapshot,
	st *AnalyzedStatement,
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
		mapped, ok := snap.Projected.OffsetMap.ShadowByteToOrig(st.ShadowSpan.Start + localOff)
		if !ok {
			return Diagnostic{}, false
		}
		origOff = mapped
	}

	r := tokenRangeAtOffset(snap.LineIndex, snap.Tokens, snap.Text, origOff)

	return Diagnostic{
		Range:    r,
		Severity: SeverityError,
		Source:   "bqpls",
		Code:     code,
		Message:  errMsg,
	}, true
}

func tokenRangeAtOffset(li *syntax.LineIndex, tokens []syntax.Token, text string, off int) syntax.Range {
	if off < 0 {
		off = 0
	}

	if off > len(text) {
		off = len(text)
	}

	if tok, _, ok := syntax.TokenAt(tokens, off); ok && !tok.IsTrivia() && int(tok.End) > int(tok.Start) {
		return li.RangeAt(int(tok.Start), int(tok.End))
	}

	if tok, _, ok := syntax.TokenBefore(tokens, off); ok && !tok.IsTrivia() && int(tok.End) > int(tok.Start) {
		return li.RangeAt(int(tok.Start), int(tok.End))
	}

	end := min(off+1, len(text))

	return li.RangeAt(off, end)
}

func mapConfigSeverity(sev bqconfig.Severity) (DiagnosticSeverity, bool) {
	switch sev {
	case bqconfig.SeverityError:
		return SeverityError, true
	case bqconfig.SeverityWarning, "":
		return SeverityWarning, true
	case bqconfig.SeverityInfo:
		return SeverityInformation, true
	case bqconfig.SeverityHint:
		return SeverityHint, true
	case bqconfig.SeverityOff:
		return 0, false
	default:
		return SeverityWarning, true
	}
}

func sortDiagnostics(diags []Diagnostic) {
	sort.SliceStable(diags, func(i, j int) bool {
		a, b := diags[i], diags[j]
		if a.Range.Start.Line != b.Range.Start.Line {
			return a.Range.Start.Line < b.Range.Start.Line
		}

		if a.Range.Start.Character != b.Range.Start.Character {
			return a.Range.Start.Character < b.Range.Start.Character
		}

		if a.Range.End.Line != b.Range.End.Line {
			return a.Range.End.Line < b.Range.End.Line
		}

		if a.Range.End.Character != b.Range.End.Character {
			return a.Range.End.Character < b.Range.End.Character
		}

		if a.Code != b.Code {
			return a.Code < b.Code
		}

		return a.Message < b.Message
	})
}

// reconcileDryRunSemanticDiagnostics reconciles local GoogleSQL "semantic"
// diagnostics with authoritative BigQuery dry-run outcomes already cached in
// snap.Store when BigQueryAPIEnabled is active:
//   - A successful dry-run (or a partition-filter-only rejection, which runs
//     after BigQuery's semantic check and is owned by BQP001) vetoes local
//     "semantic" diagnostics on that statement or script.
//   - A BigQuery HTTP 400 dry-run rejection replaces local "semantic"
//     diagnostics on that statement or script with BigQuery's exact message
//     and mapped token range.
//   - Auth, network, or pending dry-runs leave local diagnostics untouched.
func reconcileDryRunSemanticDiagnostics(diags []Diagnostic, snap *DocumentSnapshot) []Diagnostic {
	if snap == nil || snap.Store == nil || snap.Options == nil || !snap.Options.BigQueryAPIEnabled || len(snap.Statements) == 0 {
		return diags
	}

	project := snap.Store.EffectiveBillingProject()
	if project == "" {
		return diags
	}

	dataset := snap.Store.DefaultDataset()
	if isScriptDocument(snap) {
		return reconcileWholeScriptDryRunSemantic(diags, snap, project, dataset)
	}

	return reconcilePerStmtDryRunSemantic(diags, snap, project, dataset)
}

func reconcileWholeScriptDryRunSemantic(
	diags []Diagnostic,
	snap *DocumentSnapshot,
	project, dataset string,
) []Diagnostic {
	scriptSQL, ok := wholeScriptDryRunSQL(snap)
	if !ok {
		return diags
	}

	lu := snap.Store.LookupDryRun(project, dataset, scriptSQL)
	veto, errMsg := classifyDryRunSemanticOutcome(lu)
	if !veto {
		return diags
	}

	out := filterSemanticInSpans(diags, snap.LineIndex, nil, true)
	if errMsg != "" {
		leadTrim := max(strings.Index(snap.Projected.SQL, scriptSQL), 0)
		fallbackOrig := snap.Statements[0].OrigSpan.Start
		out = append(out, buildDryRunSemanticDiag(snap, scriptSQL, leadTrim, fallbackOrig, errMsg))
	}

	return out
}

func reconcilePerStmtDryRunSemantic(
	diags []Diagnostic,
	snap *DocumentSnapshot,
	project, dataset string,
) []Diagnostic {
	var (
		vetoedSpans []syntax.ByteSpan
		added       []Diagnostic
	)

	for _, st := range snap.Statements {
		if st.ParseErr != nil || st.HasExprPlaceholder || strings.Contains(st.SQL, "__bqpls_expr_") {
			continue
		}

		trimmed := strings.TrimSpace(st.SQL)
		if trimmed == "" {
			continue
		}

		lu := snap.Store.LookupDryRun(project, dataset, trimmed)
		veto, errMsg := classifyDryRunSemanticOutcome(lu)
		if !veto {
			continue
		}

		vetoedSpans = append(vetoedSpans, st.OrigSpan)
		if errMsg != "" {
			leadTrim := max(strings.Index(st.SQL, trimmed), 0)
			added = append(added, buildDryRunSemanticDiag(snap, trimmed, st.ShadowSpan.Start+leadTrim, st.OrigSpan.Start, errMsg))
		}
	}

	if len(vetoedSpans) == 0 {
		return diags
	}

	out := filterSemanticInSpans(diags, snap.LineIndex, vetoedSpans, false)

	return append(out, added...)
}

// classifyDryRunSemanticOutcome interprets a cached DryRunLookup:
//   - veto=true, errMsg="" means BigQuery confirmed semantic validity (200 OK
//     or partition-elimination-only rejection handled by BQP001).
//   - veto=true, errMsg!= "" means BigQuery rejected the SQL with an
//     authoritative error that should replace local "semantic" diagnostics.
//   - veto=false means no authoritative outcome is available yet.
func classifyDryRunSemanticOutcome(lu catalog.DryRunLookup) (veto bool, errMsg string) {
	if lu.Result != nil {
		return true, ""
	}

	if lu.Error == nil || !lu.Error.Rejected || lu.Error.AuthError {
		return false, ""
	}

	msg := strings.TrimSpace(lu.Error.Message)
	if msg == "" {
		return false, ""
	}

	if _, isPart := catalog.ParseRequiredPartitionFilterError(msg); isPart {
		return true, ""
	}

	firstLine, _, _ := strings.Cut(msg, "\n")

	return true, strings.TrimSpace(firstLine)
}

func filterSemanticInSpans(
	diags []Diagnostic,
	li *syntax.LineIndex,
	spans []syntax.ByteSpan,
	dropAllSemantic bool,
) []Diagnostic {
	out := make([]Diagnostic, 0, len(diags))
	for _, d := range diags {
		if d.Code != DiagCodeSemantic {
			out = append(out, d)

			continue
		}

		if dropAllSemantic {
			continue
		}

		if li != nil && offsetInAnySpan(li.ByteOffset(d.Range.Start), spans) {
			continue
		}

		out = append(out, d)
	}

	return out
}

func offsetInAnySpan(off int, spans []syntax.ByteSpan) bool {
	for _, sp := range spans {
		if off >= sp.Start && off <= sp.End {
			return true
		}
	}

	return false
}

func buildDryRunSemanticDiag(
	snap *DocumentSnapshot,
	trimmedSQL string,
	shadowBase int,
	fallbackOrig int,
	msg string,
) Diagnostic {
	origOff := fallbackOrig
	if line, col := syntax.ParseBigQueryErrorLocation(msg); line > 0 {
		localOff := syntax.NewLineIndex(trimmedSQL).ByteOffsetFromGoogleSQL(line, col)
		shadowOff := shadowBase + localOff
		if snap.Projected.OffsetMap != nil {
			if mapped, ok := snap.Projected.OffsetMap.ShadowByteToOrig(shadowOff); ok {
				origOff = mapped
			}
		} else {
			origOff = shadowOff
		}
	}

	r := dryRunTokenRange(snap, origOff)

	return Diagnostic{
		Range:    r,
		Severity: SeverityError,
		Code:     DiagCodeSemantic,
		Source:   "bqpls",
		Message:  msg,
	}
}

func dryRunTokenRange(snap *DocumentSnapshot, off int) syntax.Range {
	if snap == nil || snap.LineIndex == nil {
		return syntax.Range{}
	}

	n := len(snap.Text)
	off = max(0, min(off, n))

	if tok, _, ok := syntax.TokenAt(snap.Tokens, off); ok && !tok.IsTrivia() && int(tok.End) > int(tok.Start) {
		return snap.LineIndex.RangeAt(int(tok.Start), int(tok.End))
	}

	if tok, _, ok := syntax.TokenBefore(snap.Tokens, off); ok && !tok.IsTrivia() && int(tok.End) > int(tok.Start) {
		return snap.LineIndex.RangeAt(int(tok.Start), int(tok.End))
	}

	end := min(off+1, n)

	return snap.LineIndex.RangeAt(off, end)
}

func walkASTNodes(root googlesql.ASTNode, fn func(googlesql.ASTNode) bool) {
	if isNilNode(root) {
		return
	}

	if !fn(root) {
		return
	}

	num := astNumChildren(root)
	for i := range num {
		walkASTNodes(astChild(root, i), fn)
	}
}
