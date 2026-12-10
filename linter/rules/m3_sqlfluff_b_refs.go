package rules

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/foldkey"
	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// --- Shared source-column helpers ---

// m3bSourceColumns returns the lower-cased column names a FROM source
// exposes, using FlatResolved catalog schemas for base tables and CTE
// references and the explicit SELECT list for derived tables. known is false
// when the column set cannot be determined.
func m3bSourceColumns(a *sqlir.FlatAST, resolved []*sqlir.FlatResolved, src fromSourceInfo) (map[string]struct{}, bool) {
	srcSp := nodeSpan(a, src.nodeID)
	switch src.kind {
	case fromSourceTable:
		if names, ok := m3bResolvedTableColumns(a, resolved, src, srcSp); ok {
			return names, true
		}

		return nil, false
	case fromSourceSubquery:
		qID := a.ChildByKind(src.nodeID, googlesql.ASTNodeKindAstQuery)
		if qID == sqlir.InvalidNode {
			return nil, false
		}

		return m3bQueryOutputNames(a, qID)
	default:
		return nil, false
	}
}

func m3bResolvedTableColumns(
	a *sqlir.FlatAST,
	resolved []*sqlir.FlatResolved,
	src fromSourceInfo,
	srcSp syntax.ByteSpan,
) (map[string]struct{}, bool) {
	for _, fr := range resolved {
		if fr == nil {
			continue
		}

		if names, ok := m3bScanColumnsInSpan(fr, srcSp); ok {
			return names, true
		}

		if names, ok := m3bWithRefColumns(fr, a, src, srcSp); ok {
			return names, true
		}
	}

	return nil, false
}

func m3bScanColumnsInSpan(fr *sqlir.FlatResolved, srcSp syntax.ByteSpan) (map[string]struct{}, bool) {
	for _, sc := range fr.TableScans {
		if sc.Start >= sc.End || int(sc.Start) < srcSp.Start || int(sc.End) > srcSp.End || len(sc.TableColNames) == 0 {
			continue
		}

		out := make(map[string]struct{}, len(sc.TableColNames))
		for _, n := range sc.TableColNames {
			out[strings.ToLower(n)] = struct{}{}
		}

		return out, true
	}

	return nil, false
}

func m3bWithRefColumns(fr *sqlir.FlatResolved, a *sqlir.FlatAST, src fromSourceInfo, srcSp syntax.ByteSpan) (map[string]struct{}, bool) {
	for _, wr := range fr.WithRefs {
		if len(wr.ColIDs) == 0 || !withRefMatchesSource(fr, a, wr, src, srcSp) {
			continue
		}

		out := make(map[string]struct{}, len(wr.ColIDs))
		for _, colID := range wr.ColIDs {
			if idx, ok := fr.ColByID[colID]; ok && int(idx) < len(fr.Columns) {
				out[strings.ToLower(fr.Columns[idx].Name)] = struct{}{}
			}
		}

		return out, true
	}

	return nil, false
}

// m3bQueryOutputNames returns the output column names of a simple SELECT
// query body, or known=false for set operations, pipes, and wildcards.
func m3bQueryOutputNames(a *sqlir.FlatAST, qID uint32) (map[string]struct{}, bool) {
	selID := sqlir.InvalidNode
	for c := a.Nodes[qID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstSelect:
			selID = c
		case googlesql.ASTNodeKindAstWithClause, googlesql.ASTNodeKindAstOrderBy, googlesql.ASTNodeKindAstLimitOffset:
		default:
			return nil, false
		}
	}

	if selID == sqlir.InvalidNode {
		return nil, false
	}

	listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode || selectListHasWildcard(a, listID) {
		return nil, false
	}

	out := make(map[string]struct{})
	for col := a.Nodes[listID].FirstChild; col != sqlir.InvalidNode; col = a.Nodes[col].NextSibling {
		if alias := extractNodeAlias(a, col); alias != "" {
			out[strings.ToLower(alias)] = struct{}{}

			continue
		}

		expr := selectColExprNode(a, col)
		if expr != sqlir.InvalidNode && a.Kind(expr) == googlesql.ASTNodeKindAstPathExpression {
			out[strings.ToLower(pathTail(a.PathParts(expr)))] = struct{}{}
		}
	}

	return out, true
}

