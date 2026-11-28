package rules

import (
	"fmt"
	"maps"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
)

// --- AM04: wildcard projections with an unknown output column count ---

// sfaCTEScope maps lowercased CTE names visible at a query to whether their
// output column count is statically known, plus statement-wide settings.
type sfaCTEScope struct {
	known map[string]bool
	env   *sfaStarEnv
}

// sfaStarEnv carries AM04 options and script context shared by a statement.
type sfaStarEnv struct {
	allowCTEAndTemp bool
	scriptTemps     map[string]struct{}
}

func checkAM04(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	var fr *sqlir.FlatResolved
	if len(ctx.Resolved) == 1 {
		fr = ctx.Resolved[0]
	}

	env := &sfaStarEnv{scriptTemps: ctx.ScriptTempTables}
	env.allowCTEAndTemp, _ = ctx.RuleOptions("AM04").Bool("allow_cte_and_temp_star")
	root := sfaCTEScope{env: env}

	for i := range a.Nodes {
		stmtID := uint32(i)
		if !sfaIsAM04Statement(a.Kind(stmtID)) {
			continue
		}

		q := a.ChildByKind(stmtID, googlesql.ASTNodeKindAstQuery)
		if q == sqlir.InvalidNode {
			continue
		}

		for _, star := range sfaQueryUnknownStars(a, q, root) {
			var (
				fixes []FixSpec
				n     int
			)
			if stmtID == 0 && a.Kind(stmtID) == googlesql.ASTNodeKindAstQueryStatement {
				fixes, n = sfaWildcardExpansionFix(a, fr, q, star)
			}

			ctx.Report(Finding{
				Code:    "AM04",
				Span:    nodeSpan(a, star),
				Message: am04Message(n),
				Fixes:   fixes,
			})
		}
	}
}

// am04Message describes a wildcard over a source the query text does not fix.
// Resolution can count its columns (n > 0) in the current catalog, but the
// finding stays: the output still changes whenever that schema does, which
// is the hazard AM04 reports, and the expansion quick fix needs the finding.
func am04Message(n int) string {
	if n == 0 {
		return "wildcard expands to an unknown number of columns; list the output columns explicitly"
	}

	return fmt.Sprintf("wildcard expands to the %d columns of the current catalog schema and changes with it; "+
		"list the output columns explicitly", n)
}

func sfaIsAM04Statement(k googlesql.ASTNodeKind) bool {
	switch k {
	case googlesql.ASTNodeKindAstQueryStatement,
		googlesql.ASTNodeKindAstCreateTableStatement,
		googlesql.ASTNodeKindAstCreateViewStatement,
		googlesql.ASTNodeKindAstCreateMaterializedViewStatement,
		googlesql.ASTNodeKindAstInsertStatement:
		return true
	default:
		return false
	}
}

// sfaQueryUnknownStars returns the wildcard nodes in the final projection of
// query q whose expansion depends on a catalog table or other source whose
// column count the query text does not fix.
func sfaQueryUnknownStars(a *sqlir.FlatAST, q uint32, outer sfaCTEScope) []uint32 {
	scope := outer
	if with := a.ChildByKind(q, googlesql.ASTNodeKindAstWithClause); with != sqlir.InvalidNode {
		scope = sfaWithClauseScope(a, with, outer)
	}

	var (
		pending []uint32
		known   = true
		started bool
	)

	for c := a.Nodes[q].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		k := a.Kind(c)
		if !started {
			switch k {
			case googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstSetOperation, googlesql.ASTNodeKindAstQuery:
				pending = sfaExprUnknownStars(a, c, scope)
				known = len(pending) == 0
				started = true
			case googlesql.ASTNodeKindAstFromQuery:
				from := a.ChildByKind(c, googlesql.ASTNodeKindAstFromClause)
				known = from != sqlir.InvalidNode && sfaFromClauseKnown(a, from, scope)
				started = true
			default:
			}

			continue
		}

		pending, known = sfaStepPipeKnown(a, c, scope, pending, known)
	}

	return pending
}

