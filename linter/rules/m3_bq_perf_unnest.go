package rules

import (
	"fmt"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
	"github.com/paulourio/bqlang/internal/syntax"
)

// --- BQP018: Unused UNNEST alias ---

// bqp018Target describes an aliased, correlated UNNEST join operand.
type bqp018Target struct {
	nodeID      uint32
	joinID      uint32
	alias       string
	offAlias    string
	scopeID     uint32
	pipeStage   uint32
	isLeft      bool
	scalar      bool
	offImplicit bool
}

func checkBQP018Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil || ctx.FlatAST.Truncated {
		return
	}

	a := ctx.FlatAST
	tgt, ok := bqp018TargetAt(a, nodeIdx)
	if !ok || bqp018NamesReferenced(a, tgt) || bqp018OutputExposesElement(a, tgt) ||
		(!tgt.scalar && bqp018HasUnattributedRefs(a, tgt)) || bqp018RowsCollapsed(a, tgt) {
		return
	}

	names := fmt.Sprintf("alias %s is", tgt.alias)
	switch {
	case tgt.offImplicit:
		names = fmt.Sprintf("alias %s and its WITH OFFSET are", tgt.alias)
	case tgt.offAlias != "":
		names = fmt.Sprintf("alias %s and offset %s are", tgt.alias, tgt.offAlias)
	default:
	}

	effect := "repeats each row once per array element and drops rows whose array is empty"
	if tgt.isLeft {
		effect = "repeats each row once per array element"
	}

	var fixes []FixSpec
	if edit, ok := bqp018RemovalEdit(ctx, tgt); ok {
		fixes = []FixSpec{{
			Description:   "Remove the unused UNNEST join (changes row multiplicity)",
			Applicability: ApplicabilityUnsafe,
			Edits:         []EditSpec{edit},
		}}
	}

	ctx.Report(Finding{
		Code: "BQP018",
		Span: nodeSpan(a, nodeIdx),
		Message: fmt.Sprintf(
			"UNNEST %s never referenced, yet the join still %s; remove it, or use ARRAY_LENGTH or EXISTS if counting or filtering is intended",
			names, effect,
		),
		Fixes: fixes,
	})
}

// bqp018RowsCollapsed reports whether the query consuming the UNNEST join
// aggregates or deduplicates its rows. COUNT(*) per parent then counts array
// elements, and DISTINCT or MIN/MAX keep only the "array is non-empty"
// filter, so the multiplicity change is the author's intent rather than a
// silent side effect.
func bqp018RowsCollapsed(a *sqlir.FlatAST, tgt bqp018Target) bool {
	if tgt.pipeStage != sqlir.InvalidNode {
		for sib := a.Nodes[tgt.pipeStage].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
			switch a.Kind(sib) {
			case googlesql.ASTNodeKindAstPipeAggregate, googlesql.ASTNodeKindAstPipeDistinct:
				return true
			case googlesql.ASTNodeKindAstPipeSelect:
				sel := a.ChildByKind(sib, googlesql.ASTNodeKindAstSelect)

				return sel != sqlir.InvalidNode && a.Nodes[sel].Flags&sqlir.FlagDistinct != 0
			default:
			}
		}

		return false
	}

	sel := findAncestorKind(a, tgt.joinID, googlesql.ASTNodeKindAstSelect)
	if sel == sqlir.InvalidNode {
		return false
	}

	if a.Nodes[sel].Flags&sqlir.FlagDistinct != 0 || a.ChildByKind(sel, googlesql.ASTNodeKindAstGroupBy) != sqlir.InvalidNode {
		return true
	}

	return selectHasDirectAggregate(a, sel)
}