// --- RF01: Undefined table qualifier ---

// rf01UnrecognizedPrefix is the GoogleSQL analyzer message for a path whose
// leading name matches no column, table alias, range variable, or variable.
const rf01UnrecognizedPrefix = "Unrecognized name: "

// checkRF01 reports multi-part column references whose qualifier the
// analyzer could not bind (SELECT missing_tbl.col FROM t AS e).
//
// An AST-only check cannot tell a mistyped qualifier from STRUCT field
// access (SELECT payload.user_id FROM events), and a successfully resolved
// statement has no undefined qualifiers. RF01 therefore runs only on a
// resolution attempt that failed over a complete catalog and maps the
// analyzer's "Unrecognized name: X" error to the path expression that starts
// at the error location with X as its first of at least two segments. The
// schema-backed analyzer has already ruled out STRUCT columns, so the rule
// has no STRUCT false positives. It complements the semantic diagnostic with
// a rule code that severity, per-file-ignores, noqa, and SARIF can target.
// The analyzer stops at its first error, so RF01 reports at most one
// qualifier per analyzed statement.
func checkRF01(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil || ctx.FlatAST.Truncated || len(ctx.AnalyzeErrors) == 0 {
		return
	}

	a := ctx.FlatAST
	for _, ae := range ctx.AnalyzeErrors {
		name, ok := rf01UnrecognizedName(ae.Message)
		if !ok {
			continue
		}

		if ident, found := rf01QualifierAt(a, ae.Offset, name); found {
			ctx.Report(Finding{
				Code:    "RF01",
				Span:    nodeSpan(a, ident),
				Message: fmt.Sprintf("qualifier %q does not match any table, alias, or column in scope", a.Text(ident)),
			})
		}
	}
}

// rf01UnrecognizedName extracts X from "Unrecognized name: X[; Did you mean
// Y?] [at l:c]".
func rf01UnrecognizedName(msg string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(msg), rf01UnrecognizedPrefix)
	if !ok {
		return "", false
	}

	if i := strings.IndexAny(rest, "; ["); i >= 0 {
		rest = rest[:i]
	}

	rest = strings.Trim(rest, "`")

	return rest, rest != ""
}

// rf01QualifierAt returns the leading identifier of the multi-part path
// expression starting at off whose first segment is name.
func rf01QualifierAt(a *sqlir.FlatAST, off int, name string) (uint32, bool) {
	for i := range a.Nodes {
		id := uint32(i)
		if int(a.Nodes[id].Start) != off || a.Kind(id) != googlesql.ASTNodeKindAstPathExpression {
			continue
		}

		parts := a.PathParts(id)
		if len(parts) < 2 || !strings.EqualFold(parts[0], name) {
			continue
		}

		if ident := a.ChildByKind(id, googlesql.ASTNodeKindAstIdentifier); ident != sqlir.InvalidNode {
			return ident, true
		}
	}

	return sqlir.InvalidNode, false
}

// --- RF03: Consistent qualification in single-table queries ---

type rf03Ref struct {
	node      uint32
	qualified bool
	name      string
}

type rf03Shadows struct {
	// nonColumn holds names bound to routine parameters, script DECLARE
	// variables, FOR loop variables, or explicit SELECT aliases.
	nonColumn map[string]struct{}
	// implicitSelect holds implicit SELECT output aliases derived from
	// expressions other than the bare table column itself (e.g. info.country,
	// u.info.country, (s).country) which can shadow bare column names in
	// ORDER BY / GROUP BY / HAVING / QUALIFY.
	implicitSelect map[string]struct{}
	// outerAliases holds lower-cased range variable aliases of enclosing
	// scopes visible to selID.
	outerAliases map[string]struct{}
	// hasOuterCorrelated reports that selID sits in a scope that may see
	// correlated outer columns.
	hasOuterCorrelated bool
}