func sfaStepPipeKnown(a *sqlir.FlatAST, stage uint32, scope sfaCTEScope, pending []uint32, known bool) ([]uint32, bool) {
	switch a.Kind(stage) {
	case googlesql.ASTNodeKindAstPipeSelect:
		sel := a.ChildByKind(stage, googlesql.ASTNodeKindAstSelect)
		if sel == sqlir.InvalidNode {
			return pending, known
		}

		stars := sfaSelectWildcards(a, sel)
		if len(stars) == 0 {
			return nil, true
		}

		if known {
			return nil, true
		}

		return stars, false
	case googlesql.ASTNodeKindAstPipeAggregate:
		return nil, true
	case googlesql.ASTNodeKindAstPipeJoin:
		join := a.ChildByKind(stage, googlesql.ASTNodeKindAstJoin)
		if join == sqlir.InvalidNode {
			return pending, false
		}

		for c := a.Nodes[join].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			switch a.Kind(c) {
			case googlesql.ASTNodeKindAstPipeJoinLhsPlaceholder, googlesql.ASTNodeKindAstLocation,
				googlesql.ASTNodeKindAstHint, googlesql.ASTNodeKindAstOnClause, googlesql.ASTNodeKindAstUsingClause:
				continue
			default:
				known = known && sfaSourceKnown(a, c, scope)
			}
		}

		return pending, known
	case googlesql.ASTNodeKindAstPipeCall,
		googlesql.ASTNodeKindAstPipePivot,
		googlesql.ASTNodeKindAstPipeUnpivot,
		googlesql.ASTNodeKindAstPipeMatchRecognize:
		return pending, false
	default:
		return pending, known
	}
}

func sfaWithClauseScope(a *sqlir.FlatAST, with uint32, outer sfaCTEScope) sfaCTEScope {
	scope := sfaCTEScope{known: make(map[string]bool, len(outer.known)+4), env: outer.env}
	maps.Copy(scope.known, outer.known)

	recursive := a.Nodes[with].Flags&sqlir.FlagRecursive != 0
	end := a.Nodes[with].SubtreeEnd
	for i := with + 1; i < end; {
		if a.Kind(i) != googlesql.ASTNodeKindAstAliasedQuery {
			i++

			continue
		}

		name := ""
		if id := a.ChildByKind(i, googlesql.ASTNodeKindAstIdentifier); id != sqlir.InvalidNode {
			name = strings.ToLower(identValue(a, id))
		}

		if body := a.ChildByKind(i, googlesql.ASTNodeKindAstQuery); body != sqlir.InvalidNode && name != "" {
			if recursive {
				scope.known[name] = true
			}

			scope.known[name] = len(sfaQueryUnknownStars(a, body, scope)) == 0
		}

		i = a.Nodes[i].SubtreeEnd
	}

	return scope
}

func sfaExprUnknownStars(a *sqlir.FlatAST, id uint32, scope sfaCTEScope) []uint32 {
	switch a.Kind(id) {
	case googlesql.ASTNodeKindAstSelect:
		return sfaSelectUnknownStars(a, id, scope)
	case googlesql.ASTNodeKindAstQuery:
		return sfaQueryUnknownStars(a, id, scope)
	case googlesql.ASTNodeKindAstSetOperation:
		var out []uint32
		for _, in := range sfaSetOpInputs(a, id) {
			out = append(out, sfaExprUnknownStars(a, in, scope)...)
		}

		return out
	default:
		return nil
	}
}

// sfaSelectWildcards returns the wildcard expression nodes of sel's select list.
func sfaSelectWildcards(a *sqlir.FlatAST, sel uint32) []uint32 {
	listID := a.ChildByKind(sel, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return nil
	}

	var out []uint32
	for c := a.Nodes[listID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstSelectColumn {
			continue
		}

		if e := selectColExprNode(a, c); e != sqlir.InvalidNode && sfaIsWildcardKind(a.Kind(e)) {
			out = append(out, e)
		}
	}

	return out
}

