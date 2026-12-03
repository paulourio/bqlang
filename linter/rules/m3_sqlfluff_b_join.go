package rules

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
)

// --- ST11: Unused outer join (catalog-resolved) ---

func checkST11(ctx *StmtContext) {
	if ctx == nil || ctx.FlatAST == nil || ctx.FlatAST.Truncated || len(ctx.Resolved) == 0 || !ctx.FlatAST.HasKind(googlesql.ASTNodeKindAstJoin) {
		return
	}

	a := ctx.FlatAST
	aliases := st11AllSourceAliases(a)
	for i := range a.Nodes {
		joinID := uint32(i)
		if a.Kind(joinID) != googlesql.ASTNodeKindAstJoin {
			continue
		}

		optional, kind := st11OptionalSide(a, joinID)
		if optional == sqlir.InvalidNode {
			continue
		}

		srcs := st09DirectSourcesOfChild(a, optional)
		if len(srcs) != 1 || srcs[0].alias == "" || a.ChildByKind(optional, googlesql.ASTNodeKindAstUnnestExpression) != sqlir.InvalidNode {
			continue
		}

		src := srcs[0]
		src.kind = fromSourceTable
		if a.Kind(optional) == googlesql.ASTNodeKindAstTableSubquery {
			src.kind = fromSourceSubquery
		} else if a.Kind(optional) != googlesql.ASTNodeKindAstTablePathExpression {
			continue
		}

		scope := st11ReferenceScope(a, joinID)
		if scope == sqlir.InvalidNode ||
			st11SourceReferenced(ctx, scope, st11QueryTailClauses(a, scope), joinID, src, aliases) {
			continue
		}

		ctx.Report(Finding{
			Code:    "ST11",
			Span:    nodeSpan(a, optional),
			Message: fmt.Sprintf("%s JOIN source %q is never referenced outside its join condition", kind, src.alias),
			Tags:    []DiagnosticTag{TagUnnecessary},
		})
	}
}

// st11OptionalSide returns the null-supplying source of a LEFT or RIGHT outer
// join (the side whose removal keeps the preserved side's rows).
func st11OptionalSide(a *sqlir.FlatAST, joinID uint32) (uint32, string) {
	kids := m3bChildren(a, joinID)
	var sources []uint32
	for _, c := range kids {
		switch a.Kind(c) {
		case googlesql.ASTNodeKindAstTablePathExpression, googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin,
			googlesql.ASTNodeKindAstTvf, googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset,
			googlesql.ASTNodeKindAstPipeJoinLhsPlaceholder:
			sources = append(sources, c)
		default:
		}
	}

	if len(sources) != 2 {
		return sqlir.InvalidNode, ""
	}

	switch strings.ToUpper(a.Payload(joinID)) {
	case "LEFT":
		return sources[1], "LEFT"
	case "RIGHT":
		if a.Kind(sources[0]) == googlesql.ASTNodeKindAstPipeJoinLhsPlaceholder {
			return sqlir.InvalidNode, ""
		}

		return sources[0], "RIGHT"
	default:
		return sqlir.InvalidNode, ""
	}
}

// st11ReferenceScope returns the subtree in which the joined source's alias is
// visible: the enclosing SELECT, or the whole pipe query for pipe JOINs and
// pipe FROM queries. The clauses of the query wrapping a SELECT
// (st11QueryTailClauses) see it too.
func st11ReferenceScope(a *sqlir.FlatAST, joinID uint32) uint32 {
	parent := a.Nodes[joinID].Parent
	if parent != sqlir.InvalidNode && a.Kind(parent) == googlesql.ASTNodeKindAstPipeJoin {
		return a.Nodes[parent].Parent
	}

	for cur := parent; cur != sqlir.InvalidNode; cur = a.Nodes[cur].Parent {
		switch a.Kind(cur) {
		case googlesql.ASTNodeKindAstSelect:
			return cur
		case googlesql.ASTNodeKindAstFromQuery:
			return a.Nodes[cur].Parent
		case googlesql.ASTNodeKindAstFromClause, googlesql.ASTNodeKindAstJoin, googlesql.ASTNodeKindAstParenthesizedJoin:
		default:
			return sqlir.InvalidNode
		}
	}

	return sqlir.InvalidNode
}

// st11QueryTailClauses returns the clauses that follow scope inside the
// ASTQuery directly wrapping it (ORDER BY, LIMIT/OFFSET, and any pipe
// operators): ORDER BY can still read the SELECT's FROM range variables, and
// later clauses are scanned conservatively. QUALIFY and WINDOW live inside
// the SELECT itself.
func st11QueryTailClauses(a *sqlir.FlatAST, scope uint32) []uint32 {
	if a.Kind(scope) != googlesql.ASTNodeKindAstSelect {
		return nil
	}

	q := a.Nodes[scope].Parent
	if q == sqlir.InvalidNode || a.Kind(q) != googlesql.ASTNodeKindAstQuery {
		return nil
	}

	var out []uint32
	for c := a.Nodes[scope].NextSibling; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		out = append(out, c)
	}

	return out
}