func checkRF03Node(ctx *ASTContext, selID uint32) {
	if ctx == nil || ctx.FlatAST == nil || ctx.FlatAST.Truncated {
		return
	}

	checkRF03Select(ctx, selID, ctx.rf03Policy())
}

func checkRF03Select(ctx *ASTContext, selID uint32, policy string) {
	a := ctx.FlatAST
	fromID := a.ChildByKind(selID, googlesql.ASTNodeKindAstFromClause)
	if fromID == sqlir.InvalidNode || m3bInsideExpressionSubquery(a, selID) {
		return
	}

	sources := collectFromSources(a, fromID)
	if len(sources) != 1 || sources[0].alias == "" || sources[0].kind == fromSourceUnnest ||
		a.ChildByKind(fromID, googlesql.ASTNodeKindAstJoin) != sqlir.InvalidNode {
		return
	}

	src := sources[0]
	shadows := collectRF03Shadows(ctx, a, selID, src.alias)
	refs := collectRF03Refs(a, selID, src.alias, shadows)
	if len(refs) == 0 {
		return
	}

	want := policy
	if policy == "consistent" {
		want = "unqualified"
		if refs[0].qualified {
			want = "qualified"
		}
	}

	var colNames map[string]struct{}
	known := false
	if ctx.FlatResolved != nil {
		colNames, known = m3bSourceColumns(a, []*sqlir.FlatResolved{ctx.FlatResolved}, src)
	}

	for _, r := range refs {
		if r.qualified == (want == "qualified") {
			continue
		}

		if known && !r.qualified {
			if _, isCol := colNames[strings.ToLower(r.name)]; !isCol {
				// Resolution proves the name is a variable, parameter, or alias.
				continue
			}
		}

		reportRF03(ctx, selID, src, r, want, known, shadows)
	}
}

func collectRF03Shadows(ctx *ASTContext, a *sqlir.FlatAST, selID uint32, srcAlias string) rf03Shadows {
	sh := rf03Shadows{
		implicitSelect:     collectRF03ImplicitSelectAliases(a, selID, srcAlias),
		hasOuterCorrelated: mayHaveCorrelatedRefs(a, selID),
	}

	addNonCol := func(name string) {
		if name == "" {
			return
		}

		if sh.nonColumn == nil {
			sh.nonColumn = make(map[string]struct{})
		}

		sh.nonColumn[name] = struct{}{}
	}

	for _, sa := range a.Scope().SelectAliases(selID) {
		addNonCol(sa.LowerAlias)
	}

	for name := range ctx.ScriptVars {
		addNonCol(name)
	}

	for name := range collectEnclosingRoutineAndLoopVars(a, selID) {
		addNonCol(name)
	}

	if sh.hasOuterCorrelated ||
		a.HasKind(googlesql.ASTNodeKindAstUpdateStatement) ||
		a.HasKind(googlesql.ASTNodeKindAstDeleteStatement) ||
		a.HasKind(googlesql.ASTNodeKindAstMergeStatement) {
		collectRF03OuterAliases(a, selID, &sh)
	}

	return sh
}

func collectRF03ImplicitSelectAliases(a *sqlir.FlatAST, selID uint32, srcAlias string) map[string]struct{} {
	listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return nil
	}

	var out map[string]struct{}
	for colID := a.Nodes[listID].FirstChild; colID != sqlir.InvalidNode; colID = a.Nodes[colID].NextSibling {
		if a.Kind(colID) != googlesql.ASTNodeKindAstSelectColumn ||
			a.ChildByKind(colID, googlesql.ASTNodeKindAstAlias) != sqlir.InvalidNode {
			continue
		}

		exprID := selectColExprNode(a, colID)
		if exprID == sqlir.InvalidNode || a.Nodes[exprID].Flags&sqlir.FlagParenthesized != 0 {
			continue
		}

		if name := rf03ImplicitShadowName(a, exprID, srcAlias); name != "" {
			if out == nil {
				out = make(map[string]struct{})
			}

			out[strings.ToLower(name)] = struct{}{}
		}
	}

	return out
}