func sfaSelectUnknownStars(a *sqlir.FlatAST, sel uint32, scope sfaCTEScope) []uint32 {
	stars := sfaSelectWildcards(a, sel)
	if len(stars) == 0 {
		return nil
	}

	from := a.ChildByKind(sel, googlesql.ASTNodeKindAstFromClause)
	var out []uint32
	for _, s := range stars {
		switch a.Kind(s) {
		case googlesql.ASTNodeKindAstStar, googlesql.ASTNodeKindAstStarWithModifiers:
			if from == sqlir.InvalidNode || !sfaFromClauseKnown(a, from, scope) {
				out = append(out, s)
			}
		default:
			if !sfaDotStarKnown(a, s, from, scope) {
				out = append(out, s)
			}
		}
	}

	return out
}

// sfaDotStarKnown reports whether alias.* expands a FROM source whose column
// count is known; struct-field expansion is always unknown.
func sfaDotStarKnown(a *sqlir.FlatAST, star, from uint32, scope sfaCTEScope) bool {
	if from == sqlir.InvalidNode {
		return false
	}

	path := a.ChildByKind(star, googlesql.ASTNodeKindAstPathExpression)
	parts := a.PathParts(path)
	if len(parts) != 1 {
		return false
	}

	src, ok := sfaFindFromSource(a, a.Nodes[from].FirstChild, parts[0])
	if !ok {
		return false
	}

	return sfaSourceKnown(a, src, scope)
}

// sfaFindFromSource finds the source node exposing alias inside a FROM item tree.
func sfaFindFromSource(a *sqlir.FlatAST, item uint32, alias string) (uint32, bool) {
	if item == sqlir.InvalidNode {
		return 0, false
	}

	switch a.Kind(item) {
	case googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin:
		for c := a.Nodes[item].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
			if src, ok := sfaFindFromSource(a, c, alias); ok {
				return src, true
			}
		}

		return 0, false
	case googlesql.ASTNodeKindAstTablePathExpression,
		googlesql.ASTNodeKindAstTableSubquery,
		googlesql.ASTNodeKindAstTvf,
		googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
		googlesql.ASTNodeKindAstGraphTableQuery:
		name := extractNodeAlias(a, item)
		if name == "" && a.Kind(item) == googlesql.ASTNodeKindAstTablePathExpression {
			name = pathTail(a.PathParts(a.ChildByKind(item, googlesql.ASTNodeKindAstPathExpression)))
		}

		return item, strings.EqualFold(name, alias)
	default:
		return 0, false
	}
}

func sfaFromClauseKnown(a *sqlir.FlatAST, from uint32, scope sfaCTEScope) bool {
	for c := a.Nodes[from].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if !sfaSourceKnown(a, c, scope) {
			return false
		}
	}

	return true
}

// sfaSourceKnown reports whether the FROM item src exposes a statically known
// number of columns: CTEs and subqueries without unknown wildcards, UNNEST,
// and GRAPH_TABLE qualify; catalog tables, TVFs, and PIVOT/UNPIVOT do not.
func sfaSourceKnown(a *sqlir.FlatAST, src uint32, scope sfaCTEScope) bool {
	switch a.Kind(src) {
	case googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin:
		return sfaJoinInputsKnown(a, src, scope)
	case googlesql.ASTNodeKindAstTablePathExpression:
		return !sfaHasPostfixTableOperator(a, src) && sfaTablePathKnown(a, src, scope)
	case googlesql.ASTNodeKindAstTableSubquery:
		q := a.ChildByKind(src, googlesql.ASTNodeKindAstQuery)

		return !sfaHasPostfixTableOperator(a, src) && q != sqlir.InvalidNode &&
			len(sfaQueryUnknownStars(a, q, scope)) == 0
	case googlesql.ASTNodeKindAstUnnestExpression,
		googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
		googlesql.ASTNodeKindAstGraphTableQuery:
		return true
	default:
		return false
	}
}