func bqp018TargetAt(a *sqlir.FlatAST, nodeIdx uint32) (bqp018Target, bool) {
	unnestID := a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstUnnestExpression)
	if unnestID == sqlir.InvalidNode {
		return bqp018Target{}, false
	}

	alias := extractNodeAlias(a, nodeIdx)
	if alias == "" {
		return bqp018Target{}, false
	}

	arrayID, ok := bqp018ArrayExpr(a, unnestID)
	if !ok {
		return bqp018Target{}, false
	}

	joinID := a.Nodes[nodeIdx].Parent
	if joinID == sqlir.InvalidNode || a.Kind(joinID) != googlesql.ASTNodeKindAstJoin {
		// A leading FROM UNNEST(...) deliberately generates rows.
		return bqp018Target{}, false
	}

	lhs, rhs, ok := joinOperands(a, joinID)
	if !ok || rhs != nodeIdx || isUnnestTableExpr(a, lhs) {
		// UNNEST chained off another leading UNNEST generates rows on purpose.
		return bqp018Target{}, false
	}

	switch a.Payload(joinID) {
	case "COMMA", "CROSS", "", "INNER", "LEFT":
	default:
		return bqp018Target{}, false
	}

	tgt := bqp018Target{
		nodeID:    nodeIdx,
		scalar:    unnestArrayExprIsScalarValue(a, arrayID) == unnestElemScalar,
		joinID:    joinID,
		alias:     alias,
		pipeStage: sqlir.InvalidNode,
		isLeft:    a.Payload(joinID) == "LEFT",
	}

	if off := a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstWithOffset); off != sqlir.InvalidNode {
		tgt.offAlias = extractNodeAlias(a, off)
		if tgt.offAlias == "" {
			tgt.offAlias = "offset"
			tgt.offImplicit = true
		}
	}

	if p := a.Nodes[joinID].Parent; p != sqlir.InvalidNode && a.Kind(p) == googlesql.ASTNodeKindAstPipeJoin {
		tgt.pipeStage = p
		tgt.scopeID = a.Nodes[p].Parent
	} else {
		tgt.scopeID = findAncestorKind(a, joinID, googlesql.ASTNodeKindAstQuery)
	}

	if tgt.scopeID == sqlir.InvalidNode || a.Kind(tgt.scopeID) != googlesql.ASTNodeKindAstQuery {
		return bqp018Target{}, false
	}

	return tgt, true
}

// bqp018ArrayExpr returns the single array expression expanded by unnestID
// when it reads row data or is an array literal. Generated arrays
// (GENERATE_*_ARRAY) are skipped: replicating rows by a count is deliberate.
func bqp018ArrayExpr(a *sqlir.FlatAST, unnestID uint32) (uint32, bool) {
	count := 0
	exprID := sqlir.InvalidNode
	for c := a.Nodes[unnestID].FirstChild; c != sqlir.InvalidNode; c = a.Nodes[c].NextSibling {
		if a.Kind(c) != googlesql.ASTNodeKindAstExpressionWithOptAlias ||
			a.ChildByKind(c, googlesql.ASTNodeKindAstAlias) != sqlir.InvalidNode {
			// Multi-array zips with inner aliases, or named arguments such as mode => 'PAD'.
			return sqlir.InvalidNode, false
		}

		count++
		exprID = a.Nodes[c].FirstChild
	}

	if count != 1 || exprID == sqlir.InvalidNode {
		return sqlir.InvalidNode, false
	}

	switch a.Kind(exprID) {
	case googlesql.ASTNodeKindAstArrayConstructor:
		return exprID, true
	case googlesql.ASTNodeKindAstFunctionCall:
		switch name, _ := functionCallNameAndArgs(a, exprID); name {
		case "GENERATE_ARRAY", "GENERATE_DATE_ARRAY", "GENERATE_TIMESTAMP_ARRAY", "GENERATE_RANGE_ARRAY":
			return sqlir.InvalidNode, false
		default:
		}
	default:
	}

	return exprID, len(exprColumnRefs(a, exprID)) > 0
}

// bqp018NamesReferenced reports whether any identifier in the enclosing query
// (outside the UNNEST item itself) spells the element or offset alias.
func bqp018NamesReferenced(a *sqlir.FlatAST, tgt bqp018Target) bool {
	skipStart, skipEnd := tgt.nodeID, a.Nodes[tgt.nodeID].SubtreeEnd
	end := a.Nodes[tgt.scopeID].SubtreeEnd
	for i := tgt.scopeID; i < end; i++ {
		if i >= skipStart && i < skipEnd {
			i = skipEnd - 1

			continue
		}

		if a.Kind(i) != googlesql.ASTNodeKindAstIdentifier {
			continue
		}

		name := identValue(a, i)
		if strings.EqualFold(name, tgt.alias) || (tgt.offAlias != "" && strings.EqualFold(name, tgt.offAlias)) {
			return true
		}
	}

	return false
}

// bqp018OutputExposesElement reports whether a wildcard or an unprojected pipe
// output carries the element column out of the query.
func bqp018OutputExposesElement(a *sqlir.FlatAST, tgt bqp018Target) bool {
	if tgt.pipeStage != sqlir.InvalidNode {
		for sib := a.Nodes[tgt.pipeStage].NextSibling; sib != sqlir.InvalidNode; sib = a.Nodes[sib].NextSibling {
			switch a.Kind(sib) {
			case googlesql.ASTNodeKindAstPipeSelect, googlesql.ASTNodeKindAstPipeAggregate:
				return subtreeHasKind(a, sib, googlesql.ASTNodeKindAstStar, googlesql.ASTNodeKindAstStarWithModifiers)
			case googlesql.ASTNodeKindAstPipeWhere,
				googlesql.ASTNodeKindAstPipeOrderBy,
				googlesql.ASTNodeKindAstPipeLimitOffset,
				googlesql.ASTNodeKindAstPipeExtend,
				googlesql.ASTNodeKindAstPipeJoin:
			default:
				return true
			}
		}

		return true
	}

	selID := findAncestorKind(a, tgt.joinID, googlesql.ASTNodeKindAstSelect)
	if selID == sqlir.InvalidNode {
		return true
	}

	listID := a.ChildByKind(selID, googlesql.ASTNodeKindAstSelectList)
	if listID == sqlir.InvalidNode {
		return true
	}

	found := false
	a.ForEachChild(listID, func(col uint32) bool {
		expr := a.Nodes[col].FirstChild
		if expr != sqlir.InvalidNode {
			switch a.Kind(expr) {
			case googlesql.ASTNodeKindAstStar, googlesql.ASTNodeKindAstStarWithModifiers:
				found = true

				return false
			default:
			}
		}

		return true
	})

	return found
}