func rf03ImplicitShadowName(a *sqlir.FlatAST, exprID uint32, srcAlias string) string {
	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstDotIdentifier:
		return dotIdentifierFieldName(a, exprID)
	case googlesql.ASTNodeKindAstPathExpression:
		parts := a.PathParts(exprID)
		if len(parts) > 2 || (len(parts) == 2 && !strings.EqualFold(parts[0], srcAlias)) {
			return pathTail(parts)
		}
	default:
	}

	return ""
}

func collectRF03OuterAliases(a *sqlir.FlatAST, selID uint32, sh *rf03Shadows) {
	addAlias := func(alias string) {
		if alias == "" {
			return
		}

		if sh.outerAliases == nil {
			sh.outerAliases = make(map[string]struct{})
		}

		sh.outerAliases[strings.ToLower(alias)] = struct{}{}
	}
	addSources := func(sources []fromSourceInfo) {
		for _, s := range sources {
			addAlias(effectiveExposedAlias(a, s))
		}
	}

	for cur := a.Nodes[selID].Parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstFromQuery:
			if fID := a.ChildByKind(cur, googlesql.ASTNodeKindAstFromClause); fID != sqlir.InvalidNode {
				addSources(collectFromSources(a, fID))
			}
		case googlesql.ASTNodeKindAstUpdateStatement, googlesql.ASTNodeKindAstDeleteStatement:
			if target, ok := collectDMLTargetSource(a, cur); ok && target.alias != "" {
				addAlias(target.alias)
				sh.hasOuterCorrelated = true
			}
		case googlesql.ASTNodeKindAstMergeStatement:
			if target, ok := collectDMLTargetSource(a, cur); ok && target.alias != "" {
				addAlias(target.alias)
			}

			addSources(collectMergeUsingSources(a, cur))
		default:
		}
	}
}

func rf03RefInAliasableClause(a *sqlir.FlatAST, refNode, selID uint32) bool {
	for cur := a.Nodes[refNode].Parent; cur != sqlir.InvalidNode && cur != selID; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstGroupBy,
			googlesql.ASTNodeKindAstHaving,
			googlesql.ASTNodeKindAstQualify,
			googlesql.ASTNodeKindAstOrderBy:
			return true
		default:
		}
	}

	return false
}

func collectRF03Refs(a *sqlir.FlatAST, selID uint32, alias string, shadows rf03Shadows) []rf03Ref {
	var out []rf03Ref
	for _, ref := range rf03ScopeRefs(a, selID) {
		if outRef, ok := classifyRF03Ref(a, selID, alias, shadows, ref); ok {
			out = append(out, outRef)
		}
	}

	return out
}

func classifyRF03Ref(
	a *sqlir.FlatAST,
	selID uint32,
	alias string,
	shadows rf03Shadows,
	ref sqlir.ColRefEntry,
) (rf03Ref, bool) {
	if a.Kind(ref.Node) != googlesql.ASTNodeKindAstPathExpression || len(ref.Parts) == 0 {
		return rf03Ref{}, false
	}

	head := ref.Parts[0]
	lowerHead := strings.ToLower(head)
	if m3bIsOpaqueName(head) || isBoundByLambdaOrWithInSubtree(a, ref.Node, selID, lowerHead) ||
		hasAncestorKind(a, ref.Node, googlesql.ASTNodeKindAstDotStar, googlesql.ASTNodeKindAstDotStarWithModifiers) {
		return rf03Ref{}, false
	}

	if strings.EqualFold(head, alias) {
		// T.T / T.T.field...: table alias matches a STRUCT column name, so the
		// leading table qualifier is mandatory in GoogleSQL.
		if len(ref.Parts) >= 2 && !strings.EqualFold(ref.Parts[1], alias) && !m3bIsOpaqueName(ref.Parts[1]) {
			return rf03Ref{node: ref.Node, qualified: true, name: ref.Parts[1]}, true
		}

		return rf03Ref{}, false
	}

	if _, shadowed := shadows.nonColumn[lowerHead]; shadowed {
		return rf03Ref{}, false
	}

	if _, shadowed := shadows.implicitSelect[lowerHead]; shadowed && rf03RefInAliasableClause(a, ref.Node, selID) {
		return rf03Ref{}, false
	}

	if _, declared := a.Scope().LookupDeclaredVar(head, ref.Node); declared {
		return rf03Ref{}, false
	}

	return rf03Ref{node: ref.Node, qualified: false, name: head}, true
}