func sfaJoinInputsKnown(a *sqlir.FlatAST, join uint32, scope sfaCTEScope) bool {
	for c := a.Nodes[join].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstLocation, googlesql.ASTNodeKindAstHint,
			googlesql.ASTNodeKindAstOnClause, googlesql.ASTNodeKindAstUsingClause:
		default:
			if !sfaSourceKnown(a, c, scope) {
				return false
			}
		}
	}

	return true
}

// sfaHasPostfixTableOperator reports PIVOT, UNPIVOT, or MATCH_RECOGNIZE on src.
func sfaHasPostfixTableOperator(a *sqlir.FlatAST, src uint32) bool {
	return a.ChildByKind(src, googlesql.ASTNodeKindAstPivotClause) != sqlir.InvalidNode ||
		a.ChildByKind(src, googlesql.ASTNodeKindAstUnpivotClause) != sqlir.InvalidNode ||
		a.ChildByKind(src, googlesql.ASTNodeKindAstMatchRecognizeClause) != sqlir.InvalidNode
}

// sfaTablePathKnown resolves a table path against visible CTEs, UNNEST, and,
// when allow_cte_and_temp_star is set, script temp tables.
func sfaTablePathKnown(a *sqlir.FlatAST, src uint32, scope sfaCTEScope) bool {
	if a.ChildByKind(src, googlesql.ASTNodeKindAstUnnestExpression) != sqlir.InvalidNode {
		return true
	}

	parts := a.PathParts(a.ChildByKind(src, googlesql.ASTNodeKindAstPathExpression))
	allow := scope.env != nil && scope.env.allowCTEAndTemp
	if len(parts) == 1 {
		if known, ok := scope.known[strings.ToLower(parts[0])]; ok {
			return known || allow
		}
	}

	return allow && isTempTableRef(a, scope.env.scriptTemps, parts)
}

// sfaWildcardExpansionFix builds a DisplayOnly quick-fix that replaces the
// sole wildcard of the top-level SELECT with its resolved output columns, and
// returns the number of columns it expands to (0 without a fix).
func sfaWildcardExpansionFix(a *sqlir.FlatAST, fr *sqlir.FlatResolved, q, star uint32) ([]FixSpec, int) {
	if fr == nil || fr.IsValueTable || len(fr.OutputColumns) == 0 || !sfaIsSoleTopLevelStar(a, q, star) {
		return nil, 0
	}

	prefix := ""
	if k := a.Kind(star); k == googlesql.ASTNodeKindAstDotStar || k == googlesql.ASTNodeKindAstDotStarWithModifiers {
		path := a.ChildByKind(star, googlesql.ASTNodeKindAstPathExpression)
		if path == sqlir.InvalidNode {
			return nil, 0
		}

		prefix = a.Text(path) + "."
	}

	names, ok := sfaExpansionNames(fr.OutputColumns, prefix)
	if !ok {
		return nil, 0
	}

	sp := nodeSpan(a, star)

	return []FixSpec{{
		Description:   "Expand wildcard into resolved output columns",
		Applicability: ApplicabilityDisplayOnly,
		Edits:         []EditSpec{{Start: sp.Start, End: sp.End, NewText: strings.Join(names, ", ")}},
	}}, len(names)
}

// sfaIsSoleTopLevelStar reports whether star is the only select-list item of
// the pipe-free top-level SELECT of q and carries no REPLACE modifier, so the
// statement output columns are exactly its expansion.
func sfaIsSoleTopLevelStar(a *sqlir.FlatAST, q, star uint32) bool {
	sel := sqlir.InvalidNode
	for c := a.Nodes[q].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		k := a.Kind(c)
		if isPipeStageKind(k) {
			return false
		}

		if k == googlesql.ASTNodeKindAstSelect {
			sel = c
		}
	}

	if sel == sqlir.InvalidNode || !a.Contains(sel, star) {
		return false
	}

	listID := a.ChildByKind(sel, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode || a.Nodes[listID].FirstChild != a.Nodes[star].Parent ||
		a.Nodes[a.Nodes[listID].FirstChild].NextSibling != sqlir.InvalidNode {
		return false
	}

	mods := a.ChildByKind(star, googlesql.ASTNodeKindAstStarModifiers)
	if mods == sqlir.InvalidNode {
		return true
	}

	for c := a.Nodes[mods].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstStarExceptList {
			return false
		}
	}

	return true
}

