package linter

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/formatter"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
	"github.com/paulourio/bqlang/internal/wasm"
	"github.com/paulourio/bqlang/linter/rules"
)

// BranchSyntaxError captures a parse error discovered inside a secondary Jinja2 branch.
type BranchSyntaxError struct {
	OrigOffset int
	Message    string
}

// PreparedBranch is a secondary {% elif %} / {% else %} branch parsed in a
// projection that activates it.
//
// The primary projection blanks every secondary branch, so statement rules
// would never see the SQL inside one. Branch linting runs the AST and
// statement rules over Statements and keeps only findings that lie entirely
// inside the branch body; text shared with the primary projection is already
// linted there. Branch findings are report-only: I2 blocks batch edits in
// secondary branches, so their fixes are dropped. Branch statements are not
// resolved, so ResolutionRequired rules skip them and hybrid rules run in
// their AST form.
type PreparedBranch struct {
	Branch     syntax.BranchSpan
	Projected  syntax.ProjectedSQL
	Statements []PreparedStatement
	// Masked reports that syntax.BranchSplitBudget ran out before this
	// branch was checked on its own, so a syntax error in it may be missing.
	Masked bool
}

// parseBranchesLocked parses every secondary branch with as few projections
// as syntax.ResolveBranches allows and returns the first syntax error inside
// each branch body together with the parsed branches. Once
// syntax.BranchSplitBudget is spent, an error-dense template reports only
// part of its branch errors; the budget's doc explains why the cap stays.
// Callers hold the WASM lock.
func parseBranchesLocked(
	src string,
	tokens []syntax.Token,
	branches []syntax.BranchSpan,
	parserOpts *googlesql.ParserOptions,
	cache *StmtArenaCache,
) ([]BranchSyntaxError, []PreparedBranch) {
	if len(branches) == 0 {
		return nil, nil
	}

	resolved := syntax.ResolveBranches(src, tokens, branches, func(stmtSQL string) (StmtArenaEntry, bool) {
		ps, _, didParse := parseStmtWithCacheLocked(stmtSQL, nil, syntax.StatementSpan{}, parserOpts, cache, false)
		if didParse {
			wasm.MaybeReclaim(len(stmtSQL))
		}
		entry := StmtArenaEntry{
			FlatAST:      ps.FlatAST,
			ParseErr:     ps.ParseErr,
			ParseErrLine: ps.ParseErrLine,
			ParseErrCol:  ps.ParseErrCol,
			ParseErrMsg:  ps.ParseErrMsg,
		}

		return entry, entry.ParseErr == nil
	})

	var errs []BranchSyntaxError
	for _, res := range resolved {
		if brErr, ok := branchSyntaxError(res); ok {
			errs = append(errs, brErr)
		}
	}

	return errs, PrepareBranches(resolved, func(e StmtArenaEntry) StmtArenaEntry { return e })
}

// PrepareBranches converts the result of syntax.ResolveBranches into the
// PreparedInput.Branches a caller passes to CheckPrepared. A caller that has
// already parsed the branches, such as the LSP analysis engine, uses it so
// the linter does not parse them again; entry maps the caller's parse result
// to the statement's flat AST and parse error.
func PrepareBranches[R any](resolved []syntax.BranchResolution[R], entry func(R) StmtArenaEntry) []PreparedBranch {
	prepared := make([]PreparedBranch, 0, len(resolved))
	for _, res := range resolved {
		pb := PreparedBranch{Branch: res.Branch, Projected: *res.Projection, Masked: res.Masked}
		for _, st := range res.Statements {
			pb.Statements = append(pb.Statements, preparedStmtFromEntry(st.SQL, res.Projection.OffsetMap, st.Span, entry(st.Result)))
		}

		prepared = append(prepared, pb)
	}

	return prepared
}

// appendBranchBudgetNotice reports, as one info diagnostic on the first
// such branch, the secondary branches whose syntax errors the split budget
// may have hidden, so an error-dense template does not look fully checked.
func appendBranchBudgetNotice(
	out []Diagnostic,
	input PreparedInput,
	branches []PreparedBranch,
	li *syntax.LineIndex,
) []Diagnostic {
	masked := 0
	first := -1
	for i := range branches {
		if branches[i].Masked {
			if first < 0 {
				first = i
			}
			masked++
		}
	}

	if masked == 0 {
		return out
	}

	os, oe, r := tokenRangeAtOffset(li, input.Tokens, input.Source, branches[first].Branch.TagStart)

	return append(out, Diagnostic{
		Code:     "syntax",
		Severity: bqconfig.SeverityInfo,
		Start:    os,
		End:      oe,
		Range:    toLinterRange(r),
		Message: fmt.Sprintf(
			"%d of %d Jinja branches were checked only in part, so syntax errors in them may be missing: "+
				"this file reached the limit of %d extra parses for narrowing down failing branches",
			masked, len(branches), syntax.BranchSplitBudget),
	})
}