// rf03ScopeRefs returns the column references bound by selID, including the
// enclosing query's ORDER BY when selID is that query's only body.
func rf03ScopeRefs(a *sqlir.FlatAST, selID uint32) []sqlir.ColRefEntry {
	refs := a.Scope().ColumnRefs(selID)
	qID := a.Nodes[selID].Parent
	if qID == sqlir.InvalidNode || a.Kind(qID) != googlesql.ASTNodeKindAstQuery {
		return refs
	}

	orderID := a.ChildByKind(qID, googlesql.ASTNodeKindAstOrderBy)
	if orderID == sqlir.InvalidNode {
		return refs
	}

	out := slices.Clone(refs)
	for _, ref := range a.Scope().ColumnRefs(qID) {
		if a.Contains(orderID, ref.Node) {
			out = append(out, ref)
		}
	}

	return out
}

// m3bIsOpaqueName reports pseudo-columns and Jinja placeholders whose
// qualification style is not the author's choice.
func m3bIsOpaqueName(name string) bool {
	return syntax.IsPseudoColumn(name) || strings.HasPrefix(name, "__bqpls_expr_")
}

func m3bInsideExpressionSubquery(a *sqlir.FlatAST, id uint32) bool {
	return hasAncestorKind(a, id, googlesql.ASTNodeKindAstExpressionSubquery, googlesql.ASTNodeKindAstInExpression,
		googlesql.ASTNodeKindAstQuantifiedComparisonExpression, googlesql.ASTNodeKindAstLambda)
}

func reportRF03(
	ctx *ASTContext,
	selID uint32,
	src fromSourceInfo,
	r rf03Ref,
	want string,
	resolved bool,
	shadows rf03Shadows,
) {
	a := ctx.FlatAST
	app := ApplicabilityUnsafe
	if resolved && !r.qualified {
		app = ApplicabilitySafe
	}

	var (
		edit EditSpec
		msg  string
	)

	if want == "qualified" {
		start := int(a.Nodes[r.node].Start)
		edit = EditSpec{Start: start, End: start, NewText: syntax.QuoteIdentIfNeeded(src.alias) + "."}
		msg = fmt.Sprintf("column %q should be qualified with %q in this single-table query", r.name, src.alias)
	} else {
		second := a.Nodes[a.Nodes[r.node].FirstChild].NextSibling
		if second == sqlir.InvalidNode {
			return
		}

		edit = EditSpec{Start: int(a.Nodes[r.node].Start), End: int(a.Nodes[second].Start), NewText: ""}
		msg = fmt.Sprintf("column %q should not be qualified in this single-table query", r.name)
		app = ApplicabilityUnsafe
		if resolved && rf03UnqualifySafe(a, selID, r, src, shadows) {
			app = ApplicabilitySafe
		}
	}

	ctx.Report(Finding{
		Code:    "RF03",
		Span:    nodeSpan(a, r.node),
		Message: msg,
		Fixes: []FixSpec{{
			Description:   "Make column qualification consistent",
			Applicability: m3bApplicability(a.Tokens, app, []EditSpec{edit}),
			Edits:         []EditSpec{edit},
		}},
	})
}