func st11AllSourceAliases(a *sqlir.FlatAST) map[string]struct{} {
	out := make(map[string]struct{})
	for i := range a.Nodes {
		id := uint32(i)
		switch a.Kind(id) {
		case googlesql.ASTNodeKindAstTablePathExpression, googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstTvf, googlesql.ASTNodeKindAstUnnestExpressionWithOptAliasAndOffset:
			for _, s := range st09DirectSourcesOfChild(a, id) {
				if s.alias != "" {
					out[strings.ToLower(s.alias)] = struct{}{}
				}
			}
		default:
		}
	}

	return out
}

// st11SourceReferenced conservatively reports whether anything in scope (or
// in the tail clauses of its query) outside the join's own ON/USING clause
// may read the optional source: its alias, a wildcard, or an unqualified name
// that is (or may be) one of its columns.
func st11SourceReferenced(
	ctx *StmtContext,
	scope uint32,
	tail []uint32,
	joinID uint32,
	src fromSourceInfo,
	aliases map[string]struct{},
) bool {
	a := ctx.FlatAST
	if st11ScopeHasWildcard(a, scope, src.nodeID) || st11PipeOutputsJoinedSource(a, scope, joinID) {
		return true
	}

	cols, known := m3bSourceColumns(a, ctx.Resolved, src)
	ownClause := a.ChildByKind(joinID, googlesql.ASTNodeKindAstOnClause)
	if ownClause == sqlir.InvalidNode {
		ownClause = a.ChildByKind(joinID, googlesql.ASTNodeKindAstUsingClause)
	}

	excluded := append(st11SiblingDerivedTables(a, scope), src.nodeID)
	if ownClause != sqlir.InvalidNode {
		excluded = append(excluded, ownClause)
	}

	lowerAlias := strings.ToLower(src.alias)
	end := a.Nodes[scope].SubtreeEnd
	inTail := func(n uint32) bool { return slices.ContainsFunc(tail, func(c uint32) bool { return a.Contains(c, n) }) }
	for _, ref := range a.Scope().ColumnRefs(sqlir.InvalidNode) {
		if len(ref.Parts) == 0 || ((ref.Node <= scope || ref.Node >= end) && !inTail(ref.Node)) ||
			slices.ContainsFunc(excluded, func(d uint32) bool { return a.Contains(d, ref.Node) }) {
			continue
		}

		if st11RefMayReadSource(ref, lowerAlias, aliases, cols, known) {
			return true
		}
	}

	return false
}

func st11RefMayReadSource(
	ref sqlir.ColRefEntry,
	lowerAlias string,
	aliases, cols map[string]struct{},
	known bool,
) bool {
	head := strings.ToLower(ref.Parts[0])
	if head == lowerAlias {
		return true
	}

	if _, isAlias := aliases[head]; isAlias && ref.IsQualified {
		return false
	}

	if !known {
		return true
	}

	_, isCol := cols[head]

	return isCol
}

func st11ScopeHasWildcard(a *sqlir.FlatAST, scope, skip uint32) bool {
	end := a.Nodes[scope].SubtreeEnd
	for i := scope + 1; i < end; i++ {
		if a.Contains(skip, i) {
			continue
		}

		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstStar, googlesql.ASTNodeKindAstStarWithModifiers:
			return true
		default:
		}
	}

	return false
}

// st11SiblingDerivedTables lists derived-table FROM items bound directly in
// scope. BigQuery has no LATERAL derived tables, so their bodies cannot read
// sibling FROM aliases.
func st11SiblingDerivedTables(a *sqlir.FlatAST, scope uint32) []uint32 {
	var out []uint32
	end := a.Nodes[scope].SubtreeEnd
	for i := scope + 1; i < end; i++ {
		if a.Kind(i) != googlesql.ASTNodeKindAstTableSubquery {
			continue
		}

		owner := findAncestorKind(a, i, googlesql.ASTNodeKindAstSelect, googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstFromQuery, googlesql.ASTNodeKindAstSubpipeline)
		if owner == scope ||
			(owner != sqlir.InvalidNode && a.Kind(owner) == googlesql.ASTNodeKindAstFromQuery && a.Nodes[owner].Parent == scope) {
			out = append(out, i)
		}

		i = a.Nodes[i].SubtreeEnd - 1
	}

	return out
}

// st11PipeOutputsJoinedSource reports whether a pipe query containing joinID
// has no subsequent schema-projecting stage (SELECT, AGGREGATE, or DROP),
// meaning the joined source's columns flow implicitly into the query output.
func st11PipeOutputsJoinedSource(a *sqlir.FlatAST, scope, joinID uint32) bool {
	if a.Kind(scope) == googlesql.ASTNodeKindAstSelect {
		return false
	}

	stage := containingChildInContainer(a, scope, joinID)
	if stage == sqlir.InvalidNode {
		return false
	}

	for sib := a.Nodes[stage].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
		switch a.Kind(sib) {
		case googlesql.ASTNodeKindAstPipeSelect,
			googlesql.ASTNodeKindAstPipeAggregate,
			googlesql.ASTNodeKindAstPipeDrop:
			return false
		default:
		}
	}

	return true
}