// bqp018HasUnattributedRefs reports whether the enclosing query has a column
// reference that the AST cannot bind to a named relation or SELECT alias; it
// might be an unqualified field of a STRUCT element (value-table semantics).
func bqp018HasUnattributedRefs(a *sqlir.FlatAST, tgt bqp018Target) bool {
	known := bqp018KnownNames(a, tgt.scopeID)
	skipStart, skipEnd := tgt.nodeID, a.Nodes[tgt.nodeID].SubtreeEnd
	end := a.Nodes[tgt.scopeID].SubtreeEnd
	for i := tgt.scopeID; i < end; {
		switch {
		case i >= skipStart && i < skipEnd:
			i = skipEnd
		case a.Kind(i) == googlesql.ASTNodeKindAstPathExpression:
			if bqp018IsColumnRefPath(a, i) {
				head, _ := columnRefHead(a, i)
				if _, ok := known[head]; !ok {
					return true
				}
			}

			i = a.Nodes[i].SubtreeEnd
		default:
			i++
		}
	}

	return false
}

// bqp018KnownNames collects the lowercase range variables and SELECT output
// aliases declared anywhere inside scopeID.
func bqp018KnownNames(a *sqlir.FlatAST, scopeID uint32) map[string]struct{} {
	known := make(map[string]struct{})
	end := a.Nodes[scopeID].SubtreeEnd
	for i := scopeID; i < end; i++ {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstTablePathExpression,
			googlesql.ASTNodeKindAstTableSubquery,
			googlesql.ASTNodeKindAstTvf:
			addRelationAliases(a, i, known)
		case googlesql.ASTNodeKindAstSelect:
			for _, entry := range a.Scope().SelectAliases(i) {
				if entry.Alias != "" {
					known[strings.ToLower(entry.Alias)] = struct{}{}
				}
			}
		case googlesql.ASTNodeKindAstPipeAs:
			if alias := extractNodeAlias(a, i); alias != "" {
				known[strings.ToLower(alias)] = struct{}{}
			}
		default:
		}
	}

	return known
}

// bqp018IsColumnRefPath reports whether pathID sits in expression position.
func bqp018IsColumnRefPath(a *sqlir.FlatAST, pathID uint32) bool {
	p := a.Nodes[pathID].Parent
	if p == sqlir.InvalidNode {
		return false
	}

	switch a.Kind(p) {
	case googlesql.ASTNodeKindAstTablePathExpression,
		googlesql.ASTNodeKindAstSimpleType,
		googlesql.ASTNodeKindAstTvf:
		return false
	case googlesql.ASTNodeKindAstFunctionCall:
		return a.Nodes[p].FirstChild != pathID && !isDatePartArg(a, pathID)
	default:
		return true
	}
}

func bqp018RemovalEdit(ctx *ASTContext, tgt bqp018Target) (EditSpec, bool) {
	a := ctx.FlatAST
	if a.ChildByKind(tgt.joinID, googlesql.ASTNodeKindAstOnClause) != sqlir.InvalidNode ||
		a.ChildByKind(tgt.joinID, googlesql.ASTNodeKindAstUsingClause) != sqlir.InvalidNode {
		return EditSpec{}, false
	}

	var start, end int
	if tgt.pipeStage != sqlir.InvalidNode {
		pipeTok, found := findPrecedingPipeToken(a.Tokens, ctx.StmtSQL, int(a.Nodes[tgt.pipeStage].Start))
		if !found {
			return EditSpec{}, false
		}

		sp := resolveDeleteLineOrSpan(ctx.StmtSQL, syntax.ByteSpan{Start: int(pipeTok.Start), End: int(a.Nodes[tgt.pipeStage].End)})
		start, end = sp.Start, sp.End
	} else {
		lhs := a.Nodes[tgt.joinID].FirstChild
		start, end = int(a.Nodes[lhs].End), int(a.Nodes[tgt.nodeID].End)
	}

	if start >= end || hasCommentInSpan(a.Tokens, start, end) {
		return EditSpec{}, false
	}

	return EditSpec{Start: start, End: end, NewText: ""}, true
}