// rf03UnqualifySafe reports whether dropping the qualifier keeps the reference
// bound to the same column: the bare name must not collide with the table
// alias itself, a SELECT alias (explicit or implicit), routine parameters,
// script/block DECLARE vars, FOR loop vars, outer correlated scopes, or a
// lambda/WITH binding.
func rf03UnqualifySafe(a *sqlir.FlatAST, selID uint32, r rf03Ref, src fromSourceInfo, shadows rf03Shadows) bool {
	lower := strings.ToLower(r.name)
	if strings.EqualFold(r.name, src.alias) || shadows.hasOuterCorrelated {
		return false
	}

	if _, shadowed := shadows.nonColumn[lower]; shadowed {
		return false
	}

	if _, shadowed := shadows.implicitSelect[lower]; shadowed {
		return false
	}

	if _, shadowed := shadows.outerAliases[lower]; shadowed {
		return false
	}

	_, declared := a.Scope().LookupDeclaredVar(r.name, r.node)

	return !declared && !isBoundByLambdaOrWithInSubtree(a, r.node, selID, lower)
}

// --- RF04: Keywords used as identifiers ---

type rf04Policy struct {
	unquoted    string
	quoted      string
	ignoreWords map[string]struct{}
	ignoreRe    *regexp.Regexp
}

func loadRF04Policy(opts bqconfig.RuleOptions) rf04Policy {
	p := rf04Policy{unquoted: "aliases", quoted: "none"}
	if v, ok := opts.String("unquoted_identifiers_policy"); ok && v != "" {
		p.unquoted = strings.ToLower(v)
	}

	if v, ok := opts.String("quoted_identifiers_policy"); ok && v != "" {
		p.quoted = strings.ToLower(v)
	}

	if words, ok := opts.Strings("ignore_words"); ok && len(words) > 0 {
		p.ignoreWords = make(map[string]struct{}, len(words))
		for _, w := range words {
			p.ignoreWords[strings.ToLower(strings.TrimSpace(w))] = struct{}{}
		}
	}

	if pat, ok := opts.String("ignore_words_regex"); ok && pat != "" {
		p.ignoreRe = sfaCompileRegex(pat)
	}

	return p
}

// rf04IdentRole classifies an identifier node: "column_alias", "table_alias",
// "other" (CTE names, column and table names), or "" when not an
// author-chosen name (function names, types, options, labels).
func rf04IdentRole(a *sqlir.FlatAST, colRefPaths map[uint32]struct{}, id uint32) string {
	parent := a.Nodes[id].Parent
	if parent == sqlir.InvalidNode {
		return ""
	}

	switch a.Kind(parent) {
	case googlesql.ASTNodeKindAstAlias:
		gp := a.Nodes[parent].Parent
		if gp != sqlir.InvalidNode && a.Kind(gp) == googlesql.ASTNodeKindAstSelectColumn {
			return "column_alias"
		}

		return "table_alias"
	case googlesql.ASTNodeKindAstAliasedQuery:
		return "other"
	case googlesql.ASTNodeKindAstPathExpression:
		if _, ok := colRefPaths[parent]; ok {
			return "other"
		}

		gp := a.Nodes[parent].Parent
		if gp != sqlir.InvalidNode && a.Kind(gp) == googlesql.ASTNodeKindAstTablePathExpression {
			return "other"
		}

		return ""
	default:
		return ""
	}
}

func rf04PolicyMatches(policy, role string) bool {
	switch policy {
	case "all":
		return true
	case "aliases":
		return role == "column_alias" || role == "table_alias"
	case "column_aliases":
		return role == "column_alias"
	default:
		return false
	}
}

func checkRF04(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	p := loadRF04Policy(ctx.RuleOptions("RF04"))
	colRefPaths := make(map[uint32]struct{})
	for _, ref := range a.Scope().ColumnRefs(sqlir.InvalidNode) {
		colRefPaths[ref.Node] = struct{}{}
	}

	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) != googlesql.ASTNodeKindAstIdentifier {
			continue
		}

		name := identValue(a, id)
		if !syntax.IsKeyword(name) || p.ignored(name) {
			continue
		}

		policy := p.unquoted
		if a.IsQuoted(id) {
			policy = p.quoted
		}

		role := rf04IdentRole(a, colRefPaths, id)
		if role == "" || !rf04PolicyMatches(policy, role) {
			continue
		}

		ctx.Report(Finding{
			Code:    "RF04",
			Span:    nodeSpan(a, id),
			Message: fmt.Sprintf("keyword %q used as an identifier; choose a non-keyword name", name),
		})
	}
}