// branchSyntaxError returns the first parse error located inside the branch
// body among the statements the branch was checked in.
func branchSyntaxError(res syntax.BranchResolution[StmtArenaEntry]) (BranchSyntaxError, bool) {
	br := res.Branch
	for _, st := range res.Statements {
		if st.Result.ParseErr == nil {
			continue
		}

		line, col, msg := parseGoogleSQLError(st.Result.ParseErr)
		if line <= 0 || strings.Contains(msg, "__bqpls_expr_") {
			continue
		}

		localOff := syntax.NewLineIndex(st.SQL).ByteOffsetFromGoogleSQL(line, col)
		if origOff, ok := res.Projection.OffsetMap.ShadowByteToOrig(st.Span.Start + localOff); ok &&
			origOff >= br.BodyStart && origOff < br.BodyEnd {
			return BranchSyntaxError{OrigOffset: origOff, Message: msg}, true
		}
	}

	return BranchSyntaxError{}, false
}

// preparedBranches returns input.Branches, parsing the secondary branches of
// input.Projected when the caller (for example the LSP analysis engine)
// supplied only the primary statements.
func (l *Linter) preparedBranches(input PreparedInput) []PreparedBranch {
	if input.Branches != nil || len(input.Projected.Branches) == 0 {
		return input.Branches
	}

	parserOpts, err := l.ensureParserOptions()
	if err != nil {
		return nil
	}

	tokens := input.Tokens
	if tokens == nil {
		tokens = syntax.Scan(input.Source)
	}

	var branches []PreparedBranch
	wasm.WithLock(func() {
		_, branches = parseBranchesLocked(input.Source, tokens, input.Projected.Branches, parserOpts, l.stmtCache)
	})
	wasm.MaybeReclaim(len(input.Source))

	return branches
}

// runBranchRules lints the statements of every secondary Jinja branch and
// appends the report-only findings located inside each branch body.
func (l *Linter) runBranchRules(
	out []Diagnostic,
	input PreparedInput,
	eff effectiveConfig,
	stmtEffs map[int]effectiveConfig,
	dirOverlay *bqconfig.DirectiveOverlay,
	li *syntax.LineIndex,
	noqa *SuppressionIndex,
	printOpts *formatter.PrintOptions,
	ruleOptsFn func(string) bqconfig.RuleOptions,
) []Diagnostic {
	branches := l.preparedBranches(input)
	if len(branches) == 0 {
		return out
	}

	out = appendBranchBudgetNotice(out, input, branches, li)

	c := branchCollector{
		l:          l,
		li:         li,
		noqa:       noqa,
		eff:        eff,
		stmtEffs:   stmtEffs,
		dirOverlay: dirOverlay,
		out:        out,
		seen:       make(map[branchDiagKey]struct{}, len(out)),
	}
	for _, d := range out {
		c.seen[branchDiagKey{d.Code, d.Start, d.End}] = struct{}{}
	}

	runs := branchRuns{l: l, eff: eff, printOpts: printOpts, ruleOptsFn: ruleOptsFn, found: map[branchRunKey][]rules.Finding{}}

	for bi := range branches {
		br := &branches[bi]
		brInput := input
		brInput.Projected = br.Projected
		scriptTempTables, scriptVars := branchScriptContext(input.Statements, branches, br)

		for si := range br.Statements {
			st := &br.Statements[si]
			if st.ParseErr != nil || st.FlatAST == nil {
				continue
			}

			for _, f := range runs.findings(brInput, st, scriptTempTables, scriptVars) {
				c.add(brInput, br, st, f)
			}

			scriptTempTables, _ = updateScriptTempTables(scriptTempTables, st.FlatAST)
			scriptVars = collectDeclaredVars(scriptVars, st.FlatAST)
		}
	}

	return c.out
}

// branchScriptContext collects temporary tables and declared script variables
// visible at the start of br. For a top-level secondary branch, this is the
// primary statements finishing before br.Branch.BlockStart. For a nested
// secondary branch enclosed inside one or more outer secondary branches,
// primary statements are cut off at the outermost enclosing block's BlockStart
// (preventing primary-branch definitions inside outer {% if %} blocks from
// bleeding in) and each enclosing secondary branch contributes statements
// inside its own body before the next inner block's BlockStart.
func branchScriptContext(stmts []PreparedStatement, branches []PreparedBranch, br *PreparedBranch) (temps, vars map[string]struct{}) {
	enclosing := enclosingSecondaryBranches(branches, br)

	primaryCutoff := br.Branch.BlockStart
	if len(enclosing) > 0 {
		primaryCutoff = enclosing[0].Branch.BlockStart
	}

	temps, vars = collectBranchContextRange(temps, vars, stmts, 0, primaryCutoff)

	for ei, enc := range enclosing {
		nextCutoff := br.Branch.BlockStart
		if ei+1 < len(enclosing) {
			nextCutoff = enclosing[ei+1].Branch.BlockStart
		}

		temps, vars = collectBranchContextRange(temps, vars, enc.Statements, enc.Branch.BodyStart, nextCutoff)
	}

	return temps, vars
}

