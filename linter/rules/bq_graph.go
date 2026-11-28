package rules

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/bqconfig"
	"github.com/paulourio/bqlang/internal/sqlir"
)

const defaultMaxQuantifierBound = 10

func bqGraphRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code: "BQG001",
			ASTKinds: []googlesql.ASTNodeKind{
				googlesql.ASTNodeKindAstSymbolQuantifier,
				googlesql.ASTNodeKindAstBoundedQuantifier,
				googlesql.ASTNodeKindAstFixedQuantifier,
			},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQG001Node(ctx, nodeIdx)
			},
		},
		{
			Code:     "BQG003",
			ASTKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstGraphTableQuery},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQG003Node(ctx, nodeIdx)
			},
		},
	}
}

// --- BQG001: Unbounded or excessive GQL path quantifier ---

func checkBQG001Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	if !hasAncestorKind(a, nodeIdx, googlesql.ASTNodeKindAstGraphPathPattern, googlesql.ASTNodeKindAstGraphTableQuery) {
		return
	}

	maxBound := loadBQG001MaxBound(ctx.RuleOptions("BQG001"))
	reason, flagged := evaluateQuantifierViolation(a, nodeIdx, maxBound)
	if !flagged {
		return
	}

	hintUpper := min(maxBound, 5)
	ctx.Report(Finding{
		Code:    "BQG001",
		Span:    nodeSpan(a, nodeIdx),
		Message: fmt.Sprintf("%s; specify a bounded range such as ->{1, %d} with IS_ACYCLIC(p)", reason, hintUpper),
		Fixes: []FixSpec{
			{
				Description:   fmt.Sprintf("Replace with a bounded path quantifier e.g. ->{1, %d} and IS_ACYCLIC(p)", hintUpper),
				Applicability: ApplicabilityDisplayOnly,
			},
		},
	})
}

func evaluateQuantifierViolation(a *sqlir.FlatAST, nodeIdx uint32, maxBound int) (string, bool) {
	switch a.Kind(nodeIdx) {
	case googlesql.ASTNodeKindAstSymbolQuantifier:
		sym := strings.TrimSpace(a.Text(nodeIdx))
		if strings.HasPrefix(sym, "*") || strings.HasPrefix(sym, "+") {
			return fmt.Sprintf("unbounded GQL path quantifier %q can cause exponential traversal", sym), true
		}

		return "", false

	case googlesql.ASTNodeKindAstBoundedQuantifier:
		lower := a.Nodes[nodeIdx].FirstChild
		if lower == sqlir.InvalidNode {
			return "", false
		}

		upper := a.Nodes[lower].NextSibling
		if upper == sqlir.InvalidNode || a.Nodes[upper].FirstChild == sqlir.InvalidNode {
			return "unbounded upper limit in GQL path quantifier can cause exponential traversal", true
		}

		if n, ok := quantifierIntBound(a, a.Nodes[upper].FirstChild); ok && n > int64(maxBound) {
			return fmt.Sprintf("GQL path quantifier upper bound %d exceeds configured limit %d", n, maxBound), true
		}

		return "", false

	case googlesql.ASTNodeKindAstFixedQuantifier:
		child := a.Nodes[nodeIdx].FirstChild
		if n, ok := quantifierIntBound(a, child); ok && n > int64(maxBound) {
			return fmt.Sprintf("GQL fixed path quantifier %d exceeds configured limit %d", n, maxBound), true
		}

		return "", false

	default:
		return "", false
	}
}

func loadBQG001MaxBound(opts bqconfig.RuleOptions) int {
	if opts == nil {
		return defaultMaxQuantifierBound
	}

	if v, ok := opts.Int("max_quantifier_bound"); ok && v >= 1 {
		return v
	}

	return defaultMaxQuantifierBound
}

func quantifierIntBound(a *sqlir.FlatAST, exprID uint32) (int64, bool) {
	if exprID == sqlir.InvalidNode || a.Kind(exprID) != googlesql.ASTNodeKindAstIntLiteral {
		return 0, false
	}

	raw := strings.TrimSpace(a.Payload(exprID))
	if raw == "" {
		raw = strings.TrimSpace(a.Text(exprID))
	}

	val, err := strconv.ParseInt(raw, 0, 64)
	if err != nil {
		return 0, false
	}

	return val, true
}

// --- BQG003: Returning raw graph element variable ---