func (p rf04Policy) ignored(name string) bool {
	if len(p.ignoreWords) > 0 {
		if _, ok := foldkey.Lower(p.ignoreWords, name); ok {
			return true
		}
	}

	return p.ignoreRe != nil && p.ignoreRe.MatchString(name)
}

// --- RF06: Unnecessary backticks ---

type rf06Options struct {
	preserveTablePaths bool
	caseSensitive      bool
	ignoreWords        map[string]struct{}
}

func loadRF06Options(opts bqconfig.RuleOptions) rf06Options {
	o := rf06Options{preserveTablePaths: true}
	if v, ok := opts.Bool("preserve_table_path_backticks"); ok {
		o.preserveTablePaths = v
	}

	if v, ok := opts.Bool("case_sensitive"); ok {
		o.caseSensitive = v
	}

	if words, ok := opts.Strings("ignore_words"); ok && len(words) > 0 {
		o.ignoreWords = make(map[string]struct{}, len(words))
		for _, w := range words {
			o.ignoreWords[strings.ToLower(strings.TrimSpace(w))] = struct{}{}
		}
	}

	return o
}

func checkRF06(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	o := loadRF06Options(ctx.RuleOptions("RF06"))
	colRefPaths := make(map[uint32]struct{})
	for _, ref := range a.Scope().ColumnRefs(sqlir.InvalidNode) {
		colRefPaths[ref.Node] = struct{}{}
	}

	for i := range a.Nodes {
		id := uint32(i)
		if a.Kind(id) != googlesql.ASTNodeKindAstIdentifier || !a.IsQuoted(id) || !rf06Eligible(a, colRefPaths, id, o) {
			continue
		}

		name := identValue(a, id)
		if !rf06Unquotable(name, o) {
			continue
		}

		reportRF06(ctx, id, name)
	}
}

func rf06Eligible(a *sqlir.FlatAST, colRefPaths map[uint32]struct{}, id uint32, o rf06Options) bool {
	parent := a.Nodes[id].Parent
	if parent == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(parent) {
	case googlesql.ASTNodeKindAstAlias:
		return true
	case googlesql.ASTNodeKindAstPathExpression:
		if _, ok := colRefPaths[parent]; ok {
			return true
		}

		if o.preserveTablePaths {
			return false
		}

		gp := a.Nodes[parent].Parent

		return gp != sqlir.InvalidNode && a.Kind(gp) == googlesql.ASTNodeKindAstTablePathExpression &&
			a.ChildByKind(gp, googlesql.ASTNodeKindAstUnnestExpression) == sqlir.InvalidNode
	default:
		return false
	}
}

func rf06Unquotable(name string, o rf06Options) bool {
	if !syntax.IsSimpleIdent(name) || syntax.IsKeyword(name) || syntax.IsNiladicFunction(name) ||
		syntax.IsPseudoColumn(name) || strings.HasPrefix(name, "__") {
		return false
	}

	if len(o.ignoreWords) > 0 {
		if _, ignored := foldkey.Lower(o.ignoreWords, name); ignored {
			return false
		}
	}

	return !o.caseSensitive || strings.ToLower(name) == name
}

func reportRF06(ctx *StmtContext, id uint32, name string) {
	a := ctx.FlatAST
	start, end := int(a.Nodes[id].Start), int(a.Nodes[id].End)
	text := name
	if start > 0 && m3bIsIdentByte(ctx.StmtSQL[start-1]) {
		text = " " + text
	}

	if end < len(ctx.StmtSQL) && m3bIsIdentByte(ctx.StmtSQL[end]) {
		text += " "
	}

	edit := EditSpec{Start: start, End: end, NewText: text}
	ctx.Report(Finding{
		Code:    "RF06",
		Span:    nodeSpan(a, id),
		Message: fmt.Sprintf("unnecessary backticks around identifier %q", name),
		Fixes: []FixSpec{{
			Description:   "Remove unnecessary backticks",
			Applicability: ApplicabilitySafe,
			Cosmetic:      true,
			Edits:         []EditSpec{edit},
		}},
	})
}