// sfaExpansionNames renders resolved output column names, refusing anonymous
// or case-insensitively duplicated names that would not round-trip.
func sfaExpansionNames(cols []sqlir.OutputColumnInfo, prefix string) ([]string, bool) {
	seen := make(map[string]struct{}, len(cols))
	names := make([]string, 0, len(cols))
	for _, col := range cols {
		lower := strings.ToLower(col.Name)
		if col.Name == "" || strings.HasPrefix(col.Name, "$") {
			return nil, false
		}

		if _, dup := seen[lower]; dup {
			return nil, false
		}

		seen[lower] = struct{}{}
		names = append(names, prefix+sfaQuoteIdent(col.Name))
	}

	return names, true
}

// sfaQuoteIdent backtick-quotes name unless it is a plain non-reserved identifier.
func sfaQuoteIdent(name string) string {
	plain := name != ""
	for i := 0; i < len(name) && plain; i++ {
		b := name[i]
		switch {
		case b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z'):
		case b >= '0' && b <= '9' && i > 0:
		default:
			plain = false
		}
	}

	if plain {
		if _, reserved := sfaReservedKeywords[strings.ToUpper(name)]; !reserved {
			return name
		}
	}

	return "`" + strings.ReplaceAll(strings.ReplaceAll(name, `\`, `\\`), "`", "\\`") + "`"
}

// sfaReservedKeywords lists GoogleSQL reserved keywords that cannot appear as
// unquoted identifiers.
var sfaReservedKeywords = map[string]struct{}{
	"ALL": {}, "AND": {}, "ANY": {}, "ARRAY": {}, "AS": {}, "ASC": {}, "ASSERT_ROWS_MODIFIED": {},
	"AT": {}, "BETWEEN": {}, "BY": {}, "CASE": {}, "CAST": {}, "COLLATE": {}, "CONTAINS": {},
	"CREATE": {}, "CROSS": {}, "CUBE": {}, "CURRENT": {}, "DEFAULT": {}, "DEFINE": {}, "DESC": {},
	"DISTINCT": {}, "ELSE": {}, "END": {}, "ENUM": {}, "ESCAPE": {}, "EXCEPT": {}, "EXCLUDE": {},
	"EXISTS": {}, "EXTRACT": {}, "FALSE": {}, "FETCH": {}, "FOLLOWING": {}, "FOR": {}, "FROM": {},
	"FULL": {}, "GROUP": {}, "GROUPING": {}, "GROUPS": {}, "HASH": {}, "HAVING": {}, "IF": {},
	"IGNORE": {}, "IN": {}, "INNER": {}, "INTERSECT": {}, "INTERVAL": {}, "INTO": {}, "IS": {},
	"JOIN": {}, "LATERAL": {}, "LEFT": {}, "LIKE": {}, "LIMIT": {}, "LOOKUP": {}, "MERGE": {},
	"NATURAL": {}, "NEW": {}, "NO": {}, "NOT": {}, "NULL": {}, "NULLS": {}, "OF": {}, "ON": {},
	"OR": {}, "ORDER": {}, "OUTER": {}, "OVER": {}, "PARTITION": {}, "PRECEDING": {}, "PROTO": {},
	"QUALIFY": {}, "RANGE": {}, "RECURSIVE": {}, "RESPECT": {}, "RIGHT": {}, "ROLLUP": {},
	"ROWS": {}, "SELECT": {}, "SET": {}, "SOME": {}, "STRUCT": {}, "TABLESAMPLE": {}, "THEN": {},
	"TO": {}, "TREAT": {}, "TRUE": {}, "UNBOUNDED": {}, "UNION": {}, "UNNEST": {}, "USING": {},
	"WHEN": {}, "WHERE": {}, "WINDOW": {}, "WITH": {}, "WITHIN": {},
}
