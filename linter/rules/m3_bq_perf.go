package rules

import (
	"slices"
	"strings"

	"github.com/goccy/go-googlesql"

	"github.com/paulourio/bqlang/internal/sqlir"
)

// m3BQPerfRuleBindings returns the BQP008-BQP020 deep BigQuery performance rules.
func m3BQPerfRuleBindings() []RuleBinding {
	return []RuleBinding{
		{
			Code:      "BQP008",
			CheckStmt: checkBQP008,
		},
		{
			Code:     "BQP009",
			ASTKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstJoin},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP009Node(ctx, nodeIdx)
			},
		},
		{
			Code:     "BQP010",
			ASTKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstJoin},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP010Node(ctx, nodeIdx)
			},
		},
		{
			Code:      "BQP011",
			CheckStmt: checkBQP011,
		},
		{
			Code:          "BQP018",
			ASTKinds:      []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstTablePathExpression},
			RequiredKinds: []googlesql.ASTNodeKind{googlesql.ASTNodeKindAstUnnestExpression},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP018Node(ctx, nodeIdx)
			},
		},
		{
			Code: "BQP019",
			ASTKinds: []googlesql.ASTNodeKind{
				googlesql.ASTNodeKindAstOnClause,
				googlesql.ASTNodeKindAstMergeStatement,
			},
			CheckASTNode: func(ctx *ASTContext, nodeIdx uint32) {
				checkBQP019Node(ctx, nodeIdx)
			},
		},
	}
}

// --- Shared AST helpers for the M3 performance pack ---

// columnRefHead returns the lowercased first identifier of a column
// reference path, and whether the path is qualified (more than one part).
func columnRefHead(a *sqlir.FlatAST, pathID uint32) (head string, qualified bool) {
	parts := a.PathParts(pathID)
	if len(parts) == 0 {
		return "", false
	}

	return strings.ToLower(parts[0]), len(parts) > 1
}

// isFunctionNamePath reports whether pathID is the callee of a function call.
func isFunctionNamePath(a *sqlir.FlatAST, pathID uint32) bool {
	p := a.Nodes[pathID].Parent

	return p != sqlir.InvalidNode &&
		(a.Kind(p) == googlesql.ASTNodeKindAstFunctionCall || a.Kind(p) == googlesql.ASTNodeKindAstTvf) &&
		a.Nodes[p].FirstChild == pathID
}

// isDatePartArg reports whether pathID is a date/time part keyword passed as
// a function argument, as in DATE_TRUNC(d, MONTH), rather than a column.
func isDatePartArg(a *sqlir.FlatAST, pathID uint32) bool {
	p := a.Nodes[pathID].Parent
	if p == sqlir.InvalidNode || a.Kind(p) != googlesql.ASTNodeKindAstFunctionCall || a.Nodes[p].FirstChild == pathID {
		return false
	}

	parts := a.PathParts(pathID)

	return len(parts) == 1 && isDatePartName(parts[0])
}

// isDatePartName reports whether name is a date/time part keyword that
// parses as a path argument, as in DATE_TRUNC(d, MONTH).
func isDatePartName(name string) bool {
	switch strings.ToUpper(name) {
	case "MICROSECOND", "MILLISECOND", "SECOND", "MINUTE", "HOUR", "DAY", "DAYOFWEEK", "DAYOFYEAR",
		"WEEK", "ISOWEEK", "MONTH", "QUARTER", "YEAR", "ISOYEAR", "DATE", "TIME", "DATETIME":
		return true
	default:
		return false
	}
}

// exprColumnRefs collects column-reference path expressions inside rootID,
// skipping function names, type names, and nested subqueries or lambdas.
func exprColumnRefs(a *sqlir.FlatAST, rootID uint32) []uint32 {
	var out []uint32
	end := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < end; {
		switch a.Kind(i) {
		case googlesql.ASTNodeKindAstExpressionSubquery,
			googlesql.ASTNodeKindAstQuery,
			googlesql.ASTNodeKindAstLambda,
			googlesql.ASTNodeKindAstSimpleType,
			googlesql.ASTNodeKindAstArrayType,
			googlesql.ASTNodeKindAstStructType,
			googlesql.ASTNodeKindAstWindowSpecification:
			i = a.Nodes[i].SubtreeEnd

			continue
		case googlesql.ASTNodeKindAstPathExpression:
			if !isFunctionNamePath(a, i) && !isDatePartArg(a, i) {
				out = append(out, i)
			}

			i = a.Nodes[i].SubtreeEnd

			continue
		default:
		}

		i++
	}

	return out
}

// subtreeHasKind reports whether any node of the given kinds appears inside
// rootID (inclusive).
func subtreeHasKind(a *sqlir.FlatAST, rootID uint32, kinds ...googlesql.ASTNodeKind) bool {
	end := a.Nodes[rootID].SubtreeEnd
	for i := rootID; i < end; i++ {
		if slices.Contains(kinds, a.Kind(i)) {
			return true
		}
	}

	return false
}

// andConjuncts flattens top-level AND chains of exprID into their operands.
func andConjuncts(a *sqlir.FlatAST, exprID uint32) []uint32 {
	if exprID == sqlir.InvalidNode {
		return nil
	}

	if a.Kind(exprID) != googlesql.ASTNodeKindAstAndExpr {
		return []uint32{exprID}
	}

	var out []uint32
	a.ForEachChild(exprID, func(c uint32) bool {
		out = append(out, andConjuncts(a, c)...)

		return true
	})

	return out
}

// binaryOperands returns the two operands of a binary expression.
func binaryOperands(a *sqlir.FlatAST, id uint32) (lhs, rhs uint32, ok bool) {
	lhs = a.Nodes[id].FirstChild
	if lhs == sqlir.InvalidNode {
		return 0, 0, false
	}

	rhs = a.Nodes[lhs].NextSibling
	if rhs == sqlir.InvalidNode {
		return 0, 0, false
	}

	return lhs, rhs, true
}

// isEquiJoinOperator reports whether a binary operator is a hashable
// equality usable as a join key.
func isEquiJoinOperator(op string) bool {
	return op == "=" || op == "IS NOT DISTINCT FROM"
}