// --- RF07: Window clause references a sibling SELECT alias ---

func checkRF07(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil || !ctx.FlatAST.HasKind(googlesql.ASTNodeKindAstWindowSpecification) {
		return
	}

	a := ctx.FlatAST
	for i := range a.Nodes {
		selID := uint32(i)
		if a.Kind(selID) == googlesql.ASTNodeKindAstSelect {
			checkRF07Select(ctx, selID)
		}
	}
}

// rf07SelectAliases maps lower-cased explicit SELECT aliases that rename a
// computed expression (not a same-named column pass-through) to their column.
//
// Transform-in-place aliases (UPPER(country) AS country) are included: an
// unqualified country inside a sibling OVER (...) binds to the raw input
// column, not to the transformed value the reader sees in the SELECT list,
// which changes the partitioning for non-injective transforms. Qualifying
// the reference (u.country) states the intent and silences the finding.
func rf07SelectAliases(a *sqlir.FlatAST, selID uint32, sources []fromSourceInfo) map[string]uint32 {
	out := make(map[string]uint32)
	for _, sa := range a.Scope().SelectAliases(selID) {
		if sa.AliasNode == sqlir.InvalidNode || sa.LowerAlias == "" || sa.ExprNode == sqlir.InvalidNode {
			continue
		}

		if a.Kind(sa.ExprNode) == googlesql.ASTNodeKindAstPathExpression && rf07IsPassThrough(a.PathParts(sa.ExprNode), sa.Alias, sources) {
			continue
		}

		out[sa.LowerAlias] = sa.ColumnNode
	}

	return out
}

func rf07IsPassThrough(parts []string, alias string, sources []fromSourceInfo) bool {
	switch len(parts) {
	case 1:
		return strings.EqualFold(parts[0], alias)
	case 2:
		return strings.EqualFold(parts[1], alias) && slices.ContainsFunc(sources, func(s fromSourceInfo) bool {
			return strings.EqualFold(s.alias, parts[0])
		})
	default:
		return false
	}
}

func checkRF07Select(ctx *StmtContext, selID uint32) {
	a := ctx.FlatAST
	sources := selectFromSources(a, selID)
	aliases := rf07SelectAliases(a, selID, sources)
	if len(aliases) == 0 {
		return
	}

	for _, ref := range a.Scope().ColumnRefs(selID) {
		if len(ref.Parts) != 1 || a.Kind(ref.Node) != googlesql.ASTNodeKindAstPathExpression {
			continue
		}

		lower := strings.ToLower(ref.Parts[0])
		colID, isAlias := aliases[lower]
		if !isAlias || a.Contains(colID, ref.Node) || !rf07InWindowSpec(a, selID, ref.Node) ||
			slices.ContainsFunc(sources, func(s fromSourceInfo) bool { return strings.EqualFold(s.alias, lower) }) ||
			isBoundByLambdaOrWithInSubtree(a, ref.Node, selID, lower) {
			continue
		}

		ctx.Report(Finding{
			Code:    "RF07",
			Span:    nodeSpan(a, ref.Node),
			Message: fmt.Sprintf("window clause references SELECT alias %q, which is not visible there; it binds to an input column or fails (qualify the column to reference the input)", ref.Parts[0]),
		})
	}
}

// rf07InWindowSpec reports whether refNode sits inside an OVER (...) window
// specification belonging to selID's SELECT list or WINDOW clause.
func rf07InWindowSpec(a *sqlir.FlatAST, selID, refNode uint32) bool {
	inSpec := false
	for cur := a.Nodes[refNode].Parent; cur != sqlir.InvalidNode && cur != selID; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstWindowSpecification:
			inSpec = true
		case googlesql.ASTNodeKindAstQualify, googlesql.ASTNodeKindAstOrderBy:
			if a.Nodes[cur].Parent == selID {
				return false
			}
		case googlesql.ASTNodeKindAstSelectList, googlesql.ASTNodeKindAstWindowClause:
			return inSpec && a.Nodes[cur].Parent == selID
		default:
		}
	}

	return false
}