func checkBQG003Node(ctx *ASTContext, nodeIdx uint32) {
	if ctx == nil || ctx.FlatAST == nil {
		return
	}

	a := ctx.FlatAST
	elemVars := collectGraphElementVars(a, nodeIdx)
	if len(elemVars) == 0 {
		return
	}

	// 1. Direct COLUMNS(...) select_list child of ASTGraphTableQuery.
	if colsList := a.ChildByKind(nodeIdx, googlesql.ASTNodeKindAstSelectList); colsList != sqlir.InvalidNode {
		checkGraphSelectListForRawElements(ctx, a, colsList, elemVars)
	}

	// 2. RETURN ... clauses inside this GRAPH_TABLE (stopping at nested GRAPH_TABLEs).
	subEnd := a.Nodes[nodeIdx].SubtreeEnd
	for i := nodeIdx + 1; i < subEnd; {
		kind := a.Kind(i)
		if kind == googlesql.ASTNodeKindAstGraphTableQuery {
			i = a.Nodes[i].SubtreeEnd

			continue
		}

		if kind == googlesql.ASTNodeKindAstGqlReturn && !isIntermediateGqlReturn(a, i, nodeIdx) {
			if sel := a.ChildByKind(i, googlesql.ASTNodeKindAstSelect); sel != sqlir.InvalidNode {
				if sl := a.ChildByKind(sel, googlesql.ASTNodeKindAstSelectList); sl != sqlir.InvalidNode {
					checkGraphSelectListForRawElements(ctx, a, sl, elemVars)
				}
			}
		}

		i++
	}
}

// isIntermediateGqlReturn reports whether the RETURN at retID ends a linear
// block that NEXT chains into a later block. Such a RETURN feeds the next
// block's working table, which may carry graph elements; only the final
// RETURN becomes GRAPH_TABLE output.
func isIntermediateGqlReturn(a *sqlir.FlatAST, retID, graphTableID uint32) bool {
	for cur := a.Nodes[retID].Parent; cur != sqlir.InvalidNode && cur != graphTableID; cur = a.Nodes[cur].Parent {
		p := a.Nodes[cur].Parent
		if p == sqlir.InvalidNode {
			return false
		}

		if a.Kind(cur) == googlesql.ASTNodeKindAstGqlOperatorList &&
			a.Kind(p) == googlesql.ASTNodeKindAstGqlOperatorList &&
			a.Nodes[cur].NextSibling != sqlir.InvalidNode {
			return true
		}
	}

	return false
}

func collectGraphElementVars(a *sqlir.FlatAST, graphTableID uint32) map[string]struct{} {
	vars := make(map[string]struct{})
	subEnd := a.Nodes[graphTableID].SubtreeEnd

	for i := graphTableID + 1; i < subEnd; {
		kind := a.Kind(i)
		switch kind {
		case googlesql.ASTNodeKindAstGraphTableQuery:
			i = a.Nodes[i].SubtreeEnd

			continue
		case googlesql.ASTNodeKindAstGraphElementPatternFiller,
			googlesql.ASTNodeKindAstGraphPathPattern:
			if ident := a.ChildByKind(i, googlesql.ASTNodeKindAstIdentifier); ident != sqlir.InvalidNode {
				if name := identValue(a, ident); name != "" {
					vars[strings.ToLower(name)] = struct{}{}
				}
			}
		default:
		}

		i++
	}

	return vars
}

func checkGraphSelectListForRawElements(
	ctx *ASTContext,
	a *sqlir.FlatAST,
	listID uint32,
	elemVars map[string]struct{},
) {
	a.ForEachChild(listID, func(colID uint32) bool {
		if a.Kind(colID) != googlesql.ASTNodeKindAstSelectColumn {
			return true
		}

		exprID := selectColumnExpr(a, colID)
		if exprID == sqlir.InvalidNode {
			return true
		}

		var name string
		switch a.Kind(exprID) {
		case googlesql.ASTNodeKindAstIdentifier:
			name = identValue(a, exprID)
		case googlesql.ASTNodeKindAstPathExpression:
			parts := a.PathParts(exprID)
			if len(parts) == 1 {
				name = parts[0]
			}
		default:
			return true
		}

		if name == "" {
			return true
		}

		if _, isElem := elemVars[strings.ToLower(name)]; !isElem {
			return true
		}

		ctx.Report(Finding{
			Code:    "BQG003",
			Span:    nodeSpan(a, exprID),
			Message: fmt.Sprintf("cannot return raw graph element variable %q directly; project scalar properties (e.g. %s.id) or element helpers (ELEMENT_ID(%s), LABELS(%s), TO_JSON(%s))", name, name, name, name, name),
			Fixes: []FixSpec{
				{
					Description:   fmt.Sprintf("Project scalar properties (%s.<prop>) or ELEMENT_ID(%s) / LABELS(%s) / TO_JSON(%s)", name, name, name, name),
					Applicability: ApplicabilityDisplayOnly,
				},
			},
		})

		return true
	})
}