func enclosingSecondaryBranches(branches []PreparedBranch, br *PreparedBranch) []*PreparedBranch {
	var enclosing []*PreparedBranch
	for i := range branches {
		cand := &branches[i]
		if cand != br && cand.Branch.BodyStart <= br.Branch.BlockStart && br.Branch.BlockEnd <= cand.Branch.BodyEnd {
			enclosing = append(enclosing, cand)
		}
	}

	slices.SortFunc(enclosing, func(a, b *PreparedBranch) int {
		return a.Branch.BlockStart - b.Branch.BlockStart
	})

	return enclosing
}

func collectBranchContextRange(
	temps, vars map[string]struct{},
	stmts []PreparedStatement,
	minStart, maxEnd int,
) (map[string]struct{}, map[string]struct{}) {
	for i := range stmts {
		st := &stmts[i]
		if st.ParseErr != nil || st.FlatAST == nil || st.OrigSpan.Start < minStart || st.OrigSpan.End > maxEnd {
			continue
		}

		temps, _ = updateScriptTempTables(temps, st.FlatAST)
		vars = collectDeclaredVars(vars, st.FlatAST)
	}

	return temps, vars
}

// branchCollector gathers the report-only findings of secondary branches,
// once each, skipping those the primary pass already reported.
type branchCollector struct {
	l          *Linter
	li         *syntax.LineIndex
	noqa       *SuppressionIndex
	eff        effectiveConfig
	stmtEffs   map[int]effectiveConfig
	dirOverlay *bqconfig.DirectiveOverlay
	out        []Diagnostic
	seen       map[branchDiagKey]struct{}
}

type branchDiagKey struct {
	code       string
	start, end int
}

// add appends f, a finding on st in brInput's projection, when it lies
// inside br's body and has not been reported yet.
func (c *branchCollector) add(brInput PreparedInput, br *PreparedBranch, st *PreparedStatement, f rules.Finding) {
	os, oe := mapFindingSpan(brInput, st, f.Span, f.IsOrigSpan)
	if os < br.Branch.BodyStart || oe > br.Branch.BodyEnd {
		return
	}

	if _, dup := c.seen[branchDiagKey{f.Code, os, oe}]; dup {
		return
	}

	findingEff := effectiveAtOffset(c.eff, c.stmtEffs, c.dirOverlay, os)
	f.Fixes = nil
	if d, ok := c.l.findingToDiagnostic(brInput, c.li, c.noqa, findingEff, st, f); ok {
		c.seen[branchDiagKey{d.Code, d.Start, d.End}] = struct{}{}
		c.out = append(c.out, d)
	}
}

// branchRuns lints each statement of the secondary branches once.
// Compatible branches share one projection, and with it the parsed
// statements they overlap, so a statement with N such branches would be
// linted N times, each run keeping only the findings inside its own branch
// body. Branches differ only in their projection, so the rules give the
// same findings for the same statement of the same projection; findings
// returns them for every branch that lists the statement, in branch order.
type branchRuns struct {
	l          *Linter
	eff        effectiveConfig
	printOpts  *formatter.PrintOptions
	ruleOptsFn func(string) bqconfig.RuleOptions
	found      map[branchRunKey][]rules.Finding
}

// branchRunKey identifies a statement of one projection together with the
// exact set of script-level temp-table and variable names visible to it.
type branchRunKey struct {
	om      *syntax.OffsetMap
	span    syntax.ByteSpan
	flat    *sqlir.FlatAST
	tempKey string
	varKey  string
}

func branchNameSetKey(m map[string]struct{}) string {
	if len(m) == 0 {
		return ""
	}

	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}

	slices.Sort(names)

	return strings.Join(names, "\x00")
}

// findings returns the findings of the rules on st, a statement of
// brInput.Projected, linting it on its first request.
func (r *branchRuns) findings(
	brInput PreparedInput,
	st *PreparedStatement,
	scriptTempTables, scriptVars map[string]struct{},
) []rules.Finding {
	key := branchRunKey{
		om:      brInput.Projected.OffsetMap,
		span:    st.ShadowSpan,
		flat:    st.FlatAST,
		tempKey: branchNameSetKey(scriptTempTables),
		varKey:  branchNameSetKey(scriptVars),
	}
	if found, done := r.found[key]; done && !r.l.noBranchRunSharing {
		return found
	}

	var found []rules.Finding

	r.l.branchStatementRuns.Add(1)
	r.l.runStatementRules(brInput, r.eff, st, scriptTempTables, scriptVars, r.printOpts, r.ruleOptsFn, func(_ *PreparedStatement, f rules.Finding) {
		found = append(found, f)
	})
	r.found[key] = found

	return found
}
